package hub_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

func newHub(t *testing.T) *hub.Hub {
	t.Helper()
	return newHubIn(t, t.TempDir())
}

// newHubIn opens a hub handle on the data in dir; calling it twice with one dir gives two handles, as a
// running server and a command-line sync are.
func newHubIn(t *testing.T, dir string) *hub.Hub {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := filepath.Join(dir, "master.key")
	if _, err := os.Stat(key); err != nil {
		if err := secret.GenerateMasterKey(key); err != nil {
			t.Fatal(err)
		}
	}
	k, err := secret.LoadMasterKey(key)
	if err != nil {
		t.Fatal(err)
	}
	v, err := secret.OpenVault(filepath.Join(dir, "secrets.enc"), k)
	if err != nil {
		t.Fatal(err)
	}
	return &hub.Hub{Store: st, Vault: v, Resolver: secret.Resolver{Vault: v}, LockPath: filepath.Join(dir, "lifecycle.lock")}
}

// gate is a TCP front for the mail server that holds every new connection without answering while
// stalled is set, and forwards otherwise.
type gate struct {
	addr    string
	stalled atomic.Bool
}

func newGate(t *testing.T, target string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if g.stalled.Load() {
				t.Cleanup(func() { c.Close() })
				continue
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, c)
				io.Copy(c, up)
			}()
		}
	}()
	return g
}

// Intent (finding "account-removal-sync-race"): a sync that is still running when its account is removed
// and added again must not write into the replacement, and the removal must not delete the replacement's
// credential.
func TestStalledSyncAcrossRemoveAndReAddLeavesTheReplacementWhole(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	g := newGate(t, mail.Addr)
	req := hub.AddAccountRequest{Name: "mail", Addr: g.addr, Security: "none", User: testmail.User, Password: testmail.Password}
	first, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// From here a sync of the account hangs until its context ends.
	g.stalled.Store(true)
	stalled := first
	ctx, cancel := context.WithCancel(context.Background())
	syncDone := make(chan struct{})
	go func() { h.SyncAccount(ctx, stalled); close(syncDone) }()
	time.Sleep(200 * time.Millisecond)

	removed := make(chan error, 1)
	go func() { removed <- h.RemoveAccount(first.ID) }()
	select {
	case <-removed:
		t.Fatal("removal finished while a sync of the account was still running")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	<-syncDone
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("imap-" + first.ID); ok {
		t.Error("removed account's credential is still in the vault")
	}

	g.stalled.Store(false)
	again, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Work queued before the removal now arrives late, with the old account's address.
	if _, err := h.SyncAccount(context.Background(), stalled); err != nil {
		t.Fatalf("late sync of a replaced account: %v", err)
	}
	cur, ok, _ := h.Store.Account(again.ID)
	if !ok || cur.Addr != g.addr {
		t.Errorf("replacement was changed by the late sync: %+v", cur)
	}
	if pw, ok, _ := h.Vault.Get("imap-" + again.ID); !ok || pw != testmail.Password {
		t.Error("replacement lost its credential")
	}
	if convs, _ := h.Store.Conversations(again.ID, 50, 0); len(convs) == 0 {
		t.Error("replacement has no mail")
	}
}

// Intent (finding "account-removal-sync-race"): a late sync for an account that is gone does nothing.
func TestSyncOfARemovedAccountDoesNothing(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount(a.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := h.SyncAccount(context.Background(), a); n != 0 || err != nil {
		t.Fatalf("sync of removed account = %d, %v", n, err)
	}
	if accts, _ := h.Store.Accounts(); len(accts) != 0 {
		t.Errorf("accounts after late sync: %+v", accts)
	}
	if _, pos, _ := h.Store.SyncPosition(a.ID, "INBOX"); pos != 0 {
		t.Error("a cursor was recreated for a removed account")
	}
}

// Intent (finding "seeded-account-lifecycle"): removing a config-declared account keeps it removed when
// the hub restarts with the same config, and leaves the operator's credential alone.
func TestRemovedSeededAccountStaysRemovedAcrossRestart(t *testing.T) {
	h := newHub(t)
	seeded := store.Account{ID: store.AccountID("127.0.0.1:1", "u"), Name: "seeded", Kind: "imap", Addr: "127.0.0.1:1", Security: "none", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:ops-secret"}
	if err := h.Vault.Set("ops-secret", "pw"); err != nil {
		t.Fatal(err)
	}
	if err := h.Seed([]store.Account{seeded}); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount(seeded.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("ops-secret"); !ok {
		t.Error("removal deleted the operator's credential")
	}
	if err := h.Seed([]store.Account{seeded}); err != nil {
		t.Fatal(err)
	}
	if accts, _ := h.Store.Accounts(); len(accts) != 0 {
		t.Errorf("removed seeded account came back: %+v", accts)
	}
}

// Intent (finding "account-removal-sync-race", round four): a sync run by another process (the command-line
// sync) holds the same lifecycle boundary as the server, so a removal waits for it and the re-added account
// is never written by the old sync.
func TestSyncInAnotherHubHandleBlocksRemovalAndLeavesTheReplacement(t *testing.T) {
	dir := t.TempDir()
	server, cli := newHubIn(t, dir), newHubIn(t, dir)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	g := newGate(t, mail.Addr)
	req := hub.AddAccountRequest{Name: "mail", Addr: g.addr, Security: "none", User: testmail.User, Password: testmail.Password}
	first, err := server.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	g.stalled.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	syncDone := make(chan struct{})
	go func() { cli.SyncAccount(ctx, first); close(syncDone) }()
	time.Sleep(200 * time.Millisecond)
	removed := make(chan error, 1)
	go func() { removed <- server.RemoveAccount(first.ID) }()
	select {
	case <-removed:
		t.Fatal("the server removed the account while the command-line sync was still writing")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	<-syncDone
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	g.stalled.Store(false)
	req.Name = "replacement"
	again, err := server.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if cur, _, _ := server.Store.Account(again.ID); cur.Name != "replacement" {
		t.Errorf("replacement was overwritten: %+v", cur)
	}
}

// Intent (finding "seeded-account-lifecycle", round four): a rejected re-add of a removed config account
// leaves it removed after restart; a successful one brings it back; an operator's credential is never
// deleted because its name looks like a generated one.
func TestRejectedReAddKeepsASeededAccountRemoved(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	id := store.AccountID(mail.Addr, testmail.User)
	seeded := store.Account{ID: id, Name: "seeded", Kind: "imap", Addr: mail.Addr, Security: "none", User: testmail.User, Folders: []string{"INBOX"}, SecretName: "vault:imap-" + id}
	h.Vault.Set("imap-"+id, testmail.Password) // the operator made this entry; its name matches the generated pattern
	if err := h.Seed([]store.Account{seeded}); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount(id); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("imap-" + id); !ok {
		t.Fatal("removal deleted a credential the hub never created")
	}
	bad := hub.AddAccountRequest{Name: "again", Addr: mail.Addr, Security: "none", User: testmail.User, Password: "wrong"}
	if _, err := h.AddAccount(context.Background(), bad); err == nil {
		t.Fatal("wrong password accepted")
	}
	if v, ok, _ := h.Vault.Get("imap-" + id); !ok || v != testmail.Password {
		t.Errorf("a rejected re-add changed the operator's credential: present=%v value=%q", ok, v)
	}
	h.Seed([]store.Account{seeded}) // the next start
	if accts, _ := h.Store.Accounts(); len(accts) != 0 {
		t.Errorf("a rejected re-add let the removed account come back: %+v", accts)
	}
	bad.Password = testmail.Password
	if _, err := h.AddAccount(context.Background(), bad); err != nil {
		t.Fatal(err)
	}
	if gone, _ := h.Store.SeedRemoved(id); gone {
		t.Error("a successful re-add left the removal in force")
	}
	// The next start seeds the unchanged config again: the verified re-add keeps its name and settings.
	h.Seed([]store.Account{seeded})
	got, _, _ := h.Store.Account(id)
	if got.Name != "again" {
		t.Errorf("seeding replaced the verified re-add with the config's settings: name %q", got.Name)
	}
}

// Intent (review finding "account-removal-credential-cleanup"): removing one account never queues or deletes
// a credential another account still names.
func TestRemovingOneAccountKeepsACredentialAnotherStillUses(t *testing.T) {
	h := newHub(t)
	h.Vault.Set("shared", "pw")
	for _, id := range []string{"a1", "a2"} {
		if err := h.Store.AddAccount(store.Account{ID: id, Name: id, Kind: "imap", Addr: id + ":143", Security: "none", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:shared"}); err != nil {
			t.Fatal(err)
		}
	}
	h.Store.OwnSecret("shared")
	if err := h.RemoveAccount("a1"); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := h.Vault.Get("shared"); !ok || v != "pw" {
		t.Fatalf("the credential a2 still uses was deleted: present=%v", ok)
	}
	if err := h.RemoveAccount("a2"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("shared"); ok {
		t.Error("the credential was kept after its last account was removed")
	}
}

// failingVault fails deletions while fail is set.
type failingVault struct {
	secret.Store
	fail bool
}

func (f *failingVault) Delete(n string) error {
	if f.fail {
		return errors.New("keychain is locked")
	}
	return f.Store.Delete(n)
}

// Intent (finding "account-removal-credential-cleanup"): when deleting the credential of a removed account
// fails, the failure is reported, the cleanup stays pending, and the next removal finishes it without
// touching a replacement's credential.
func TestFailedCredentialDeletionIsRetried(t *testing.T) {
	h := newHub(t)
	fv := &failingVault{Store: h.Vault}
	h.Vault = fv
	mail := testmail.Start(t)
	mail.AppendFixtures()
	req := hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}
	a, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	fv.fail = true
	if err := h.RemoveAccount(a.ID); err == nil {
		t.Fatal("a failed credential deletion was reported as success")
	}
	if pend, _ := h.Store.PendingCleanups(); len(pend) != 1 {
		t.Fatalf("pending cleanups = %v", pend)
	}
	fv.fail = false
	if err := h.RemoveAccount(a.ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, ok, _ := h.Vault.Get("imap-" + a.ID); ok {
		t.Error("the orphaned credential survived the retry")
	}
	if pend, _ := h.Store.PendingCleanups(); len(pend) != 0 {
		t.Errorf("still pending: %v", pend)
	}

	// A replacement added while a cleanup is pending keeps its credential.
	fv.fail = true
	b, _ := h.AddAccount(context.Background(), req)
	h.RemoveAccount(b.ID)
	fv.fail = false
	c, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	h.RemoveAccount("no-such-account") // retries any pending cleanup
	if pw, ok, _ := h.Vault.Get("imap-" + c.ID); !ok || pw != testmail.Password {
		t.Error("a pending cleanup deleted the replacement's credential")
	}
}

// Intent (review findings "seeded-account-lifecycle"): adding an account from the app never overwrites a
// credential that already exists, whether another configured mailbox names it or an operator left it unshared;
// the app's password goes in a separate hub-owned entry, and removing the account deletes only that one.
func TestAddNeverOverwritesAnExistingCredential(t *testing.T) {
	for _, shared := range []bool{true, false} {
		h := newHub(t)
		mail := testmail.Start(t)
		mail.AppendFixtures()
		id := store.AccountID(mail.Addr, testmail.User)
		h.Vault.Set("imap-"+id, "theirs")
		if shared {
			if err := h.Store.AddAccount(store.Account{ID: "other", Name: "other", Kind: "imap", Addr: "other:143", Security: "none", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:imap-" + id}); err != nil {
				t.Fatal(err)
			}
		}
		a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
		if err != nil {
			t.Fatalf("shared=%v: %v", shared, err)
		}
		if v, _, _ := h.Vault.Get("imap-" + id); v != "theirs" {
			t.Errorf("shared=%v: the existing credential is now %q", shared, v)
		}
		if v, ok, _ := h.Vault.Get("imap-" + id + "-app"); !ok || v != testmail.Password {
			t.Errorf("shared=%v: the app's password was not stored in its own entry", shared)
		}
		if err := h.RemoveAccount(a.ID); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := h.Vault.Get("imap-" + id); v != "theirs" {
			t.Errorf("shared=%v: removal changed the existing credential: %q", shared, v)
		}
		if _, ok, _ := h.Vault.Get("imap-" + id + "-app"); ok {
			t.Errorf("shared=%v: the hub-owned entry survived removal", shared)
		}
	}
}

// failingSet fails writes of one name while fail is set.
type failingSet struct {
	secret.Store
	fail bool
}

func (f *failingSet) Set(n, v string) error {
	if f.fail {
		return errors.New("empty values are refused")
	}
	return f.Store.Set(n, v)
}

// Intent (review finding "account-removal-credential-cleanup"): a rejected replacement write leaves no
// removed account's password behind, because its pending deletion is carried out before the write.
func TestRejectedSecretWriteLeavesNoStrandedPassword(t *testing.T) {
	h := newHub(t)
	fv := &failingVault{Store: h.Vault}
	h.Vault = fv
	mail := testmail.Start(t)
	mail.AppendFixtures()
	a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
	if err != nil {
		t.Fatal(err)
	}
	name := "imap-" + a.ID
	fv.fail = true
	h.RemoveAccount(a.ID)
	fv.fail = false
	fs := &failingSet{Store: fv, fail: true}
	h.Vault = fs
	if h.SetSecret(name, "") == nil {
		t.Fatal("the rejected write was reported as success")
	}
	fs.fail = false
	h.RemoveAccount("no-such-account")
	if _, ok, err := h.Vault.Get(name); err != nil || ok {
		t.Errorf("the removed account's password has no owner and was never deleted: present=%v err=%v", ok, err)
	}
}

// Intent (review finding "account-removal-credential-cleanup"): an unrelated credential whose deletion keeps
// failing does not stop a different mailbox from being added.
func TestUnrelatedFailedCleanupDoesNotBlockAnAdd(t *testing.T) {
	h := newHub(t)
	fv := &failingVault{Store: h.Vault}
	h.Vault = fv
	first := testmail.Start(t)
	first.AppendFixtures()
	a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "first", Addr: first.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
	if err != nil {
		t.Fatal(err)
	}
	fv.fail = true
	h.RemoveAccount(a.ID)
	second := testmail.Start(t)
	second.AppendFixtures()
	if _, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "second", Addr: second.Addr, Security: "none", User: testmail.User, Password: testmail.Password}); err != nil {
		t.Fatalf("an unrelated failed deletion blocked the add: %v", err)
	}
}

// Intent (review finding "imap-placeholder-status-and-add-test"): a first login that works but meets a
// message too large to read is added, not rolled back, and its status carries the note.
func TestAddKeepsAnAccountWhoseMailHasAnOversizedMessage(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	pad := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("PADDING"), 200000))
	mail.Append([]byte("From: a@example.net\r\nSubject: " + strings.Repeat("S", 2<<20) + "\r\nMessage-ID: <huge@x>\r\nDate: Mon, 14 Dec 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n--XX\r\nContent-Type: text/plain\r\n\r\nibis\r\n--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\n" + pad + "\r\n--XX--\r\n"))
	a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
	if err != nil {
		t.Fatalf("the account was rejected: %v", err)
	}
	if !strings.Contains(a.LastError, "too large to read") {
		t.Errorf("status = %q, want the placeholder note", a.LastError)
	}
	if convs, _ := h.Store.Conversations("", 10, 0); len(convs) != 1 {
		t.Errorf("%d conversations, want the placeholder", len(convs))
	}
}

// Intent (review finding "account-removal-credential-cleanup"): a credential the hub created and failed to
// delete is the hub's again when the same account is re-added, so removing it later deletes it; and an
// operator's secret command written while the cleanup is pending is never deleted by the retry.
func TestPendingCleanupIsResolvedBeforeACredentialNameIsReused(t *testing.T) {
	h := newHub(t)
	fv := &failingVault{Store: h.Vault}
	h.Vault = fv
	mail := testmail.Start(t)
	mail.AppendFixtures()
	req := hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}
	a, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	name := "imap-" + a.ID
	fv.fail = true
	if h.RemoveAccount(a.ID) == nil {
		t.Fatal("failed deletion was reported as success")
	}
	fv.fail = false

	if err := h.SetSecret(name, "operator-value"); err != nil {
		t.Fatal(err)
	}
	h.RemoveAccount("no-such-account")
	if v, ok, _ := h.Vault.Get(name); !ok || v != "operator-value" {
		t.Fatalf("the retry deleted the operator's credential: %q present=%v", v, ok)
	}
	h.Vault.Delete(name)

	fv.fail = true
	b, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if h.RemoveAccount(b.ID) == nil {
		t.Fatal("failed deletion was reported as success")
	}
	fv.fail = false
	c, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	h.RemoveAccount("no-such-account") // a retry while the replacement is live
	if err := h.RemoveAccount(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get(name); ok {
		t.Error("a hub-created credential was kept as if it were the operator's")
	}
}

// Intent (review finding "account-removal-credential-cleanup"): when the cleanup record cannot be cleared as
// a name is reused, the operator's value is never left beside a pending deletion that could remove it; once
// the record can be cleared the retry finishes and a later secret write survives every drain.
func TestCleanupRecordFailureAtTheWriteBoundaryNeverArmsADeletion(t *testing.T) {
	dir := t.TempDir()
	h := newHubIn(t, dir)
	fv := &failingVault{Store: h.Vault}
	h.Vault = fv
	mail := testmail.Start(t)
	mail.AppendFixtures()
	req := hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}
	a, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	name := "imap-" + a.ID
	fv.fail = true
	if h.RemoveAccount(a.ID) == nil {
		t.Fatal("failed deletion was reported as success")
	}
	fv.fail = false

	raw, err := sql.Open("sqlite", filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER lock_cleanup BEFORE DELETE ON pending_cleanup BEGIN SELECT RAISE(ABORT, 'cleanup record locked'); END`); err != nil {
		t.Fatal(err)
	}
	if h.SetSecret(name, "operator-value") == nil {
		t.Fatal("a secret write went ahead although its pending deletion could not be cleared")
	}
	if v, present, err := h.Vault.Get(name); err != nil || present {
		t.Fatalf("the replacement was installed beside a pending deletion: %q present=%v err=%v", v, present, err)
	}
	pending, err := h.Store.PendingCleanups()
	if err != nil || !slices.Contains(pending, name) {
		t.Fatalf("the cleanup record for %q is gone: %v err=%v", name, pending, err)
	}

	if _, err := raw.Exec(`DROP TRIGGER lock_cleanup`); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount("no-such-account"); err != nil {
		t.Fatalf("the retried cleanup failed: %v", err)
	}
	if err := h.SetSecret(name, "operator-value"); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount("no-such-account"); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := h.Vault.Get(name); !ok || v != "operator-value" {
		t.Fatalf("a later drain deleted the operator's value: %q present=%v", v, ok)
	}
}
