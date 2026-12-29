package imapsync

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intent: "a mail account lists conversations" (SCR-34 piece 1), read-only IMAP.

func setup(t *testing.T) (*testmail.Server, *store.Store, Account) {
	t.Helper()
	srv := testmail.Start(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return srv, st, Account{Name: "personal", Addr: srv.Addr, Security: "none", User: testmail.User, Password: testmail.Password}
}

func TestSyncGroupsMailIntoConversations(t *testing.T) {
	srv, st, acct := setup(t)
	srv.AppendFixtures()

	n, err := Sync(context.Background(), acct, st)
	if err != nil {
		t.Fatal(err)
	}
	if n != 6 {
		t.Fatalf("added %d messages, want 6", n)
	}
	convs, err := st.Conversations(50, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Three lease messages form one thread; the other three mails are alone: 4 conversations.
	if len(convs) != 4 {
		t.Fatalf("got %d conversations, want 4: %+v", len(convs), convs)
	}
	if got := convs[0]; got.Subject != "Lease renewal for Maple Street" || got.Count != 3 || got.LastFrom != "Priya Raman" {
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

func TestSyncNeverChangesTheMailbox(t *testing.T) {
	srv, st, acct := setup(t)
	srv.AppendFixtures()
	before := srv.Flags()
	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatal(err)
	}
	after := srv.Flags()
	if len(after) != 6 || len(before) != 6 {
		t.Fatalf("message count changed: before %d, after %d", len(before), len(after))
	}
	for uid, f := range after {
		if len(f) != 0 {
			t.Errorf("uid %d gained flags %v; a read-only sync must not mark mail seen", uid, f)
		}
	}
}

func TestResyncAddsOnlyNewMail(t *testing.T) {
	srv, st, acct := setup(t)
	srv.AppendFixtures()
	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatal(err)
	}
	if n, err := Sync(context.Background(), acct, st); err != nil || n != 0 {
		t.Fatalf("second sync added %d (err %v), want 0", n, err)
	}
	srv.Append([]byte("From: Priya Raman <priya@example.net>\r\nSubject: Re: Lease renewal for Maple Street\r\nMessage-ID: <lease-4@example.net>\r\nIn-Reply-To: <lease-3@example.net>\r\nDate: Wed, 16 Dec 2026 10:00:00 -0500\r\n\r\nGarage fee is waived.\r\n"))
	n, err := Sync(context.Background(), acct, st)
	if err != nil || n != 1 {
		t.Fatalf("third sync added %d (err %v), want 1", n, err)
	}
	convs, _ := st.Conversations(50, 0)
	if len(convs) != 4 || convs[0].Count != 4 {
		t.Errorf("new reply should join the lease thread: %+v", convs)
	}
}

func TestReplyArrivingBeforeItsParentJoinsTheThread(t *testing.T) {
	srv, st, acct := setup(t)
	srv.Append([]byte("From: b@example.net\r\nSubject: Re: Plan\r\nMessage-ID: <b@x>\r\nReferences: <a@x>\r\nDate: Tue, 01 Dec 2026 10:00:00 +0000\r\n\r\nreply\r\n"))
	srv.Append([]byte("From: a@example.net\r\nSubject: Plan\r\nMessage-ID: <a@x>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\noriginal\r\n"))
	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatal(err)
	}
	convs, _ := st.Conversations(10, 0)
	if len(convs) != 1 || convs[0].Count != 2 || convs[0].Subject != "Plan" {
		t.Errorf("want one 2-message thread titled Plan, got %+v", convs)
	}
}

func TestWrongPasswordFailsWithoutStoringAnything(t *testing.T) {
	_, st, acct := setup(t)
	acct.Password = "wrong"
	if _, err := Sync(context.Background(), acct, st); err == nil {
		t.Fatal("expected a login error")
	}
	if convs, _ := st.Conversations(10, 0); len(convs) != 0 {
		t.Errorf("stored %d conversations after failed login", len(convs))
	}
}
