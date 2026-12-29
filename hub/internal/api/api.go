// Package api serves the hub's HTTP API described in api/openapi.yaml.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/connector"
	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

// Backend is what the API needs from the hub.
type Backend interface {
	SyncAll(ctx context.Context) error
	AddAccount(ctx context.Context, req hub.AddAccountRequest) (store.Account, error)
	RemoveAccount(id string) error
}

type Server struct {
	Store      *store.Store
	Backend    Backend
	AdminToken string // creates pairing codes and removes devices; never given to apps
	Now        func() time.Time
	PairingTTL time.Duration

	mu       sync.Mutex
	attempts map[string]*window
}

type window struct {
	start time.Time
	n     int
}

const (
	attemptsPerMinute = 10
	maxTrackedClients = 4096
)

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
	mux.HandleFunc("DELETE /v1/devices/current", s.device(s.revokeCurrent))
	mux.HandleFunc("DELETE /v1/devices/{id}", s.admin(s.revokeDevice))
	mux.HandleFunc("GET /v1/accounts", s.device(s.accounts))
	mux.HandleFunc("POST /v1/accounts", s.device(s.addAccount))
	mux.HandleFunc("DELETE /v1/accounts/{id}", s.device(s.removeAccount))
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
	t, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t
}

func (s *Server) device(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if t := bearer(r); t == "" || !s.Store.ValidToken(t) {
			writeErr(w, http.StatusUnauthorized, "missing or revoked device token")
			return
		}
		next(w, r)
	}
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.AdminToken == "" || subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.AdminToken)) != 1 {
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
	writeJSON(w, 200, map[string]any{"devices": d})
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "device id must be a number")
		return
	}
	ok, err := s.Store.RevokeDevice(id)
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	if !ok {
		writeErr(w, 404, "no active device with that id")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "revoked"})
}

// revokeCurrent lets a device remove its own access, as "sign out and revoke" in an app.
func (s *Server) revokeCurrent(w http.ResponseWriter, r *http.Request) {
	id, ok := s.Store.DeviceForToken(bearer(r))
	if ok {
		_, err := s.Store.RevokeDevice(id)
		if err != nil {
			writeErr(w, 500, "store error")
			return
		}
	}
	writeJSON(w, 200, map[string]string{"status": "revoked"})
}

// tooManyAttempts limits guessing to attemptsPerMinute per client address.
// State is bounded: expired windows are dropped and, when the table is full
// of live windows, new addresses are refused rather than stored.
func (s *Server) tooManyAttempts(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempts == nil {
		s.attempts = map[string]*window{}
	}
	now := s.now()
	w := s.attempts[key]
	if w == nil || now.Sub(w.start) >= time.Minute {
		if w == nil && len(s.attempts) >= maxTrackedClients {
			for k, v := range s.attempts {
				if now.Sub(v.start) >= time.Minute {
					delete(s.attempts, k)
				}
			}
			if len(s.attempts) >= maxTrackedClients {
				return true
			}
		}
		w = &window{start: now}
		s.attempts[key] = w
	}
	w.n++
	return w.n > attemptsPerMinute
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

type accountView struct {
	store.Account
	Capabilities connector.Capabilities `json:"capabilities"`
}

func view(a store.Account) accountView {
	c := connector.Capabilities{}
	if a.Kind == "imap" {
		c = imapsync.Connector{}.Capabilities()
	}
	return accountView{a, c}
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	as, err := s.Store.Accounts()
	if err != nil {
		writeErr(w, 500, "store error")
		return
	}
	out := []accountView{}
	for _, a := range as {
		out = append(out, view(a))
	}
	writeJSON(w, 200, map[string]any{"accounts": out})
}

func (s *Server) addAccount(w http.ResponseWriter, r *http.Request) {
	var req hub.AddAccountRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, 400, "invalid account")
		return
	}
	a, err := s.Backend.AddAccount(r.Context(), req)
	var inv hub.ErrInvalid
	var auth *imapsync.AuthError
	switch {
	case errors.As(err, &inv):
		writeErr(w, 400, inv.Msg)
	case errors.Is(err, store.ErrAccountExists):
		writeErr(w, 409, err.Error())
	case errors.As(err, &auth):
		writeErr(w, 422, "the mail server rejected the user name or password")
	case err != nil:
		writeErr(w, 502, "could not read the mailbox: "+err.Error())
	default:
		writeJSON(w, 201, view(a))
	}
}

func (s *Server) removeAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.Backend.RemoveAccount(r.PathValue("id")); err != nil {
		writeErr(w, 500, "could not remove the account")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "removed"})
}

func (s *Server) conversations(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Store.Conversations(r.URL.Query().Get("account"), max(intParam(r, "limit", 50, 200), 1), intParam(r, "offset", 0, 1<<20))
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
	if s.Backend == nil {
		writeErr(w, 501, "sync is not configured")
		return
	}
	if err := s.Backend.SyncAll(r.Context()); err != nil {
		writeErr(w, 502, "mail sync failed: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "synced"})
}
