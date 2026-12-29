package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Intent: "search finds a word" (SCR-34 piece 1) and per-device pairing.

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func msg(uid uint32, thread, subject, body string, at time.Time) Message {
	return Message{Account: "personal", Folder: "INBOX", UIDValidity: 1, UID: uid, MessageID: thread + "-" + subject,
		ThreadKey: thread, Subject: subject, FromName: "Priya Raman", FromAddr: "priya@example.net", SentAt: at, Body: body}
}

func seeded(t *testing.T) *Store {
	s := open(t)
	d := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	for _, m := range []Message{
		msg(1, "t1", "Lease renewal", "The garage fee is waived this year.", d),
		msg(2, "t2", "Quokka sketches", "Bring the sketches to the café.", d.Add(time.Hour)),
		msg(3, "t3", "Statement ready", "Your balance is available.", d.Add(2*time.Hour)),
	} {
		if _, err := s.AddMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestSearchFindsWordInBodyAndSubject(t *testing.T) {
	s := seeded(t)
	cases := []struct {
		q       string
		subject string // "" means no result
	}{
		{"garage", "Lease renewal"},     // body only
		{"quokka", "Quokka sketches"},   // subject only
		{"CAFE", "Quokka sketches"},     // accents and case folded
		{"café", "Quokka sketches"},     // accented query
		{"priya", "Lease renewal"},      // sender is searchable (3 hits, newest first below)
		{"garage fee", "Lease renewal"}, // all words must match
		{"garage quokka", ""},           // words from different mails
		{"zebra", ""},
	}
	for _, c := range cases {
		hits, err := s.Search(c.q, 10)
		if err != nil {
			t.Errorf("%q: %v", c.q, err)
			continue
		}
		if c.subject == "" {
			if len(hits) != 0 {
				t.Errorf("%q: want no hits, got %d", c.q, len(hits))
			}
			continue
		}
		found := false
		for _, h := range hits {
			found = found || h.Conversation.Subject == c.subject
		}
		if !found {
			t.Errorf("%q: %q not in results %+v", c.q, c.subject, hits)
		}
	}
	hits, _ := s.Search("garage", 10)
	if len(hits) != 1 || hits[0].Snippet != "The [garage] fee is waived this year." {
		t.Errorf("snippet = %+v", hits)
	}
}

func TestSearchNeverReachesTheFTSParser(t *testing.T) {
	s := seeded(t)
	for _, q := range []string{`garage"`, `garage OR quokka`, `NEAR(garage fee)`, `subject:garage`, `garage*`, `"`, `)(`} {
		if _, err := s.Search(q, 10); err != nil && !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: FTS5 error leaked: %v", q, err)
		}
	}
	// OR is a plain word here, so the two-topic query matches nothing.
	if hits, _ := s.Search("garage OR quokka", 10); len(hits) != 0 {
		t.Errorf("operator was interpreted: %+v", hits)
	}
	for _, q := range []string{"", "   ", "!!!"} {
		if _, err := s.Search(q, 10); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: err = %v, want ErrBadQuery", q, err)
		}
	}
}

func TestDuplicateMessageIsIgnored(t *testing.T) {
	s := open(t)
	m := msg(1, "t1", "Hi", "body", time.Now())
	if ok, _ := s.AddMessage(m); !ok {
		t.Fatal("first add should store")
	}
	if ok, _ := s.AddMessage(m); ok {
		t.Fatal("second add should be ignored")
	}
	if hits, _ := s.Search("body", 10); len(hits) != 1 {
		t.Errorf("duplicate indexed twice: %d hits", len(hits))
	}
}

func TestUIDValidityChangeDropsFolderFromSearch(t *testing.T) {
	s := seeded(t)
	if err := s.ResetFolder("personal", "INBOX"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search("garage", 10); len(hits) != 0 {
		t.Errorf("reset folder still searchable: %+v", hits)
	}
	if cs, _ := s.Conversations(10, 0); len(cs) != 0 {
		t.Errorf("reset folder still listed: %+v", cs)
	}
}

func TestConversationsNewestFirstAndPaged(t *testing.T) {
	s := seeded(t)
	cs, _ := s.Conversations(2, 0)
	if len(cs) != 2 || cs[0].Subject != "Statement ready" || cs[1].Subject != "Quokka sketches" {
		t.Fatalf("page 1 = %+v", cs)
	}
	cs, _ = s.Conversations(2, 2)
	if len(cs) != 1 || cs[0].Subject != "Lease renewal" {
		t.Fatalf("page 2 = %+v", cs)
	}
}

func TestPairingCodeRedeemsOnceAndExpires(t *testing.T) {
	s := open(t)
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	code, err := s.NewPairingCode(10*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.Redeem(code, "Sai's iPhone", now.Add(time.Minute))
	if err != nil || !s.ValidToken(tok) {
		t.Fatalf("redeem: %v valid=%v", err, s.ValidToken(tok))
	}
	if _, err := s.Redeem(code, "attacker", now.Add(2*time.Minute)); !errors.Is(err, ErrBadCode) {
		t.Errorf("reused code: %v", err)
	}
	old, _ := s.NewPairingCode(10*time.Minute, now)
	if _, err := s.Redeem(old, "late", now.Add(11*time.Minute)); !errors.Is(err, ErrBadCode) {
		t.Errorf("expired code: %v", err)
	}
	if _, err := s.Redeem("AAAAA-BBBBB-CCCCC", "guess", now); !errors.Is(err, ErrBadCode) {
		t.Errorf("guessed code: %v", err)
	}
	devs, _ := s.Devices()
	if len(devs) != 1 || devs[0].Name != "Sai's iPhone" {
		t.Errorf("devices = %+v", devs)
	}
	if err := s.RevokeDevice(devs[0].ID); err != nil || s.ValidToken(tok) {
		t.Errorf("revoked token still valid")
	}
}
