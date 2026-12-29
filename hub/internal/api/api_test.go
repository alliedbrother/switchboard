package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intents: "a mail account lists conversations", "search finds a word",
// and per-device tokens with one-time pairing (SCR-34 piece 1).

const admin = "admin-secret-for-tests"

type hub struct {
	t   *testing.T
	url string
}

func start(t *testing.T) *hub {
	t.Helper()
	mail := testmail.Start(t)
	mail.AppendFixtures()
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	acct := imapsync.Account{Name: "personal", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}
	srv := &Server{Store: st, AdminToken: admin, OnSync: func() error {
		_, err := imapsync.Sync(context.Background(), acct, st)
		return err
	}}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &hub{t, ts.URL}
}

func (h *hub) do(method, path, token, body string) (int, []byte) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.url+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (h *hub) pairDevice() string {
	h.t.Helper()
	code, b := h.do("POST", "/v1/pairing-codes", admin, "")
	if code != 200 {
		h.t.Fatalf("pairing code: %d %s", code, b)
	}
	var pc struct{ Code string }
	json.Unmarshal(b, &pc)
	code, b = h.do("POST", "/v1/pair", "", `{"code":"`+pc.Code+`","device_name":"Test Mac"}`)
	if code != 200 {
		h.t.Fatalf("pair: %d %s", code, b)
	}
	var tk struct{ Token string }
	json.Unmarshal(b, &tk)
	return tk.Token
}

func TestPairedDeviceListsSyncedConversationsAndSearches(t *testing.T) {
	h := start(t)
	tok := h.pairDevice()
	if code, b := h.do("POST", "/v1/sync", tok, ""); code != 200 {
		t.Fatalf("sync: %d %s", code, b)
	}

	_, b := h.do("GET", "/v1/conversations", tok, "")
	var list struct {
		Conversations []struct {
			ID, Subject  string
			MessageCount int `json:"message_count"`
		}
	}
	if err := json.Unmarshal(b, &list); err != nil || len(list.Conversations) != 4 {
		t.Fatalf("conversations: %v %s", err, b)
	}
	if c := list.Conversations[0]; c.Subject != "Lease renewal for Maple Street" || c.MessageCount != 3 {
		t.Errorf("first = %+v", c)
	}

	code, b := h.do("GET", "/v1/conversations/"+list.Conversations[0].ID+"/messages", tok, "")
	var msgs struct{ Messages []struct{ From, Body string } }
	json.Unmarshal(b, &msgs)
	if code != 200 || len(msgs.Messages) != 3 || msgs.Messages[0].From != "Priya Raman" || !strings.Contains(msgs.Messages[0].Body, "$2,140") {
		t.Errorf("messages: %d %s", code, b)
	}
	if code, _ := h.do("GET", "/v1/conversations/deadbeef/messages", tok, ""); code != 404 {
		t.Errorf("unknown conversation = %d, want 404", code)
	}

	// "quokka" occurs only in one body; "garage" only in the lease thread's last reply.
	_, b = h.do("GET", "/v1/search?q=quokka", tok, "")
	var sr struct {
		Results []struct {
			Conversation struct{ Subject string }
			Snippet      string
		}
	}
	json.Unmarshal(b, &sr)
	if len(sr.Results) != 1 || sr.Results[0].Conversation.Subject != "Café meetup on Saturday" || !strings.Contains(sr.Results[0].Snippet, "[quokka]") {
		t.Errorf("search quokka: %s", b)
	}
	_, b = h.do("GET", "/v1/search?q=garage", tok, "")
	json.Unmarshal(b, &sr)
	if len(sr.Results) != 1 || sr.Results[0].Conversation.Subject != "Lease renewal for Maple Street" {
		t.Errorf("search garage: %s", b)
	}
	if code, _ := h.do("GET", "/v1/search?q=", tok, ""); code != 400 {
		t.Errorf("empty query = %d, want 400", code)
	}
}

func TestInboxNeedsAValidDeviceToken(t *testing.T) {
	h := start(t)
	for _, p := range []string{"/v1/conversations", "/v1/search?q=a", "/v1/conversations/x/messages"} {
		if code, _ := h.do("GET", p, "", ""); code != 401 {
			t.Errorf("%s without token = %d", p, code)
		}
		if code, _ := h.do("GET", p, "not-a-token", ""); code != 401 {
			t.Errorf("%s with bad token = %d", p, code)
		}
	}
	if code, _ := h.do("POST", "/v1/sync", "", ""); code != 401 {
		t.Errorf("sync without token = %d", code)
	}
	if code, _ := h.do("POST", "/v1/pairing-codes", "", ""); code != 401 {
		t.Errorf("pairing code without admin token = %d", code)
	}
	tok := h.pairDevice()
	// A device token is not the admin token.
	if code, _ := h.do("POST", "/v1/pairing-codes", tok, ""); code != 401 {
		t.Errorf("device token created a pairing code: %d", code)
	}
}

func TestPairingCodeWorksOnce(t *testing.T) {
	h := start(t)
	_, b := h.do("POST", "/v1/pairing-codes", admin, "")
	var pc struct{ Code string }
	json.Unmarshal(b, &pc)
	body := `{"code":"` + pc.Code + `","device_name":"iPhone"}`
	if code, _ := h.do("POST", "/v1/pair", "", body); code != 200 {
		t.Fatalf("first redeem = %d", code)
	}
	if code, _ := h.do("POST", "/v1/pair", "", body); code != 403 {
		t.Errorf("second redeem = %d, want 403", code)
	}
	if code, _ := h.do("POST", "/v1/pair", "", `{}`); code != 400 {
		t.Errorf("empty redeem = %d, want 400", code)
	}
}

func TestPairingGuessesAreRateLimited(t *testing.T) {
	h := start(t)
	var last int
	for i := 0; i < 12; i++ {
		last, _ = h.do("POST", "/v1/pair", "", `{"code":"AAAAA-BBBBB-CCCCC"}`)
	}
	if last != 429 {
		t.Errorf("12th guess = %d, want 429", last)
	}
}

func TestSyncFailureIsReportedNotHidden(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	code, _ := st.NewPairingCode(time.Minute, now)
	tok, _ := st.Redeem(code, "Test Mac", now)
	ts := httptest.NewServer((&Server{Store: st, OnSync: func() error { return errors.New("login: invalid credentials") }}).Handler())
	defer ts.Close()
	status, body := (&hub{t, ts.URL}).do("POST", "/v1/sync", tok, "")
	if status != 502 || !strings.Contains(string(body), "invalid credentials") {
		t.Errorf("sync failure = %d %s, want 502 naming the cause", status, body)
	}
}
