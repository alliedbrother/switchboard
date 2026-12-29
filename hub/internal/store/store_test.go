package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Intents: "search finds a word" and per-device pairing (SCR-34 piece 1), plus the
// review findings on identity, rebuilds, threading, search shape and names.

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// withAccounts opens a store holding empty accounts with these ids; mail is stored only for known accounts.
func withAccounts(t *testing.T, ids ...string) *Store {
	t.Helper()
	s := open(t)
	for _, id := range ids {
		if err := s.AddAccount(Account{ID: id, Name: id, Kind: "imap", Addr: id + ":993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:" + id}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func msg(uid uint32, thread, subject, body string, at time.Time) Message {
	return Message{Account: "acct1", Folder: "INBOX", UIDValidity: 1, UID: uid, MessageID: thread + "-" + subject,
		ThreadKey: thread, Subject: subject, FromName: "Priya Raman", FromAddr: "priya@example.net", SentAt: at, Body: body}
}

func seeded(t *testing.T) *Store {
	s := open(t)
	if err := s.AddAccount(Account{ID: "acct1", Name: "personal", Kind: "imap", Addr: "h:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:x"}); err != nil {
		t.Fatal(err)
	}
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
		if len(hits) != 1 || hits[0].Conversation.Subject != c.subject {
			t.Errorf("%q: want exactly %q, got %+v", c.q, c.subject, hits)
		}
	}
}

func TestSearchSnippetComesFromTheMatchingColumn(t *testing.T) {
	s := seeded(t)
	for q, want := range map[string]string{
		"garage": "The [garage] fee is waived this year.", // body hit
		"quokka": "[Quokka] sketches",                     // subject hit: not the body text
		"priya":  "[Priya] Raman priya@example.net",       // sender hit
	} {
		hits, _ := s.Search(q, 10)
		if len(hits) == 0 || (q != "priya" && hits[0].Snippet != want) || !strings.Contains(hits[len(hits)-1].Snippet, "[") {
			t.Errorf("%q: snippet = %+v, want %q", q, hits, want)
		}
	}
}

func TestSearchLimitCountsConversationsNotMessages(t *testing.T) {
	s := withAccounts(t, "acct1")
	d := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// A thread of 6 matching messages must not push 2 other matching conversations out of a limit of 3.
	for i := 0; i < 6; i++ {
		m := msg(uint32(i+1), "big", "Big thread", "invoice number one", d.Add(time.Duration(i)*time.Minute))
		m.MessageID = "big-" + string(rune('a'+i))
		s.AddMessage(m)
	}
	s.AddMessage(msg(10, "o1", "Other one", "invoice attached", d))
	s.AddMessage(msg(11, "o2", "Other two", "invoice attached", d))
	hits, err := s.Search("invoice", 3)
	if err != nil || len(hits) != 3 {
		t.Fatalf("hits = %d, err %v; want 3 distinct conversations", len(hits), err)
	}
	seen := map[string]bool{}
	for _, h := range hits {
		seen[h.Conversation.ID] = true
	}
	if len(seen) != 3 {
		t.Errorf("conversations repeated in results: %+v", hits)
	}
}

func TestSearchNeverReachesTheFTSParser(t *testing.T) {
	s := seeded(t)
	for _, q := range []string{`garage"`, `garage OR quokka`, `NEAR(garage fee)`, `subject:garage`, `garage*`, `"`, `)(`} {
		if _, err := s.Search(q, 10); err != nil && !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: FTS5 error leaked: %v", q, err)
		}
	}
	if hits, _ := s.Search("garage OR quokka", 10); len(hits) != 0 {
		t.Errorf("operator was interpreted: %+v", hits)
	}
	for _, q := range []string{"", "   ", "!!!"} {
		if _, err := s.Search(q, 10); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: err = %v, want ErrBadQuery", q, err)
		}
	}
}

func (s *Store) ftsRows(t *testing.T) int {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDuplicateMessageIsStoredAndIndexedOnce(t *testing.T) {
	s := withAccounts(t, "acct1")
	m := msg(1, "t1", "Hi", "body", time.Now())
	if ok, _ := s.AddMessage(m); !ok {
		t.Fatal("first add should store")
	}
	if ok, _ := s.AddMessage(m); ok {
		t.Fatal("second add should be ignored")
	}
	if n, _ := s.MessageCount(); n != 1 || s.ftsRows(t) != 1 {
		t.Errorf("rows = %d, fts rows = %d, want 1 and 1", n, s.ftsRows(t))
	}
}

func TestSameMessageInAnotherFolderIsNotStoredTwice(t *testing.T) {
	s := withAccounts(t, "acct1", "acct2")
	inbox := msg(1, "t1", "Hi", "body", time.Now())
	archive := inbox
	archive.Folder, archive.UID = "Archive", 7
	s.AddMessage(inbox)
	if ok, _ := s.AddMessage(archive); ok {
		t.Error("copy in Archive was stored again")
	}
	if n, _ := s.MessageCount(); n != 1 || s.ftsRows(t) != 1 {
		t.Errorf("rows = %d, fts rows = %d", n, s.ftsRows(t))
	}
	// The same Message-ID in a different account is a different message.
	other := inbox
	other.Account = "acct2"
	if ok, _ := s.AddMessage(other); !ok {
		t.Error("another account's copy must be stored")
	}
}

func TestAccountIdentityComesFromServerAndLoginNotName(t *testing.T) {
	a, b := AccountID("IMAP.example.org:993", "sai"), AccountID("imap.example.org:993", "sai")
	if a != b {
		t.Error("host case must not change identity")
	}
	if AccountID("imap.example.org:993", "other") == a {
		t.Error("another login must have another identity")
	}
	s := seeded(t)
	err := s.AddAccount(Account{ID: "acct9", Name: "personal", Kind: "imap", Addr: "h:993", Security: "tls", User: "z", Folders: []string{"INBOX"}, SecretName: "vault:y"})
	if !errors.Is(err, ErrAccountExists) {
		t.Errorf("reusing a name: %v", err)
	}
}

func TestRebuildKeepsOldMailUntilCommitted(t *testing.T) {
	s := seeded(t)
	s.SetSyncPosition("acct1", "INBOX", 1, 3)
	if err := s.BeginRebuild("acct1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	staged := msg(1, "n1", "Renumbered mail", "fresh text zebra", time.Now())
	staged.UIDValidity, staged.Staged = 2, true
	staged.MessageID = "renumbered-1"
	if ok, err := s.AddMessage(staged); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// Before the commit: old mail readable and searchable, staged mail invisible.
	if cs, _ := s.Conversations("", 10, 0); len(cs) != 3 {
		t.Errorf("during rebuild: %d conversations, want the 3 old ones", len(cs))
	}
	if h, _ := s.Search("garage", 10); len(h) != 1 {
		t.Error("old mail lost from search during rebuild")
	}
	if h, _ := s.Search("zebra", 10); len(h) != 0 {
		t.Error("staged mail visible before commit")
	}
	// A failed rebuild is discarded without touching old mail.
	if err := s.BeginRebuild("acct1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.MessageCount(); n != 3 {
		t.Fatalf("old mail count = %d after discarding staged rows", n)
	}
	staged.UID = 2
	s.AddMessage(staged)
	if err := s.CommitRebuild("acct1", "INBOX", 2, 2); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.Search("zebra", 10); len(h) != 1 {
		t.Error("committed mail not searchable")
	}
	if h, _ := s.Search("garage", 10); len(h) != 0 {
		t.Error("old mail survived the commit")
	}
	if v, last, _ := s.SyncPosition("acct1", "INBOX"); v != 2 || last != 2 {
		t.Errorf("position = %d/%d", v, last)
	}
	if s.ftsRows(t) != 1 {
		t.Errorf("fts rows = %d, want 1", s.ftsRows(t))
	}
}

func TestJoinThreadMovesProvisionalThreads(t *testing.T) {
	s := withAccounts(t, "acct1")
	d := time.Now()
	child := msg(1, "P", "Re: Plan", "child body", d)
	child.MessageID = "G"
	s.AddMessage(child)
	if err := s.JoinThread("acct1", "P", "R", false, "INBOX"); err != nil {
		t.Fatal(err)
	}
	cs, _ := s.Conversations("", 10, 0)
	if len(cs) != 1 {
		t.Fatal(cs)
	}
	if k, _ := s.ThreadKeyFor("acct1", "G", false, "INBOX"); k != "R" {
		t.Errorf("thread key = %q, want R", k)
	}
	if _, ok, _ := s.ConversationMessages(cs[0].ID); !ok {
		t.Error("moved thread's conversation id does not resolve")
	}
}

func TestParticipantNamesStayIntactWithCommas(t *testing.T) {
	s := withAccounts(t, "acct1")
	d := time.Now()
	a := msg(1, "t", "Hi", "x", d)
	a.FromName, a.MessageID = "Raman, Priya", "m1"
	b := msg(2, "t", "Re: Hi", "y", d.Add(time.Minute))
	b.FromName, b.FromAddr, b.MessageID = "Sai Akhil", "sai@example.org", "m2"
	s.AddMessage(a)
	s.AddMessage(b)
	cs, _ := s.Conversations("", 10, 0)
	want := []string{"Raman, Priya", "Sai Akhil"}
	if len(cs) != 1 || !reflect.DeepEqual(cs[0].Participants, want) {
		t.Errorf("participants = %+v, want %v", cs, want)
	}
	hits, _ := s.Search("priya", 10)
	if len(hits) != 1 || !reflect.DeepEqual(hits[0].Conversation.Participants, want) {
		t.Errorf("search participants = %+v", hits)
	}
}

func TestConversationsNewestFirstPagedAndFilteredByAccount(t *testing.T) {
	s := seeded(t)
	cs, _ := s.Conversations("", 2, 0)
	if len(cs) != 2 || cs[0].Subject != "Statement ready" || cs[1].Subject != "Quokka sketches" || cs[0].Account != "personal" {
		t.Fatalf("page 1 = %+v", cs)
	}
	cs, _ = s.Conversations("", 2, 2)
	if len(cs) != 1 || cs[0].Subject != "Lease renewal" {
		t.Fatalf("page 2 = %+v", cs)
	}
	if cs, _ := s.Conversations("nobody", 10, 0); len(cs) != 0 {
		t.Errorf("other account's filter returned %+v", cs)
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
	if ok, err := s.RevokeDevice(devs[0].ID); !ok || err != nil || s.ValidToken(tok) {
		t.Errorf("revoke: ok=%v err=%v stillValid=%v", ok, err, s.ValidToken(tok))
	}
	if ok, _ := s.RevokeDevice(devs[0].ID); ok {
		t.Error("revoking twice should report nothing to revoke")
	}
}

func TestFailedDeviceInsertDoesNotSpendTheCode(t *testing.T) {
	s := open(t)
	now := time.Now()
	code, _ := s.NewPairingCode(time.Minute, now)
	// Make the device insert fail: the devices table is gone.
	if _, err := s.db.Exec(`DROP TABLE devices`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Redeem(code, "d", now); err == nil {
		t.Fatal("redeem should fail without a devices table")
	}
	s.db.Exec(`CREATE TABLE devices (id INTEGER PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0)`)
	if _, err := s.Redeem(code, "d", now); err != nil {
		t.Errorf("code was spent by the failed attempt: %v", err)
	}
}

// Intent (finding "account removal leaves mail searchable"): removing a mailbox removes its mail from
// search at once, and a sync still running for it cannot put mail back.
func TestRemovedAccountsMailLeavesSearchAndCannotComeBack(t *testing.T) {
	s := seeded(t)
	if hits, _ := s.Search("quokka", 10); len(hits) != 1 {
		t.Fatalf("setup: %d hits", len(hits))
	}
	if err := s.DeleteAccount("acct1"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search("quokka", 10); len(hits) != 0 || s.ftsRows(t) != 0 {
		t.Errorf("after removal: %d hits, %d fts rows", len(hits), s.ftsRows(t))
	}
	late := msg(9, "t9", "Late arrival", "quokka again", time.Now())
	if ok, err := s.AddMessage(late); ok || err != nil {
		t.Errorf("a removed account's late message: stored=%v err=%v", ok, err)
	}
	if hits, _ := s.Search("quokka", 10); len(hits) != 0 {
		t.Error("late message became searchable")
	}
}

// Intent (finding "multi-folder rebuild"): an unfinished rebuild leaves visible threads alone, and
// finishing one does not collide with a copy of the same message that another folder holds.
func TestRebuildLeavesLiveThreadsAndToleratesACopyInAnotherFolder(t *testing.T) {
	s := withAccounts(t, "acct1")
	d := time.Now()
	live := msg(1, "T", "Plan", "root", d)
	live.MessageID, live.Folder = "root@x", "Archive"
	s.AddMessage(live)

	if err := s.BeginRebuild("acct1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	staged := msg(2, "P", "Re: Plan", "reply", d)
	staged.MessageID, staged.Staged, staged.UIDValidity = "reply@x", true, 2
	s.AddMessage(staged)
	if err := s.JoinThread("acct1", "P", "T", true, "INBOX"); err != nil {
		t.Fatal(err)
	}
	cs, _ := s.Conversations("", 10, 0)
	if len(cs) != 1 || cs[0].Count != 1 {
		t.Fatalf("visible threads changed before the rebuild finished: %+v", cs)
	}
	dupe := live
	dupe.Folder, dupe.Staged, dupe.UID, dupe.UIDValidity = "INBOX", true, 1, 2
	s.AddMessage(dupe) // the rebuilt INBOX holds root@x, which Archive already holds live
	if err := s.CommitRebuild("acct1", "INBOX", 2, 2); err != nil {
		t.Fatalf("commit collided with another copy: %v", err)
	}
	if n, _ := s.MessageCount(); n != 2 {
		t.Errorf("count = %d after commit, want root and reply once each", n)
	}
}

// Intent (finding "uid-rebuild-isolation-and-dedup"): a message held in two folders is indexed once,
// and resetting the folder that happens to hold the indexed row keeps the message while the other holds it.
func TestSuccessiveFolderResetsKeepMailTheOtherFolderStillHolds(t *testing.T) {
	s := withAccounts(t, "acct1")
	inbox := msg(1, "T", "Plan", "unique pelican text", time.Now())
	inbox.MessageID = "m@x"
	archive := inbox
	archive.Folder, archive.UID = "Archive", 9
	s.AddMessage(inbox)
	if ok, _ := s.AddMessage(archive); ok {
		t.Fatal("the Archive copy was indexed a second time")
	}
	if n, _ := s.MessageCount(); n != 1 || s.ftsRows(t) != 1 {
		t.Fatalf("rows = %d, fts = %d, want one indexed message", n, s.ftsRows(t))
	}
	reset := func(folder string) {
		t.Helper()
		if err := s.BeginRebuild("acct1", folder); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitRebuild("acct1", folder, 2, 0); err != nil {
			t.Fatal(err)
		}
	}
	reset("INBOX") // the folder holding the indexed row loses its mail; Archive still has the message
	if hits, _ := s.Search("pelican", 10); len(hits) != 1 {
		t.Fatalf("after resetting INBOX the message left the index: %d hits", len(hits))
	}
	reset("Archive") // now nothing holds it
	if hits, _ := s.Search("pelican", 10); len(hits) != 0 || s.ftsRows(t) != 0 {
		t.Errorf("after resetting both folders: %d hits, %d fts rows", len(hits), s.ftsRows(t))
	}
}

// Intent (finding "account-removal-sync-race"): a late sync step cannot recreate a removed account's cursor.
func TestRemovedAccountCannotGainACursorBack(t *testing.T) {
	s := seeded(t)
	s.DeleteAccount("acct1")
	if err := s.SetSyncPosition("acct1", "INBOX", 1, 5); !errors.Is(err, ErrAccountGone) {
		t.Errorf("SetSyncPosition after removal = %v, want ErrAccountGone", err)
	}
	if err := s.CommitRebuild("acct1", "INBOX", 1, 5); !errors.Is(err, ErrAccountGone) {
		t.Errorf("CommitRebuild after removal = %v, want ErrAccountGone", err)
	}
	if _, last, _ := s.SyncPosition("acct1", "INBOX"); last != 0 {
		t.Errorf("cursor came back: %d", last)
	}
}

// Intent (same finding): visible lookups never see unfinished rebuild rows.
func TestVisibleThreadLookupIgnoresStagedRows(t *testing.T) {
	s := withAccounts(t, "acct1")
	staged := msg(1, "STAGEDKEY", "Re: x", "b", time.Now())
	staged.MessageID, staged.Staged, staged.UIDValidity = "s@x", true, 2
	s.AddMessage(staged)
	if k, _ := s.ThreadKeyFor("acct1", "s@x", false, "INBOX"); k != "" {
		t.Errorf("a visible lookup found staged thread %q", k)
	}
	if k, _ := s.ThreadKeyFor("acct1", "s@x", true, "INBOX"); k != "STAGEDKEY" {
		t.Errorf("a rebuild lookup = %q, want its own staged thread", k)
	}
}

// Intent (finding "search-reads-one-snapshot"): while a folder is rebuilt over and over, a search for
// mail that is always present never errors and never loses its hit.
func TestSearchStaysWholeWhileAFolderIsRebuilt(t *testing.T) {
	s := withAccounts(t, "acct1")
	base := msg(1, "T", "Pelican plan", "pelican body", time.Now())
	if _, err := s.AddMessage(base); err != nil {
		t.Fatal(err)
	}
	var committed atomic.Int64
	writerErr := make(chan error, 1)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for v := uint32(2); v < 60; v++ {
			if err := s.BeginRebuild("acct1", "INBOX"); err != nil {
				writerErr <- err
				return
			}
			m := base
			m.UIDValidity, m.Staged = v, true
			if _, err := s.AddMessage(m); err != nil {
				writerErr <- err
				return
			}
			if err := s.CommitRebuild("acct1", "INBOX", v, 1); err != nil {
				writerErr <- err
				return
			}
			committed.Add(1)
		}
	}()
	// A search counts as interleaved when a rebuild finished between its start and its end, so the loop
	// proves the writes really landed in the gaps of the reads.
	interleaved := 0
	for running := true; running; {
		select {
		case <-writerDone:
			running = false
		default:
		}
		before := committed.Load()
		hits, err := s.Search("pelican", 10)
		if err != nil || len(hits) != 1 {
			t.Fatalf("search during rebuild: %d hits, err %v", len(hits), err)
		}
		if committed.Load() != before {
			interleaved++
		}
	}
	select {
	case err := <-writerErr:
		t.Fatalf("rebuild failed: %v", err)
	default:
	}
	if interleaved == 0 {
		t.Error("no rebuild finished during a search; the test did not exercise the gap")
	}
}

// Intent (finding "remaining-rejection-evidence"): a rebuild committed by another handle on the same file,
// exactly between a search's ranked read and its snippet read, neither fails the search nor hides its hit.
// The search reads from one snapshot; the hook runs the whole rebuild at that gap, so a search that read
// outside its transaction would find its hit gone.
func TestSearchSurvivesARebuildCommittedBetweenItsReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	if err := s.AddAccount(Account{ID: "acct1", Name: "acct1", Kind: "imap", Addr: "a:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:a"}); err != nil {
		t.Fatal(err)
	}
	base := msg(1, "T", "Pelican plan", "pelican body", time.Now())
	if _, err := s.AddMessage(base); err != nil {
		t.Fatal(err)
	}
	var rebuildErr error
	betweenSearchReads = func() {
		m := base
		m.UIDValidity, m.Staged = 2, true
		for _, step := range []func() error{
			func() error { return other.BeginRebuild("acct1", "INBOX") },
			func() error { _, err := other.AddMessage(m); return err },
			func() error { return other.CommitRebuild("acct1", "INBOX", 2, 1) },
		} {
			if rebuildErr = step(); rebuildErr != nil {
				return
			}
		}
	}
	t.Cleanup(func() { betweenSearchReads = func() {} })
	hits, err := s.Search("pelican", 10)
	if rebuildErr != nil {
		t.Fatalf("rebuild: %v", rebuildErr)
	}
	if err != nil || len(hits) != 1 {
		t.Fatalf("%d hits, err %v", len(hits), err)
	}
}

// Intent (finding "scenario-adverse-assertions"): a rebuild that merges a provisional thread moves only
// its own staged mail; a visible thread filed under the same key stays where it is.
func TestStagedThreadMergeLeavesALiveThreadUnderTheSameKey(t *testing.T) {
	s := withAccounts(t, "acct1")
	live := msg(1, "SHARED", "Re: Plan", "live reply", time.Now())
	s.AddMessage(live)
	staged := msg(2, "SHARED", "Re: Plan", "staged reply", time.Now())
	staged.UIDValidity, staged.Staged, staged.MessageID = 2, true, "staged@x"
	s.AddMessage(staged)
	if err := s.JoinThread("acct1", "SHARED", "ROOT", true, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if k, _ := s.ThreadKeyFor("acct1", live.MessageID, false, "INBOX"); k != "SHARED" {
		t.Errorf("the visible thread moved to %q during a staged merge", k)
	}
	if k, _ := s.ThreadKeyFor("acct1", "staged@x", true, "INBOX"); k != "ROOT" {
		t.Errorf("the staged thread = %q, want ROOT", k)
	}
}

// Intent (finding "uid-rebuild-isolation-and-dedup"): a rebuild of one folder never reads or rewrites the
// abandoned staged rows of another folder, and staged mail does not touch live search ranking before commit.
func TestRebuildStaysInsideItsFolderAndOutOfLiveSearch(t *testing.T) {
	s := withAccounts(t, "acct1")
	live := msg(1, "LIVE", "Pelican plan", "pelican pelican", time.Now())
	s.AddMessage(live)
	// Folder Archive left staged mail behind from an abandoned rebuild.
	left := msg(5, "LEFT", "Re: other", "pelican", time.Now())
	left.Folder, left.UIDValidity, left.Staged, left.MessageID = "Archive", 7, true, "left@x"
	s.AddMessage(left)

	if k, _ := s.ThreadKeyFor("acct1", "left@x", true, "INBOX"); k != "" {
		t.Errorf("an INBOX rebuild read Archive's staged thread %q", k)
	}
	if k, _ := s.ThreadKeyFor("acct1", "left@x", true, "Archive"); k != "LEFT" {
		t.Errorf("Archive's own rebuild = %q, want LEFT", k)
	}
	if err := s.JoinThread("acct1", "LEFT", "ELSEWHERE", true, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if k, _ := s.ThreadKeyFor("acct1", "left@x", true, "Archive"); k != "LEFT" {
		t.Errorf("an INBOX rebuild rewrote Archive's staged thread to %q", k)
	}

	before, _ := s.Search("pelican", 10)
	extra := msg(9, "X", "Pelican again", "pelican pelican pelican pelican", time.Now())
	extra.UIDValidity, extra.Staged, extra.MessageID = 3, true, "x@x"
	s.AddMessage(extra)
	after, _ := s.Search("pelican", 10)
	if len(before) != 1 || !reflect.DeepEqual(before, after) {
		t.Errorf("staged mail changed live search before commit:\nbefore %+v\n after %+v", before, after)
	}
	if err := s.CommitRebuild("acct1", "INBOX", 3, 9); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search("pelican", 10); len(hits) != 1 || hits[0].Conversation.Subject != "Pelican again" {
		t.Errorf("committed rebuild is not searchable: %+v", hits)
	}
}

// Intent (review finding "uid-rebuild-isolation-and-dedup"): two folders that each left the same
// Message-ID staged by an abandoned rebuild do not block each other; each folder can stage it again and
// publish it, and the message is indexed once.
func TestTwoFoldersCanStageTheSameMessageID(t *testing.T) {
	s := withAccounts(t, "acct1")
	stage := func(folder string, uid uint32) {
		m := msg(uid, "T", "Shared", "pelican", time.Now())
		m.Folder, m.UIDValidity, m.Staged = folder, 9, true
		if err := s.BeginRebuild("acct1", folder); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.AddMessage(m); err != nil || !ok {
			t.Fatalf("%s staged the shared message: added=%v err=%v", folder, ok, err)
		}
	}
	stage("Archive", 1) // abandoned: never committed
	stage("INBOX", 1)
	if err := s.CommitRebuild("acct1", "INBOX", 9, 1); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search("pelican", 10); len(hits) != 1 {
		t.Fatalf("after INBOX committed: %d hits, want the one message", len(hits))
	}
	if n, _ := s.MessageCount(); n != 1 {
		t.Errorf("stored %d rows, want 1", n)
	}
}

// Intent (review finding "fts-schema-open-race"): opening an up-to-date database changes nothing in its
// schema, so the insert trigger is never dropped under another process's feet.
func TestOpeningAnUpToDateDatabaseLeavesItsSchemaUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	version := func() int {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var v int
		if err := s.db.QueryRow("PRAGMA schema_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := version()
	if second := version(); second != first {
		t.Errorf("reopening changed the schema (version %d to %d)", first, second)
	}
}

// Intent (review finding "fts-migration-test-claim"): a database written before schema version 2 is brought
// forward on open: its mail stays searchable, mail stored afterwards is indexed, and the old identity index
// is gone.
func TestOldDatabaseIsMigratedAndItsMailStaysSearchable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddAccount(Account{ID: "acct1", Name: "acct1", Kind: "imap", Addr: "a:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMessage(msg(1, "T", "Pelican plan", "pelican body", time.Now())); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"DROP TRIGGER messages_ai",
		"DROP INDEX messages_identity_v2",
		"CREATE UNIQUE INDEX messages_identity ON messages(account, message_id, live) WHERE message_id != ''",
		"PRAGMA user_version=0",
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if hits, _ := s.Search("pelican", 10); len(hits) != 1 {
		t.Errorf("existing mail: %d hits after migration, want 1", len(hits))
	}
	if _, err := s.AddMessage(msg(2, "U", "Heron plan", "heron body", time.Now())); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search("heron", 10); len(hits) != 1 {
		t.Errorf("new mail: %d hits after migration, want 1 (the insert trigger was not restored)", len(hits))
	}
	var old int
	s.db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='messages_identity'").Scan(&old)
	if old != 0 {
		t.Error("the old identity index survived the migration")
	}
}
