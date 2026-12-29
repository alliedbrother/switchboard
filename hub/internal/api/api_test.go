package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/mailsim"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intents: "a mail account lists conversations", "search finds a word", per-device tokens
// with one-time pairing and removal (SCR-34 piece 1), over real HTTP.

const admin = "admin-secret-for-tests"

type env struct {
	t    *testing.T
	url  string
	st   *store.Store
	mail *testmail.Server
	hub  *hub.Hub
	vlt  *secret.Vault
}

// start runs the API over HTTP with one seeded account reading the test mailbox.
func start(t *testing.T) *env {
	t.Helper()
	mail := testmail.Start(t)
	mail.AppendFixtures()
	dir := t.TempDir()
	if err := secret.GenerateMasterKey(filepath.Join(dir, "k")); err != nil {
		t.Fatal(err)
	}
	key, _ := secret.LoadMasterKey(filepath.Join(dir, "k"))
	v, err := secret.OpenVault(filepath.Join(dir, "v.enc"), key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	v.Set("imap-seed", testmail.Password)
	h := &hub.Hub{Store: st, Vault: v, Resolver: secret.Resolver{Vault: v}}
	h.Seed([]store.Account{{ID: store.AccountID(mail.Addr, testmail.User), Name: "personal", Kind: "imap", Addr: mail.Addr, Security: "none",
		User: testmail.User, Folders: []string{"INBOX"}, SecretName: "vault:imap-seed"}})
	ts := httptest.NewServer((&Server{Store: st, Backend: h, AdminToken: admin}).Handler())
	t.Cleanup(ts.Close)
	return &env{t, ts.URL, st, mail, h, v}
}

func (e *env) do(method, path, token, body string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *env) pairDevice() string {
	e.t.Helper()
	code, b := e.do("POST", "/v1/pairing-codes", admin, "")
	if code != 200 {
		e.t.Fatalf("pairing code: %d %s", code, b)
	}
	var pc struct{ Code string }
	json.Unmarshal(b, &pc)
	code, b = e.do("POST", "/v1/pair", "", `{"code":"`+pc.Code+`","device_name":"Test Mac"}`)
	if code != 200 {
		e.t.Fatalf("pair: %d %s", code, b)
	}
	var tk struct{ Token string }
	json.Unmarshal(b, &tk)
	return tk.Token
}

func (e *env) syncedDevice() string {
	tok := e.pairDevice()
	if code, b := e.do("POST", "/v1/sync", tok, ""); code != 200 {
		e.t.Fatalf("sync: %d %s", code, b)
	}
	return tok
}

func TestPairedDeviceListsSyncedConversationsAndSearches(t *testing.T) {
	e := start(t)
	tok := e.syncedDevice()

	_, b := e.do("GET", "/v1/conversations", tok, "")
	var list struct {
		Conversations []struct {
			ID, Subject, Account string
			MessageCount         int `json:"message_count"`
		}
	}
	if err := json.Unmarshal(b, &list); err != nil || len(list.Conversations) != 4 {
		t.Fatalf("conversations: %v %s", err, b)
	}
	if c := list.Conversations[0]; c.Subject != "Lease renewal for Maple Street" || c.MessageCount != 3 || c.Account != "personal" {
		t.Errorf("first = %+v", c)
	}
	code, b := e.do("GET", "/v1/conversations/"+list.Conversations[0].ID+"/messages", tok, "")
	var msgs struct{ Messages []struct{ From, Body string } }
	json.Unmarshal(b, &msgs)
	if code != 200 || len(msgs.Messages) != 3 || msgs.Messages[0].From != "Priya Raman" || !strings.Contains(msgs.Messages[0].Body, "$2,140") {
		t.Errorf("messages: %d %s", code, b)
	}
	if code, _ := e.do("GET", "/v1/conversations/deadbeef/messages", tok, ""); code != 404 {
		t.Errorf("unknown conversation = %d, want 404", code)
	}

	type sr struct {
		Results []struct {
			Conversation struct{ Subject string }
			Snippet      string
		}
	}
	for q, want := range map[string]struct{ subject, snippet string }{
		"quokka":    {"Café meetup on Saturday", "Bring the [quokka] sketches!"}, // body-only word
		"garage":    {"Lease renewal for Maple Street", "[garage]"},              // last reply's body
		"statement": {"Your December statement is ready", "[statement]"},         // subject and html body
		"Orbit":     {"Your December statement is ready", "[Orbit]"},             // sender only
	} {
		_, b = e.do("GET", "/v1/search?q="+q, tok, "")
		var r sr
		json.Unmarshal(b, &r)
		if len(r.Results) != 1 || r.Results[0].Conversation.Subject != want.subject || !strings.Contains(r.Results[0].Snippet, want.snippet) {
			t.Errorf("search %q: %s", q, b)
		}
	}
	if code, _ := e.do("GET", "/v1/search?q=", tok, ""); code != 400 {
		t.Errorf("empty query = %d, want 400", code)
	}
	if _, b := e.do("GET", "/v1/search?q=zebra", tok, ""); !strings.Contains(string(b), `"results":[]`) {
		t.Errorf("no-match search = %s", b)
	}
}

func TestInboxNeedsAValidDeviceToken(t *testing.T) {
	e := start(t)
	for _, p := range []string{"/v1/conversations", "/v1/search?q=a", "/v1/conversations/x/messages", "/v1/accounts"} {
		if code, _ := e.do("GET", p, "", ""); code != 401 {
			t.Errorf("%s without token = %d", p, code)
		}
		if code, _ := e.do("GET", p, "not-a-token", ""); code != 401 {
			t.Errorf("%s with bad token = %d", p, code)
		}
	}
	for _, c := range [][2]string{{"POST", "/v1/sync"}, {"POST", "/v1/accounts"}, {"DELETE", "/v1/accounts/x"}, {"DELETE", "/v1/devices/current"}} {
		if code, _ := e.do(c[0], c[1], "", ""); code != 401 {
			t.Errorf("%s %s without token = %d", c[0], c[1], code)
		}
	}
	tok := e.pairDevice()
	// A device token is not the admin token.
	for _, c := range [][2]string{{"POST", "/v1/pairing-codes"}, {"GET", "/v1/devices"}, {"DELETE", "/v1/devices/1"}} {
		if code, _ := e.do(c[0], c[1], tok, ""); code != 401 {
			t.Errorf("device token on admin route %s %s = %d", c[0], c[1], code)
		}
	}
}

func TestPairingCodeWorksOnce(t *testing.T) {
	e := start(t)
	_, b := e.do("POST", "/v1/pairing-codes", admin, "")
	var pc struct{ Code string }
	json.Unmarshal(b, &pc)
	body := `{"code":"` + pc.Code + `","device_name":"iPhone"}`
	if code, _ := e.do("POST", "/v1/pair", "", body); code != 200 {
		t.Fatalf("first redeem = %d", code)
	}
	if code, _ := e.do("POST", "/v1/pair", "", body); code != 403 {
		t.Errorf("second redeem = %d, want 403", code)
	}
	if code, _ := e.do("POST", "/v1/pair", "", `{}`); code != 400 {
		t.Errorf("empty redeem = %d, want 400", code)
	}
}

func TestPairingGuessesAreRateLimited(t *testing.T) {
	e := start(t)
	var last int
	for i := 0; i < 12; i++ {
		last, _ = e.do("POST", "/v1/pair", "", `{"code":"AAAAA-BBBBB-CCCCC"}`)
	}
	if last != 429 {
		t.Errorf("12th guess = %d, want 429", last)
	}
}

func TestRateLimiterStateIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	s := &Server{Now: func() time.Time { return now }}
	for i := 0; i < maxTrackedClients+500; i++ {
		s.tooManyAttempts("10.0." + strconv.Itoa(i/250) + "." + strconv.Itoa(i%250))
	}
	if len(s.attempts) > maxTrackedClients {
		t.Fatalf("limiter holds %d addresses, cap is %d", len(s.attempts), maxTrackedClients)
	}
	// Expired windows are released, so new clients are served again.
	now = now.Add(2 * time.Minute)
	if s.tooManyAttempts("192.0.2.1") {
		t.Error("a new client was refused after old windows expired")
	}
	if len(s.attempts) > maxTrackedClients {
		t.Errorf("table grew to %d", len(s.attempts))
	}
	// A repeated client keeps one entry, not one per attempt.
	before := len(s.attempts)
	for i := 0; i < 50; i++ {
		s.tooManyAttempts("192.0.2.1")
	}
	if len(s.attempts) != before {
		t.Errorf("repeat attempts added entries: %d -> %d", before, len(s.attempts))
	}
}

func TestRemovedDeviceGets401OverHTTP(t *testing.T) {
	e := start(t)
	phone, mac := e.pairDevice(), e.pairDevice()
	_, b := e.do("GET", "/v1/devices", admin, "")
	var dl struct{ Devices []struct{ ID int64 } }
	json.Unmarshal(b, &dl)
	if len(dl.Devices) != 2 {
		t.Fatalf("devices = %s", b)
	}
	if code, _ := e.do("GET", "/v1/conversations", phone, ""); code != 200 {
		t.Fatalf("phone before removal = %d", code)
	}
	if code, _ := e.do("DELETE", "/v1/devices/"+strconv.FormatInt(dl.Devices[0].ID, 10), admin, ""); code != 200 {
		t.Fatalf("remove = %d", code)
	}
	if code, _ := e.do("GET", "/v1/conversations", phone, ""); code != 401 {
		t.Errorf("removed phone's token = %d, want 401", code)
	}
	if code, _ := e.do("GET", "/v1/conversations", mac, ""); code != 200 {
		t.Errorf("the other device must keep working, got %d", code)
	}
	if code, _ := e.do("DELETE", "/v1/devices/"+strconv.FormatInt(dl.Devices[0].ID, 10), admin, ""); code != 404 {
		t.Errorf("removing twice = %d, want 404", code)
	}
	if code, _ := e.do("DELETE", "/v1/devices/abc", admin, ""); code != 400 {
		t.Errorf("bad id = %d, want 400", code)
	}
	// A device can remove its own access.
	if code, _ := e.do("DELETE", "/v1/devices/current", mac, ""); code != 200 {
		t.Errorf("self revoke = %d", code)
	}
	if code, _ := e.do("GET", "/v1/conversations", mac, ""); code != 401 {
		t.Errorf("self-revoked token = %d, want 401", code)
	}
}

func TestAddingAnAccountListsItsMailAndFindsAWord(t *testing.T) {
	e := start(t)
	tok := e.pairDevice()
	// A second disposable mailbox, added the way the Mac app adds one.
	other, err := mailsim.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.Append([]byte("From: Ana Lima <ana@example.net>\r\nSubject: Trip photos\r\nMessage-ID: <t1@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\nThe zeppelin ride was wonderful.\r\n"))
	body := `{"name":"travel","addr":"` + other.Addr + `","security":"none","user":"` + mailsim.User + `","password":"` + mailsim.Password + `"}`
	code, b := e.do("POST", "/v1/accounts", tok, body)
	if code != 201 || !strings.Contains(string(b), `"read_only":true`) || strings.Contains(string(b), mailsim.Password) {
		t.Fatalf("add = %d %s", code, b)
	}
	_, b = e.do("GET", "/v1/search?q=zeppelin", tok, "")
	if !strings.Contains(string(b), `"account":"travel"`) || !strings.Contains(string(b), "Trip photos") {
		t.Errorf("search in new account: %s", b)
	}
	_, b = e.do("GET", "/v1/conversations", tok, "")
	var list struct {
		Conversations []struct {
			Subject, Account string
			AccountID        string `json:"account_id"`
		}
	}
	json.Unmarshal(b, &list)
	var travelID string
	for _, c := range list.Conversations {
		if c.Account == "travel" {
			travelID = c.AccountID
		}
	}
	if travelID == "" {
		t.Fatalf("new account's conversation missing: %s", b)
	}
	if _, b := e.do("GET", "/v1/conversations?account="+travelID, tok, ""); strings.Count(string(b), `"subject"`) != 1 {
		t.Errorf("account filter: %s", b)
	}
	// The password sits only in the encrypted vault, never in the store or the accounts list.
	if _, b := e.do("GET", "/v1/accounts", tok, ""); strings.Contains(string(b), mailsim.Password) {
		t.Error("accounts list leaks the password")
	}
	if code, _ := e.do("DELETE", "/v1/accounts/"+travelID, tok, ""); code != 200 {
		t.Errorf("remove = %d", code)
	}
	if _, b := e.do("GET", "/v1/search?q=zeppelin", tok, ""); strings.Contains(string(b), "Trip photos") {
		t.Error("removed account's mail is still searchable")
	}
	if _, ok, _ := e.vlt.Get("imap-" + travelID); ok {
		t.Error("removed account's password is still in the vault")
	}
}

func TestAddAccountRejections(t *testing.T) {
	e := start(t)
	tok := e.pairDevice()
	good := func(user, pw, sec, addr string) string {
		return `{"name":"x","addr":"` + addr + `","security":"` + sec + `","user":"` + user + `","password":"` + pw + `"}`
	}
	other, _ := mailsim.Start()
	defer other.Close()
	if code, b := e.do("POST", "/v1/accounts", tok, good(mailsim.User, "wrong", "none", other.Addr)); code != 422 || !strings.Contains(string(b), "rejected") {
		t.Errorf("wrong password = %d %s, want 422", code, b)
	}
	if accts, _ := e.st.Accounts(); len(accts) != 1 {
		t.Errorf("rejected account was kept: %+v", accts)
	}
	for name, body := range map[string]string{
		"remote plaintext": good("u", "p", "none", "mail.example.org:143"),
		"no server port":   good("u", "p", "tls", "mail.example.org"),
		"empty password":   good("u", "", "tls", "mail.example.org:993"),
		"unknown security": good("u", "p", "ssl3", "mail.example.org:993"),
		"not json":         "{",
	} {
		if code, _ := e.do("POST", "/v1/accounts", tok, body); code != 400 {
			t.Errorf("%s = %d, want 400", name, code)
		}
	}
	e.do("POST", "/v1/sync", tok, "")
	dup := `{"name":"second","addr":"` + e.mail.Addr + `","security":"none","user":"` + mailsim.User + `","password":"` + mailsim.Password + `"}`
	if code, _ := e.do("POST", "/v1/accounts", tok, dup); code != 409 {
		t.Errorf("same server and login again = %d, want 409", code)
	}
}

func TestRejectedPasswordIsAnAccountFailureNotAnEmptyInbox(t *testing.T) {
	e := start(t)
	tok := e.pairDevice()
	e.vlt.Set("imap-seed", "changed-password")
	code, b := e.do("POST", "/v1/sync", tok, "")
	if code != 502 || !strings.Contains(string(b), "login rejected") {
		t.Fatalf("sync = %d %s, want 502 naming the rejected login", code, b)
	}
	_, b = e.do("GET", "/v1/accounts", tok, "")
	var al struct {
		Accounts []struct {
			LastError string `json:"last_error"`
		}
	}
	json.Unmarshal(b, &al)
	if len(al.Accounts) != 1 || !strings.Contains(al.Accounts[0].LastError, "login rejected") {
		t.Errorf("accounts = %s", b)
	}
	// A mailbox that is genuinely empty has no error.
	e.vlt.Set("imap-seed", testmail.Password)
	empty, _ := mailsim.Start()
	defer empty.Close()
	code, b = e.do("POST", "/v1/accounts", tok, `{"name":"empty","addr":"`+empty.Addr+`","security":"none","user":"`+mailsim.User+`","password":"`+mailsim.Password+`"}`)
	if code != 201 || !strings.Contains(string(b), `"last_error":""`) {
		t.Errorf("empty mailbox = %d %s", code, b)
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
	ts := httptest.NewServer((&Server{Store: st, Backend: errBackend{}}).Handler())
	defer ts.Close()
	status, body := (&env{t: t, url: ts.URL}).do("POST", "/v1/sync", tok, "")
	if status != 502 || !strings.Contains(string(body), "network is unreachable") {
		t.Errorf("sync failure = %d %s, want 502 naming the cause", status, body)
	}
}

type errBackend struct{}

func (errBackend) SyncAll(context.Context) error { return errors.New("network is unreachable") }
func (errBackend) AddAccount(context.Context, hub.AddAccountRequest) (store.Account, error) {
	return store.Account{}, errors.New("unused")
}
func (errBackend) RemoveAccount(string) error { return nil }

// Intent (finding "scenario-adverse-assertions"): a pairing code that was not redeemed in time is
// refused over HTTP and never yields a token.
func TestExpiredPairingCodeIsRefusedOverHTTP(t *testing.T) {
	e := start(t)
	code, err := e.st.NewPairingCode(10*time.Minute, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	status, body := e.do("POST", "/v1/pair", "", `{"code":"`+code+`","device_name":"Late phone"}`)
	if status != 403 || strings.Contains(string(body), "token") {
		t.Errorf("expired code redeemed: %d %s", status, body)
	}
	if ds, _ := e.st.Devices(); len(ds) != 0 {
		t.Errorf("a device was created from an expired code: %+v", ds)
	}
}

// Intent (finding "scenario-adverse-assertions"): once a device is removed, every route that serves a
// device refuses its token, not only the inbox listing.
func TestRevokedDeviceIsRefusedOnEveryDeviceRoute(t *testing.T) {
	e := start(t)
	tok := e.syncedDevice()
	if code, _ := e.do("DELETE", "/v1/devices/current", tok, ""); code != 200 {
		t.Fatalf("revoke = %d", code)
	}
	for _, r := range []struct{ method, path, body string }{
		{"GET", "/v1/accounts", ""},
		{"POST", "/v1/accounts", `{"name":"x","addr":"127.0.0.1:1","security":"none","user":"u","password":"p"}`},
		{"DELETE", "/v1/accounts/abc", ""},
		{"GET", "/v1/conversations", ""},
		{"GET", "/v1/conversations/abc/messages", ""},
		{"GET", "/v1/search?q=quokka", ""},
		{"POST", "/v1/sync", ""},
		{"DELETE", "/v1/devices/current", ""},
	} {
		if code, _ := e.do(r.method, r.path, tok, r.body); code != 401 {
			t.Errorf("%s %s with a revoked token = %d, want 401", r.method, r.path, code)
		}
	}
}
