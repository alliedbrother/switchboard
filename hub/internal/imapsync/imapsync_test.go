package imapsync

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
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

// Intent (finding "uid-rebuild-isolation-and-dedup"): a rebuild interrupted after it has staged part of
// the folder leaves every conversation people could see unchanged, and the next sync finishes it without
// duplicating anything.
func TestRebuildInterruptedAfterStagingPartOfTheFolderKeepsTheOldMail(t *testing.T) {
	srv, st, acct, path := setup(t)
	srv.AppendFixtures()
	sync(t, acct, st)
	before, _ := st.Conversations("", 50, 0)
	flagsBefore := srv.Flags()
	st.SetSyncPosition(acctID, "INBOX", 99, 6)
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE messages SET uidvalidity=99`); err != nil {
		t.Fatal(err)
	}

	oldBatch, oldHook := batchSize, afterBatch
	defer func() { batchSize, afterBatch = oldBatch, oldHook }()
	batchSize = 2
	ctx, cancel := context.WithCancel(context.Background())
	batches := 0
	afterBatch = func() {
		if batches++; batches == 2 {
			cancel()
		}
	}
	if _, err := Sync(ctx, acct, st); err == nil {
		t.Fatal("interrupted rebuild reported success")
	}
	var staged int
	raw.QueryRow(`SELECT COUNT(*) FROM messages WHERE live=0`).Scan(&staged)
	if staged != 4 {
		t.Fatalf("%d messages staged, want the first two batches (4): the interruption happened outside the folder", staged)
	}
	if got, _ := st.Conversations("", 50, 0); !reflect.DeepEqual(before, got) {
		t.Errorf("visible conversations changed by a half-staged rebuild:\nwant %+v\n got %+v", before, got)
	}
	if n, _ := st.MessageCount(); n != 6 {
		t.Errorf("visible messages = %d, want 6", n)
	}

	batchSize, afterBatch = oldBatch, oldHook
	sync(t, acct, st)
	if n, _ := st.MessageCount(); n != 6 {
		t.Errorf("messages after the finished rebuild = %d, want 6", n)
	}
	if got, _ := st.Conversations("", 50, 0); len(got) != len(before) {
		t.Errorf("conversations after rebuild = %d, want %d", len(got), len(before))
	}
	if !reflect.DeepEqual(flagsBefore, srv.Flags()) {
		t.Error("the mailbox changed")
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

// countingProxy forwards to target and counts the bytes the server sends back, so a test can see what a
// sync actually transfers.
func countingProxy(t *testing.T, target string) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var n atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, c)
				io.Copy(countWriter{c, &n}, up)
			}()
		}
	}()
	return ln.Addr().String(), &n
}

type countWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countWriter) Write(p []byte) (int, error) { c.n.Add(int64(len(p))); return c.w.Write(p) }

func bigMail(subject, id string, body string) []byte {
	return []byte("From: Big <big@example.net>\r\nTo: u@example.org\r\nSubject: " + subject + "\r\nMessage-ID: <" + id + ">\r\nDate: Mon, 14 Dec 2026 09:00:00 +0000\r\n" + body)
}

// Intent (finding "imap-large-mail-compatibility"): a mail with a multi-megabyte attachment is indexed from
// its text part, its attachment is never transferred, and the mail after it still syncs.
func TestLargeMailIsReadFromItsTextPartWithoutItsAttachment(t *testing.T) {
	srv, st, acct, _ := setup(t)
	attachment := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("ATTACHMENTBYTES"), 250000)) // ~5 MB encoded
	body := "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n--XX\r\nContent-Type: text/plain; charset=utf-8\r\n\r\npelican in the text part\r\n" +
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\n" + attachment + "\r\n--XX--\r\n"
	srv.Append(bigMail("Large attachment", "big1@example.net", body))
	srv.Append(bigMail("After the big one", "small@example.net", "\r\nlater body\r\n"))
	proxy, sent := countingProxy(t, acct.Addr)
	acct.Addr = proxy
	if n := sync(t, acct, st); n != 2 {
		t.Fatalf("added %d messages, want both", n)
	}
	if hits, _ := st.Search("pelican", 10); len(hits) != 1 {
		t.Errorf("text part not indexed: %d hits", len(hits))
	}
	if hits, _ := st.Search("later", 10); len(hits) != 1 {
		t.Errorf("the mail after the large one was not synced")
	}
	if got := sent.Load(); got > maxRaw {
		t.Errorf("server sent %d bytes for a sync whose text is tiny; the attachment was transferred", got)
	}
}

// A large single-part text has no part small enough to read without a partial fetch, so it is kept by its
// headers alone, stays findable by subject, and the next mail still syncs.
func TestLargeSinglePartMailIsKeptByItsHeaders(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.Append(bigMail("Findable large subject", "big2@example.net", "\r\n"+strings.Repeat("filler words go here. ", 80000)+"\r\n"))
	srv.Append(bigMail("Next", "next@example.net", "\r\nnext body\r\n"))
	proxy, sent := countingProxy(t, acct.Addr)
	acct.Addr = proxy
	if n := sync(t, acct, st); n != 2 {
		t.Fatalf("added %d, want 2", n)
	}
	if hits, _ := st.Search("findable", 10); len(hits) != 1 {
		t.Errorf("large mail is not findable by subject")
	}
	if got := sent.Load(); got > maxRaw {
		t.Errorf("server sent %d bytes; the large body was transferred", got)
	}
}

// The stored text of an ordinary message is capped at maxBody.
func TestStoredTextIsCapped(t *testing.T) {
	srv, st, acct, _ := setup(t)
	filler := strings.Repeat("filler words go here. ", 20000) // about 440 KB, under maxRaw and over maxBody
	srv.Append(bigMail("Cap", "cap@example.net", "\r\npelican "+filler+" lighthouse\r\n"))
	sync(t, acct, st)
	if hits, _ := st.Search("pelican", 10); len(hits) != 1 {
		t.Error("head of the text not stored")
	}
	if hits, _ := st.Search("lighthouse", 10); len(hits) != 0 {
		t.Error("text past the stored cap was indexed")
	}
}

// Intent (finding "imap-large-mail-compatibility"): a large mail whose first text part is an attached file
// is indexed like the normal parser would, by its inline text; the attached text is not the body.
func TestLargeMailDoesNotTakeAnAttachedTextFileAsItsBody(t *testing.T) {
	srv, st, acct, _ := setup(t)
	pad := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("PADDING"), 200000))
	body := "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n" +
		"--XX\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=notes.txt\r\n\r\nflamingo only in the attached file\r\n" +
		"--XX\r\nContent-Type: text/plain\r\n\r\nheron in the inline text\r\n" +
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\n" + pad + "\r\n--XX--\r\n"
	srv.Append(bigMail("Attached notes", "att@example.net", body))
	if n := sync(t, acct, st); n != 1 {
		t.Fatalf("added %d, want 1", n)
	}
	if hits, _ := st.Search("heron", 10); len(hits) != 1 {
		t.Errorf("inline text not indexed")
	}
	if hits, _ := st.Search("flamingo", 10); len(hits) != 0 {
		t.Errorf("attached file text was indexed as the body")
	}
}

// Intent (finding "imap-large-mail-compatibility"): a large mail's headers are fetched by a fixed list of
// fields, so a mail carrying a very large header block transfers only what the parser reads.
func TestLargeMailHeaderTransferIsBounded(t *testing.T) {
	srv, st, acct, _ := setup(t)
	var junk strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&junk, "X-Filler-%d: %s\r\n", i, strings.Repeat("h", 100))
	}
	pad := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("PADDING"), 200000))
	body := junk.String() + "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n--XX\r\nContent-Type: text/plain\r\n\r\ncormorant text\r\n" +
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\n" + pad + "\r\n--XX--\r\n"
	srv.Append(bigMail("Heavy headers", "hdr@example.net", body))
	proxy, sent := countingProxy(t, acct.Addr)
	acct.Addr = proxy
	if n := sync(t, acct, st); n != 1 {
		t.Fatalf("added %d, want 1", n)
	}
	if hits, _ := st.Search("cormorant", 10); len(hits) != 1 {
		t.Errorf("text part not indexed")
	}
	if got := sent.Load(); got > 100_000 {
		t.Errorf("server sent %d bytes; the 600 KB header block was transferred", got)
	}
}

// plainCtx hides both the standard library's AfterFunc fast path and its parent lookup (Value), so
// context.AfterFunc must park a goroutine per registration: a watcher left behind is then visible as one.
type plainCtx struct{ parent context.Context }

func (p plainCtx) Deadline() (time.Time, bool) { return p.parent.Deadline() }
func (p plainCtx) Done() <-chan struct{}       { return p.parent.Done() }
func (p plainCtx) Err() error                  { return p.parent.Err() }
func (plainCtx) Value(any) any                 { return nil }

func goroutinesSettle(t *testing.T, limit int) int {
	t.Helper()
	n := 0
	for i := 0; i < 50; i++ {
		if n = runtime.NumGoroutine(); n <= limit {
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
	return n
}

// Intent (finding "imap-sync-cancel-cleanup"): a sync on a context that lives on does not leave a watcher
// behind when it returns, whether it completes normally or fails.
func TestSyncLeavesNoWatcherOnALongLivedContext(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.AppendFixtures()
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := context.Context(plainCtx{parent})
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		if _, err := Sync(ctx, acct, st); err != nil {
			t.Fatal(err)
		}
	}
	bad := acct
	bad.Password = "wrong"
	for i := 0; i < 5; i++ {
		Sync(ctx, bad, st)
	}
	if after := goroutinesSettle(t, before+3); after > before+3 {
		t.Errorf("goroutines grew from %d to %d across 25 syncs", before, after)
	}
}

// Intent (finding "imap-sync-cancel-cleanup"): cancelling still closes the socket of a sync stuck on a
// server that never answers.
func TestCancellationStillClosesAStuckConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			io.Copy(io.Discard, c)
		}
	}()
	_, st, acct, _ := setup(t)
	acct.Addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(plainCtx{context.Background()})
	done := make(chan error, 1)
	go func() { _, err := Sync(ctx, acct, st); done <- err }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("sync of a silent server succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled sync did not return: the socket was not closed")
	}
}

// Intent (review finding "imap-large-mail-compatibility"): when a server cannot honour a header-field list,
// the envelope stands in for it and the stored message keeps its subject, sender, date and identity; and only a
// refusal the server expects to clear is retried rather than skipped.
func TestEnvelopeStandsInForAHeaderFieldList(t *testing.T) {
	env := &imap.Envelope{
		Date:      time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		Subject:   "Café photos, harbour",
		From:      []imap.Address{{Name: "Renée Dubois, Jr", Mailbox: "renee", Host: "example.net"}},
		MessageID: "<harbour@example.net>",
		InReplyTo: []string{"<first@example.net>"},
	}
	raw := append(envelopeHeader(env), []byte("\r\nbody text\r\n")...)
	m, refs, err := parse("a1", "INBOX", 1, 7, raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.Subject != "Café photos, harbour" || m.FromName != "Renée Dubois, Jr" || m.FromAddr != "renee@example.net" ||
		m.MessageID != "harbour@example.net" || !m.SentAt.Equal(env.Date) || !reflect.DeepEqual(refs, []string{"first@example.net"}) {
		t.Errorf("envelope header parsed as %+v refs %v", m, refs)
	}
}

// refusingProxy answers every client command that contains marker with a plain NO while refuse is set, and
// forwards everything else, so a test can make a server refuse one kind of fetch and later stop refusing.
func refusingProxy(t *testing.T, target, marker string, refuse *atomic.Bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(c, up)
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if refuse.Load() && strings.Contains(line, marker) {
						tag, _, _ := strings.Cut(line, " ")
						fmt.Fprintf(c, "%s NO the server could not do that\r\n", tag)
						continue
					}
					io.WriteString(up, line)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func largeAttachmentMail(subject, id, word string) []byte {
	pad := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("PADDING"), 200000))
	return bigMail(subject, id, "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n--XX\r\nContent-Type: text/plain\r\n\r\n"+word+" text\r\n"+
		"--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\n"+pad+"\r\n--XX--\r\n")
}

// Intent (review finding "imap-large-mail-compatibility", and the flaky-test follow-up SWIT-26): an armed budget
// stops reading once the limit is passed, so a server streaming an oversized header costs at most the limit.
// The bound is on the bytes the client reads, counted here directly; socket buffers hold more and are not read.
func TestBudgetConnStopsReadingAtItsLimit(t *testing.T) {
	client, server := net.Pipe()
	go func() {
		server.Write(bytes.Repeat([]byte("S"), 4<<20))
		server.Close()
	}()
	bc := &budgetConn{Conn: client}
	bc.arm(maxMeta)
	var total int
	var err error
	for buf := make([]byte, 32<<10); err == nil; {
		var n int
		n, err = bc.Read(buf)
		total += n
	}
	if !errors.Is(err, errMetaTooLarge) {
		t.Fatalf("read ended with %v, want the metadata limit", err)
	}
	if total > maxMeta {
		t.Errorf("read %d bytes past the %d-byte limit", total, maxMeta)
	}
	if !bc.tripped.Load() {
		t.Error("the budget did not record that it tripped")
	}
}

// Intent (review finding "imap-large-mail-compatibility"): an unclassified refusal of a large message is not
// treated as the message being gone: the cursor stays behind it, and when the refusal clears the message and
// the mail after it are stored.
func TestARefusalThatLaterClearsLosesNoMail(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.Append(largeAttachmentMail("Heron photos", "heron@example.net", "heron"))
	srv.Append(bigMail("After the photos", "after@example.net", "\r\nplain words about a kestrel\r\n"))
	var refuse atomic.Bool
	refuse.Store(true)
	acct.Addr = refusingProxy(t, acct.Addr, "BODYSTRUCTURE", &refuse)
	if _, err := Sync(context.Background(), acct, st); err == nil {
		t.Fatal("a refused message was passed over without an error")
	}
	if hits, _ := st.Search("heron", 10); len(hits) != 0 {
		t.Fatal("heron stored while its fetch was refused")
	}
	refuse.Store(false)
	sync(t, acct, st)
	for _, w := range []string{"heron", "kestrel"} {
		if hits, _ := st.Search(w, 10); len(hits) != 1 {
			t.Errorf("%q: %d hits after the refusal cleared, want 1", w, len(hits))
		}
	}
}

// Intent (review finding "imap-large-mail-compatibility", and the captain's scope choice: an oversized
// message stays visible with an error): a large mail whose own header field is bigger than the metadata limit
// is read no further, appears in the inbox as a placeholder, is reported on the sync, and the mail after it
// still syncs.
func TestOversizedMetadataIsBoundedAndStaysVisible(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.Append(largeAttachmentMail(strings.Repeat("S", 2<<20), "huge@example.net", "ibis"))
	srv.Append(bigMail("After the huge one", "after2@example.net", "\r\nplain words about a plover\r\n"))
	n, err := Sync(context.Background(), acct, st)
	var skipped *SkippedError
	if !errors.As(err, &skipped) || skipped.Count != 1 {
		t.Fatalf("sync error = %v, want one skipped message", err)
	}
	if n != 2 {
		t.Errorf("added %d, want the placeholder and the later mail", n)
	}
	if hits, _ := st.Search("plover", 10); len(hits) != 1 {
		t.Error("the mail after the oversized one was not stored")
	}
	if hits, _ := st.Search("ibis", 10); len(hits) != 0 {
		t.Error("the oversized message's text was stored")
	}
	convs, _ := st.Conversations("", 10, 0)
	var shown bool
	for _, c := range convs {
		shown = shown || c.Subject == "Message too large to read"
	}
	if !shown {
		t.Errorf("the oversized message is not visible in the inbox: %+v", convs)
	}
	if _, last, _ := st.SyncPosition(acctID, "INBOX"); last != 2 {
		t.Errorf("cursor at %d, want 2 (past the skipped message)", last)
	}
	if again, err := Sync(context.Background(), acct, st); err != nil || again != 0 {
		t.Errorf("second sync added %d err %v, want nothing", again, err)
	}
}

// Intent (review finding "retry-skips-a-different-message"): a skip recorded under one UID validity never
// applies once the folder has another, because the same UID is then a different message.
func TestSkipDoesNotCarryOverAUIDValidityChange(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.AppendFixtures()
	if _, err := Sync(context.Background(), acct, st); err != nil {
		t.Fatal(err)
	}
	validity, _, _ := st.SyncPosition(acctID, "INBOX")
	if validity == 0 {
		t.Fatal("no validity recorded")
	}
	run := func(v uint32) []store.Conversation {
		_, st2, a2, _ := setup(t)
		_ = a2
		a := acct
		if _, err := pass(context.Background(), a, st2, map[skipKey]bool{{"INBOX", v, 1}: true}, map[skipKey]bool{}); err != nil {
			t.Fatal(err)
		}
		convs, _ := st2.Conversations("", 20, 0)
		return convs
	}
	hasPlaceholder := func(cs []store.Conversation) bool {
		for _, c := range cs {
			if c.Subject == "Message too large to read" {
				return true
			}
		}
		return false
	}
	if hasPlaceholder(run(validity + 7)) {
		t.Error("a skip from another UID validity replaced a message")
	}
	if !hasPlaceholder(run(validity)) {
		t.Error("a skip for the current UID validity was ignored")
	}
}

// Intent (review finding "imap-placeholder-cursor-order"): messages and placeholders are filed in UID order,
// so when the placeholder of a low UID cannot be written, a higher UID is not stored past it and the cursor
// stays behind; once the fault clears, both appear.
func TestFailedPlaceholderWriteLeavesTheCursorBehindIt(t *testing.T) {
	srv, st, acct, path := setup(t)
	srv.Append(largeAttachmentMail(strings.Repeat("S", 2<<20), "huge@example.net", "ibis"))
	srv.Append(bigMail("After the huge one", "after3@example.net", "\r\nplain words about a plover\r\n"))
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER no_placeholder BEFORE INSERT ON messages WHEN NEW.subject='Message too large to read' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(context.Background(), acct, st); err == nil {
		t.Fatal("a placeholder that could not be written was reported as success")
	}
	if _, last, _ := st.SyncPosition(acctID, "INBOX"); last != 0 {
		t.Errorf("cursor at %d, want 0: a higher UID was stored past the failed placeholder", last)
	}
	raw.Exec(`DROP TRIGGER no_placeholder`)
	if _, err := Sync(context.Background(), acct, st); err == nil {
		t.Fatal("expected the skipped-message note")
	}
	if hits, _ := st.Search("plover", 10); len(hits) != 1 {
		t.Error("the later message is missing after the retry")
	}
	if convs, _ := st.Conversations("", 10, 0); len(convs) != 2 {
		t.Errorf("%d conversations after the retry, want the placeholder and the later mail", len(convs))
	}
}

// Intent (review finding "imap-placeholder-folder-identity"): oversized messages that share a UID and
// validity in two folders each keep their own placeholder.
func TestPlaceholdersInTwoFoldersDoNotCollapse(t *testing.T) {
	_, st, _, _ := setup(t)
	for _, folder := range []string{"INBOX", "Archive"} {
		if ok, err := file(st, placeholder(acctID, folder, 5, 1, false), nil); err != nil || !ok {
			t.Fatalf("%s: stored=%v err=%v", folder, ok, err)
		}
	}
	if convs, _ := st.Conversations("", 10, 0); len(convs) != 2 {
		t.Errorf("%d placeholders visible, want 2", len(convs))
	}
}

// Intent (review finding "imap-placeholder-status-and-add-test"): the sync reports the placeholders it holds,
// not every skip it attempted. Two oversized messages end two passes; the first is deleted from the server
// between them, so only the second ever gets a placeholder and the reported count is one.
func TestSyncCountsOnlyThePlaceholdersItHolds(t *testing.T) {
	srv, st, acct, _ := setup(t)
	srv.Append(largeAttachmentMail(strings.Repeat("S", 2<<20), "huge1@example.net", "ibis"))
	srv.Append(largeAttachmentMail(strings.Repeat("T", 2<<20), "huge2@example.net", "egret"))
	srv.Append(bigMail("After both", "after4@example.net", "\r\nplain words about a plover\r\n"))
	first := true
	betweenPasses = func() {
		if first {
			first = false
			srv.Expunge(1)
		}
	}
	t.Cleanup(func() { betweenPasses = func() {} })
	var skipped *SkippedError
	if _, err := Sync(context.Background(), acct, st); !errors.As(err, &skipped) {
		t.Fatalf("sync error = %v, want a skipped-message note", err)
	}
	if skipped.Count != 1 {
		t.Errorf("reported %d placeholders, want the 1 that exists", skipped.Count)
	}
	if convs, _ := st.Conversations("", 10, 0); len(convs) != 2 {
		t.Errorf("%d conversations, want one placeholder and the later mail", len(convs))
	}
}
