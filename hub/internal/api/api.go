// Package api serves the hub's HTTP API described in api/openapi.yaml.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type Server struct {
	Store      *store.Store
	AdminToken string // creates pairing codes and lists devices; never given to apps
	Now        func() time.Time
	PairingTTL time.Duration
	// OnSync asks the hub to sync now; nil disables POST /v1/sync.
	OnSync func() error

	mu       sync.Mutex
	attempts map[string][]time.Time
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("POST /v1/pair", s.pair)
	mux.HandleFunc("POST /v1/pairing-codes", s.admin(s.newCode))
	mux.HandleFunc("GET /v1/devices", s.admin(s.devices))
	mux.HandleFunc("GET /v1/conversations", s.device(s.conversations))
	mux.HandleFunc("GET /v1/conversations/{id}/messages", s.device(s.messages))
	mux.HandleFunc("GET /v1/search", s.device(s.search))
	mux.HandleFunc("POST /v1/sync", s.device(s.sync))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return t
	}
	return ""
}

func (s *Server) device(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := bearer(r)
		if t == "" || !s.Store.ValidToken(t) {
			writeErr(w, http.StatusUnauthorized, "missing or revoked device token")
			return
		}
		next(w, r)
	}
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := bearer(r)
		if s.AdminToken == "" || subtle.ConstantTimeCompare([]byte(t), []byte(s.AdminToken)) != 1 {
			writeErr(w, http.StatusUnauthorized, "admin token required")
			return
		}
		next(w, r)
	}
}

func (s *Server) newCode(w http.ResponseWriter, r *http.Request) {
	ttl := s.PairingTTL
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	code, err := s.Store.NewPairingCode(ttl, s.now())
	if err != nil {
		writeErr(w, 500, "could not create code")
		return
	}
	writeJSON(w, 200, map[string]any{"code": code, "expires_at": s.now().Add(ttl).UTC()})
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request) {
	d, err := s.Store.Devices()
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	writeJSON(w, 200, d)
}

// tooManyAttempts limits guessing: 10 redemptions per client address per minute.
func (s *Server) tooManyAttempts(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempts == nil {
		s.attempts = map[string][]time.Time{}
	}
	now := s.now()
	kept := s.attempts[key][:0]
	for _, t := range s.attempts[key] {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	s.attempts[key] = kept
	return len(kept) > 10
}

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	if s.tooManyAttempts(host) {
		writeErr(w, http.StatusTooManyRequests, "too many pairing attempts")
		return
	}
	var req struct {
		Code   string `json:"code"`
		Device string `json:"device_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Code == "" {
		writeErr(w, 400, "code is required")
		return
	}
	if req.Device == "" {
		req.Device = "unnamed device"
	}
	tok, err := s.Store.Redeem(req.Code, req.Device, s.now())
	if errors.Is(err, store.ErrBadCode) {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	writeJSON(w, 200, map[string]string{"token": tok})
}

func intParam(r *http.Request, name string, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || n < 0 {
		return def
	}
	return min(n, max)
}

func (s *Server) conversations(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Store.Conversations(max(intParam(r, "limit", 50, 200), 1), intParam(r, "offset", 0, 1<<20))
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	writeJSON(w, 200, map[string]any{"conversations": cs})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	ms, ok, err := s.Store.ConversationMessages(r.PathValue("id"))
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	if !ok {
		writeErr(w, 404, "no such conversation")
		return
	}
	writeJSON(w, 200, map[string]any{"messages": ms})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	hits, err := s.Store.Search(r.URL.Query().Get("q"), max(intParam(r, "limit", 20, 100), 1))
	if errors.Is(err, store.ErrBadQuery) {
		writeErr(w, 400, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	writeJSON(w, 200, map[string]any{"results": hits})
}

func (s *Server) sync(w http.ResponseWriter, r *http.Request) {
	if s.OnSync == nil {
		writeErr(w, 501, "sync is not configured")
		return
	}
	if err := s.OnSync(); err != nil {
		writeErr(w, 502, "mail sync failed: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "synced"})
}
