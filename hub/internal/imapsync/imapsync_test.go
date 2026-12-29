package imapsync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intent: "a mail account lists conversations" (SCR-34 piece 1) through a read-only IMAP
// connector, plus the review findings on rebuilds, identity, threading and storage failures.

const acctID = "acct1"

func setup(t *testing.T) (*testmail.Server, *store.Store, Account, string) {
	t.Helper()
	srv := testmail.Start(t)
	path := filepath.Join(t.TempDir(), "hub.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.AddAccount(store.Account{ID: acctID, Name: "personal", Kind: "imap", Addr: srv.Addr, Security: "none", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:x"})
	return srv, st, Account{ID: acctID, Name: "personal", Addr: srv.Addr, Security: "none", User: testmail.User, Password: testmail.Password}, path
}

func sync(t *testing.T, a Account, st *store.Store) int {
	t.Helper()
	n, err := Sync(context.Background(), a, st)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSyncGroupsMailIntoConversations(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.AppendFixtures()
	if n := sync(t, acct, st); n != 6 {
		t.Fatalf("added %d messages, want 6", n)
	}
	convs, _ := st.Conversations("", 50, 0)
	// Three lease messages form one thread; the other three mails are alone: 4 conversations.
	if len(convs) != 4 {
		t.Fatalf("got %d conversations, want 4: %+v", len(convs), convs)
	}
	if got := convs[0]; got.Subject != "Lease renewal for Maple Street" || got.Count != 3 || got.LastFrom != "Priya Raman" || got.Account != "personal" {
		t.Errorf("newest conversation = %+v", got)
	}
	var cafe, bank, noID bool
	for _, c := range convs {
		switch c.Subject {
		case "Café meetup on Saturday":
			cafe = c.LastFrom == "Renée Dubois"
		case "Your December statement is ready":
			bank = c.Count == 1
		case "Hello without an id":
			noID = c.Count == 1
		}
	}
	if !cafe || !bank || !noID {
		t.Errorf("decoded subject/sender, html mail or id-less mail missing: cafe=%v bank=%v noID=%v", cafe, bank, noID)
	}
}

func TestConnectorIsReadOnlyAndReportsIt(t *testing.T) {
	c := Connector{}
	if !c.Capabilities().ReadOnly || c.Capabilities().Send || c.Kind() != "imap" {
		t.Errorf("capabilities = %+v kind %q", c.Capabilities(), c.Kind())
	}
}

func TestSyncNeverChangesTheMailbox(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.AppendFixtures()
	if len(srv.Flags()) != 6 {
		t.Fatal("fixture count")
	}
	sync(t, acct, st)
	after := srv.Flags()
	if len(after) != 6 {
		t.Fatalf("message count changed to %d", len(after))
	}
	for uid, f := range after {
		if len(f) != 0 {
			t.Errorf("uid %d gained flags %v; a read-only sync must not mark mail seen", uid, f)
		}
	}
}

func TestResyncAddsOnlyNewMail(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.AppendFixtures()
	sync(t, acct, st)
	if n := sync(t, acct, st); n != 0 {
		t.Fatalf("second sync added %d, want 0", n)
	}
	srv.Append([]byte("From: Priya Raman <priya@example.net>\r\nSubject: Re: Lease renewal for Maple Street\r\nMessage-ID: <lease-4@example.net>\r\nIn-Reply-To: <lease-3@example.net>\r\nDate: Wed, 16 Dec 2026 10:00:00 -0500\r\n\r\nGarage fee is waived.\r\n"))
	if n := sync(t, acct, st); n != 1 {
		t.Fatalf("third sync added %d, want 1", n)
	}
	convs, _ := st.Conversations("", 50, 0)
	if len(convs) != 4 || convs[0].Count != 4 {
		t.Errorf("new reply should join the lease thread: %+v", convs)
	}
}

func TestReverseOrderReplyChainJoinsOneThread(t *testing.T) {
	srv, st, acct, _ := setup(t)
	// Delivered newest first; the grandchild names only its direct parent.
	srv.Append([]byte("From: c@example.net\r\nSubject: Re: Re: Plan\r\nMessage-ID: <c@x>\r\nIn-Reply-To: <b@x>\r\nDate: Wed, 02 Dec 2026 10:00:00 +0000\r\n\r\ngrandchild\r\n"))
	srv.Append([]byte("From: b@example.net\r\nSubject: Re: Plan\r\nMessage-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nReferences: <a@x>\r\nDate: Tue, 01 Dec 2026 10:00:00 +0000\r\n\r\nreply\r\n"))
	srv.Append([]byte("From: a@example.net\r\nSubject: Plan\r\nMessage-ID: <a@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\noriginal\r\n"))
	sync(t, acct, st)
	convs, _ := st.Conversations("", 10, 0)
	if len(convs) != 1 || convs[0].Count != 3 || convs[0].Subject != "Plan" {
		t.Errorf("want one 3-message thread titled Plan, got %+v", convs)
	}
}

func TestSameMessageInTwoFoldersIsCountedOnce(t *testing.T) {
	srv, st, acct, _ := setup(t)
	raw := []byte("From: a@example.net\r\nSubject: Receipt\r\nMessage-ID: <r@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\nreceipt text\r\n")
	srv.Append(raw)
	srv.AppendTo("Archive", raw)
	acct.Folders = []string{"INBOX", "Archive"}
	if n := sync(t, acct, st); n != 1 {
		t.Errorf("added %d, want 1 for one message in two folders", n)
	}
	if h, _ := st.Search("receipt", 10); len(h) != 1 || h[0].Conversation.Count != 1 {
		t.Errorf("search = %+v", h)
	}
}

func TestMalformedMailIsSkippedAndLaterMailStillSyncs(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.Append([]byte("\x00\x01 this is not a mail message at all"))
	srv.Append([]byte("From: a@example.net\r\nSubject: After the bad one\r\nMessage-ID: <ok@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\nfine\r\n"))
	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatalf("malformed mail failed the sync: %v", err)
	}
	if h, _ := st.Search("fine", 10); len(h) != 1 {
		t.Errorf("good mail after a malformed one is missing: %+v", h)
	}
	if n := sync(t, acct, st); n != 0 {
		t.Errorf("malformed mail is retried forever: second sync added %d", n)
	}
}

func TestUIDValidityChangeReplacesFolderOnlyAfterFetchSucceeds(t *testing.T) {
	srv, st, acct, path := setup(t)
	srv.AppendFixtures()
	sync(t, acct, st)
	// Pretend the folder was synced under another validity: the server's number now differs.
	st.SetSyncPosition(acctID, "INBOX", 99, 6)
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE messages SET uidvalidity=99`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Sync(ctx, acct, st); err == nil {
		t.Fatal("cancelled rebuild should fail")
	}
	if h, _ := st.Search("quokka", 10); len(h) != 1 {
		t.Error("a failed rebuild removed mail that was readable before")
	}
	if n, _ := st.MessageCount(); n != 6 {
		t.Errorf("count = %d after failed rebuild, want 6", n)
	}

	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.MessageCount(); n != 6 {
		t.Errorf("count = %d after successful rebuild, want 6 (replaced, not doubled)", n)
	}
	if v, last, _ := st.SyncPosition(acctID, "INBOX"); v != 1 || last != 6 {
		t.Errorf("position = %d/%d, want 1/6", v, last)
	}
}

func TestStorageFailureStopsTheSyncAndKeepsTheCursorBehind(t *testing.T) {
	srv, st, acct, path := setup(t)
	srv.Append([]byte("From: a@example.net\r\nSubject: First\r\nMessage-ID: <1@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\none\r\n"))
	sync(t, acct, st)
	srv.Append([]byte("From: a@example.net\r\nSubject: Second\r\nMessage-ID: <2@x>\r\nIn-Reply-To: <1@x>\r\nDate: Tue, 01 Dec 2026 10:00:00 +0000\r\n\r\ntwo\r\n"))
	// A transient storage fault: the lookup table disappears under the sync.
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`ALTER TABLE messages RENAME TO messages_away`); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(context.Background(), acct, st); err == nil {
		t.Fatal("a failed storage lookup must fail the sync, not drop the message")
	}
	raw.Exec(`ALTER TABLE messages_away RENAME TO messages`)
	if n := sync(t, acct, st); n != 1 {
		t.Errorf("after the fault cleared, sync added %d, want the 1 message that was not stored", n)
	}
	if h, _ := st.Search("two", 10); len(h) != 1 || h[0].Conversation.Count != 2 {
		t.Errorf("message lost or misfiled: %+v", h)
	}
}

func TestWrongPasswordIsAuthErrorAndStoresNothing(t *testing.T) {
	_, st, acct, _ := setup(t)
	acct.Password = "wrong"
	_, err := Sync(context.Background(), acct, st)
	var ae *AuthError
	if !errors.As(err, &ae) || !strings.Contains(err.Error(), "login rejected") {
		t.Fatalf("err = %v, want AuthError", err)
	}
	if convs, _ := st.Conversations("", 10, 0); len(convs) != 0 {
		t.Errorf("stored %d conversations after failed login", len(convs))
	}
}

// Intent (finding "imap-batch-memory"): a message larger than the raw limit is still indexed, from its first 256 KiB
// only, and does not stop the batch around it.
func TestOversizedMessageIsIndexedFromItsHead(t *testing.T) {
	srv, st, acct, _ := setup(t)
	filler := strings.Repeat("filler words go here. ", 20000) // about 440 KB, past the stored-body limit
	body := "pelican " + filler + " lighthouse " + filler + filler + filler
	raw := "From: Big <big@example.net>\r\nTo: u@example.org\r\nSubject: Large attachment text\r\nMessage-ID: <big@example.net>\r\nDate: Mon, 14 Dec 2026 09:00:00 +0000\r\n\r\n" + body + "\r\n"
	if len(raw) <= maxRaw {
		t.Fatalf("test message is %d bytes, not above the %d limit", len(raw), maxRaw)
	}
	srv.Append([]byte(raw))
	srv.AppendFixtures()
	if n := sync(t, acct, st); n != 7 {
		t.Fatalf("added %d messages, want 7", n)
	}
	hits, err := st.Search("pelican", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search for a word in the head: %d hits, err %v", len(hits), err)
	}
	if hits, _ := st.Search("lighthouse", 10); len(hits) != 0 {
		t.Errorf("a word past the stored head was found; the body was not bounded")
	}
}
