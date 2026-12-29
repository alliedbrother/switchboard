package portable

import (
	"bytes"
	"context"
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
