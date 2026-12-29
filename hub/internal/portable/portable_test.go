package portable

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intent: a hub can move to another machine through export and import (SCR-34 plan, piece 1)
// without credentials or mail in plaintext in the file.

func newHub(t *testing.T) (*hub.Hub, *store.Store, *secret.Vault) {
	t.Helper()
	dir := t.TempDir()
	secret.GenerateMasterKey(filepath.Join(dir, "k"))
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
	return &hub.Hub{Store: st, Vault: v, Resolver: secret.Resolver{Vault: v}}, st, v
}

func TestExportImportRoundTrip(t *testing.T) {
	mail := testmail.Start(t)
	mail.AppendFixtures()
	src, srcStore, srcVault := newHub(t)
	if _, err := src.AddAccount(context.Background(), hub.AddAccountRequest{Name: "personal", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}); err != nil {
		t.Fatal(err)
	}
	data, err := Export(srcStore, srcVault, "a long passphrase")
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{testmail.Password, "Lease renewal", "quokka", "personal", testmail.User} {
		if bytes.Contains(data, []byte(leak)) {
			t.Errorf("export file contains %q in plaintext", leak)
		}
	}

	dst, dstStore, dstVault := newHub(t)
	c, err := Import(data, "a long passphrase", dstStore, dstVault)
	if err != nil || c.Accounts != 1 || c.Messages != 6 {
		t.Fatalf("import = %+v, %v", c, err)
	}
	want, _ := srcStore.Conversations("", 50, 0)
	got, _ := dstStore.Conversations("", 50, 0)
	if len(got) != 4 || !reflect.DeepEqual(want, got) {
		t.Errorf("conversations differ after import:\nwant %+v\n got %+v", want, got)
	}
	if h, _ := dstStore.Search("quokka", 10); len(h) != 1 {
		t.Errorf("search after import = %+v", h)
	}
	// The imported account can sync on the new hub with the restored password, adding nothing twice.
	if err := dst.SyncAll(context.Background()); err != nil {
		t.Fatalf("sync after import: %v", err)
	}
	if n, _ := dstStore.MessageCount(); n != 6 {
		t.Errorf("messages after sync = %d, want 6", n)
	}
	// Device tokens are not exported.
	if ds, _ := dstStore.Devices(); len(ds) != 0 {
		t.Errorf("devices exported: %+v", ds)
	}
}

func TestExportImportRefusesBadInput(t *testing.T) {
	_, st, v := newHub(t)
	if _, err := Export(st, v, "short"); err == nil {
		t.Error("short passphrase accepted")
	}
	data, err := Export(st, v, "a long passphrase")
	if err != nil {
		t.Fatal(err)
	}
	_, dst, dv := newHub(t)
	if _, err := Import(data, "another passphrase", dst, dv); err == nil {
		t.Error("wrong passphrase accepted")
	}
	tampered := append([]byte{}, data...)
	tampered[len(tampered)-1] ^= 1
	if _, err := Import(tampered, "a long passphrase", dst, dv); err == nil {
		t.Error("tampered export accepted")
	}
	if _, err := Import([]byte("hello"), "a long passphrase", dst, dv); err == nil {
		t.Error("random file accepted")
	}
}

// Intent (finding "archive-consistent-restore"): an export that could not restore an account's password is
// refused with the account named, rather than silently leaving the password out.
func TestExportRefusesAccountsItCannotRestore(t *testing.T) {
	_, st, v := newHub(t)
	if err := st.AddAccount(store.Account{ID: "a1", Name: "envbox", Kind: "imap", Addr: "h:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "env:PW"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(st, v, "a long passphrase"); err == nil || !strings.Contains(err.Error(), "envbox") {
		t.Errorf("env-held password: err = %v", err)
	}
	st.DeleteAccount("a1")
	if err := st.AddAccount(store.Account{ID: "a2", Name: "lostbox", Kind: "imap", Addr: "h:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:imap-a2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(st, v, "a long passphrase"); err == nil || !strings.Contains(err.Error(), "lostbox") {
		t.Errorf("missing vault entry: err = %v", err)
	}
}

func goodAccount() account {
	return account{ID: "a1", Name: "box", Kind: "imap", Addr: "h:993", Security: "tls", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:imap-a1"}
}

// Intent (finding "archive-consistent-restore"): an import that is refused or fails halfway leaves the
// destination hub exactly as it was, and its credentials too.
func TestFailedImportLeavesTheHubAsItWas(t *testing.T) {
	for name, a := range map[string]archive{
		"password kept outside the vault": {Version: 1, Accounts: []account{{ID: "a1", Name: "box", Kind: "imap", Addr: "h:993", Security: "tls", User: "u", SecretName: "env:PW"}}, AccountSecrets: map[string]string{}},
		"password missing":                {Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{}},
		"mail for an unlisted account":    {Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{"imap-a1": "pw"}, Messages: []store.Message{{Account: "zz", Folder: "INBOX", UIDValidity: 1, UID: 1}}},
		// The sync position names an account the archive does not list: the database step fails after the
		// passwords were written, and must undo them and the accounts and mail written before it.
		"database step fails": {Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{"imap-a1": "pw"},
			Messages:  []store.Message{{Account: "a1", Folder: "INBOX", UIDValidity: 1, UID: 1, MessageID: "m@x", ThreadKey: "t", Subject: "kept?", SentAt: time.Unix(1, 0)}},
			SyncState: []store.SyncState{{Account: "zz", Folder: "INBOX", UIDValidity: 1, LastUID: 1}}},
	} {
		_, dst, dv := newHub(t)
		dv.Set("existing", "value")
		data, err := seal(a, "a long passphrase")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Import(data, "a long passphrase", dst, dv); err == nil {
			t.Errorf("%s: import succeeded", name)
		}
		if accts, _ := dst.Accounts(); len(accts) != 0 {
			t.Errorf("%s: accounts written: %+v", name, accts)
		}
		if n, _ := dst.MessageCount(); n != 0 {
			t.Errorf("%s: %d messages written", name, n)
		}
		if _, ok, _ := dv.Get("imap-a1"); ok {
			t.Errorf("%s: password left in the vault", name)
		}
		if val, ok, _ := dv.Get("existing"); !ok || val != "value" {
			t.Errorf("%s: existing vault entry lost", name)
		}
	}
}

// Intent (finding "archive-consistent-restore"): an archive with an unused password, mail-less folder
// membership, a stray sync position or an account the hub already has is refused before anything is written.
func TestImportRefusesInconsistentOrConflictingArchives(t *testing.T) {
	msg := store.Message{Account: "a1", Folder: "INBOX", UIDValidity: 1, UID: 1, MessageID: "m@x", ThreadKey: "t", Subject: "s", SentAt: time.Unix(1, 0)}
	base := func() archive {
		return archive{Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{"imap-a1": "pw"}, Messages: []store.Message{msg}}
	}
	unused := base()
	unused.AccountSecrets["stray"] = "pw2"
	orphanRef := base()
	orphanRef.Refs = []store.FolderRef{{Account: "a1", MessageID: "other@x", Folder: "Archive", UIDValidity: 1, UID: 2}}
	orphanCursor := base()
	orphanCursor.SyncState = []store.SyncState{{Account: "zz", Folder: "INBOX", UIDValidity: 1, LastUID: 1}}
	twice := base()
	twice.Accounts = append(twice.Accounts, goodAccount())
	for name, a := range map[string]archive{"unreferenced password": unused, "membership of absent mail": orphanRef, "cursor of an unlisted account": orphanCursor, "account listed twice": twice} {
		_, dst, dv := newHub(t)
		data, _ := seal(a, "a long passphrase")
		if _, err := Import(data, "a long passphrase", dst, dv); err == nil {
			t.Errorf("%s: import succeeded", name)
		}
		if _, ok, _ := dv.Get("stray"); ok {
			t.Errorf("%s: stray password written", name)
		}
		if n, _ := dst.MessageCount(); n != 0 {
			t.Errorf("%s: mail written", name)
		}
	}

	// The destination already has "box" with its own password: the import must leave both untouched.
	_, dst, dv := newHub(t)
	if err := dst.AddAccount(store.Account{ID: "mine", Name: "box", Kind: "imap", Addr: "x:993", Security: "tls", User: "me", Folders: []string{"INBOX"}, SecretName: "vault:imap-mine"}); err != nil {
		t.Fatal(err)
	}
	dv.Set("imap-mine", "mine")
	dv.Set("imap-a1", "operator")
	data, _ := seal(base(), "a long passphrase")
	if _, err := Import(data, "a long passphrase", dst, dv); err == nil {
		t.Fatal("import over an existing account name succeeded")
	}
	if v, _, _ := dv.Get("imap-a1"); v != "operator" {
		t.Errorf("existing secret overwritten: %q", v)
	}
	if v, _, _ := dv.Get("imap-mine"); v != "mine" {
		t.Errorf("destination secret changed: %q", v)
	}
}

// brokenDelete takes the database away once the passwords are written, so the database step fails, and
// refuses to delete them again.
type brokenDelete struct {
	secret.Store
	st *store.Store
}

func (b brokenDelete) SetMany(m map[string]string) error {
	if err := b.Store.SetMany(m); err != nil {
		return err
	}
	return b.st.Close()
}

func (brokenDelete) Delete(string) error { return errDelete }

var errDelete = errors.New("keychain refused the delete")

// Intent (finding "archive-consistent-restore"): when the database step fails and a password cannot be
// put back, the import names the credential left behind rather than reporting only the first error.
func TestImportReportsAFailedRollback(t *testing.T) {
	m := store.Message{Account: "a1", Folder: "INBOX", UIDValidity: 1, UID: 1, MessageID: "m@x", ThreadKey: "t", Subject: "s", SentAt: time.Unix(1, 0)}
	a := archive{Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{"imap-a1": "pw"}, Messages: []store.Message{m}}
	_, dst, dv := newHub(t)
	data, _ := seal(a, "a long passphrase")
	_, err := Import(data, "a long passphrase", dst, brokenDelete{dv, dst})
	if err == nil || !strings.Contains(err.Error(), errDelete.Error()) || !strings.Contains(err.Error(), `"imap-a1"`) {
		t.Fatalf("err = %v, want it to name the credential left behind and carry the failed rollback", err)
	}
}

// Intent (finding "archive-consistent-restore"): a hub imported from an archive resumes from its saved
// cursor after reopening: nothing is fetched or stored twice.
func TestImportedHubResumesFromItsCursorAfterReopen(t *testing.T) {
	mail := testmail.Start(t)
	mail.AppendFixtures()
	src, srcStore, srcVault := newHub(t)
	if _, err := src.AddAccount(context.Background(), hub.AddAccountRequest{Name: "personal", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password}); err != nil {
		t.Fatal(err)
	}
	data, err := Export(srcStore, srcVault, "a long passphrase")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	secret.GenerateMasterKey(filepath.Join(dir, "k"))
	key, _ := secret.LoadMasterKey(filepath.Join(dir, "k"))
	v, _ := secret.OpenVault(filepath.Join(dir, "v.enc"), key)
	if _, err := Import(data, "a long passphrase", st, v); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	states, _ := st.SyncStates()
	if len(states) == 0 || states[0].LastUID == 0 {
		t.Fatalf("saved cursor lost after reopen: %+v", states)
	}
	h := &hub.Hub{Store: st, Vault: v, Resolver: secret.Resolver{Vault: v}}
	if err := h.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.MessageCount(); n != 6 {
		t.Errorf("messages after reopen and sync = %d, want 6", n)
	}
}

// Intent (review finding "archive-consistent-restore"): an archive whose credential name is already used on
// the destination is refused without overwriting it; a restored credential becomes hub-owned together with
// its account, so removing the account later queues its deletion.
func TestImportNeverOverwritesADestinationCredentialAndOwnsWhatItRestores(t *testing.T) {
	a := archive{Version: 1, Accounts: []account{goodAccount()}, AccountSecrets: map[string]string{"imap-a1": "restored"}}
	data, _ := seal(a, "a long passphrase")

	_, dst, dv := newHub(t)
	dst.AddAccount(store.Account{ID: "other", Name: "other", Kind: "imap", Addr: "x:993", Security: "tls", User: "me", Folders: []string{"INBOX"}, SecretName: "vault:imap-a1"})
	dv.Set("imap-a1", "theirs")
	if _, err := Import(data, "a long passphrase", dst, dv); err == nil {
		t.Fatal("import over a used credential name succeeded")
	}
	if v, _, _ := dv.Get("imap-a1"); v != "theirs" {
		t.Errorf("destination credential overwritten: %q", v)
	}

	_, clean, cv := newHub(t)
	if _, err := Import(data, "a long passphrase", clean, cv); err != nil {
		t.Fatal(err)
	}
	if err := clean.RemoveAccount("a1", false); err != nil {
		t.Fatal(err)
	}
	if pending, _ := clean.PendingCleanups(); !reflect.DeepEqual(pending, []string{"imap-a1"}) {
		t.Errorf("a restored credential was not hub-owned: pending cleanups %v", pending)
	}
}
