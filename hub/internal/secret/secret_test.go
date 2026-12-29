package secret

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// Intent: SCR-34 rule that secrets live in the Keychain or an encrypted file, never plaintext config;
// review finding linux-secret-storage.

func newVault(t *testing.T) (*Vault, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master.key")
	if err := GenerateMasterKey(keyFile); err != nil {
		t.Fatal(err)
	}
	key, err := LoadMasterKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "secrets.enc")
	v, err := OpenVault(path, key)
	if err != nil {
		t.Fatal(err)
	}
	return v, path, key
}

func TestVaultRoundTripAndFileHoldsNoPlaintext(t *testing.T) {
	v, path, key := newVault(t)
	if err := v.Set("imap-1", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("correct horse")) || bytes.Contains(raw, []byte("imap-1")) {
		t.Fatal("vault file holds plaintext")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("vault mode = %o, want 600", st.Mode().Perm())
	}
	again, err := OpenVault(path, key)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := again.Get("imap-1"); !ok || got != "correct horse battery staple" {
		t.Errorf("reopened vault = %q, %v", got, ok)
	}
	again.Delete("imap-1")
	if _, ok, _ := again.Get("imap-1"); ok {
		t.Error("deleted entry still present")
	}
}

func TestVaultRejectsWrongKeyAndTampering(t *testing.T) {
	v, path, _ := newVault(t)
	v.Set("a", "secret-value")
	wrong := bytes.Repeat([]byte{7}, 32)
	if _, err := OpenVault(path, wrong); err == nil {
		t.Error("wrong key opened the vault")
	}
	raw, _ := os.ReadFile(path)
	raw[len(raw)-1] ^= 1
	os.WriteFile(path, raw, 0o600)
	if _, _, err := v.Get("a"); err == nil {
		t.Error("tampered vault was accepted")
	}
}

func TestMasterKeyMustBePrivateAndWellFormed(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "k")
	if err := GenerateMasterKey(p); err != nil {
		t.Fatal(err)
	}
	if err := GenerateMasterKey(p); err == nil {
		t.Error("keygen replaced an existing key")
	}
	os.Chmod(p, 0o644)
	if _, err := LoadMasterKey(p); err == nil || !strings.Contains(err.Error(), "accessible to others") {
		t.Errorf("group-readable key: %v", err)
	}
	os.Chmod(p, 0o600)
	os.WriteFile(p, []byte("not-hex\n"), 0o600)
	if _, err := LoadMasterKey(p); err == nil {
		t.Error("malformed key accepted")
	}
}

func TestPlaintextReferencesNeedExplicitPermission(t *testing.T) {
	t.Setenv("SB_PW", "hunter2")
	p := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(p, []byte("from-file\n"), 0o600)
	strict := Resolver{}
	for _, ref := range []string{"env:SB_PW", "file:" + p} {
		if _, err := strict.Resolve(ref); err == nil || !strings.Contains(err.Error(), "plaintext") {
			t.Errorf("%s resolved without allow_plaintext_secrets: %v", ref, err)
		}
	}
	loose := Resolver{AllowPlaintext: true}
	if v, err := loose.Resolve("env:SB_PW"); err != nil || v != "hunter2" {
		t.Errorf("env = %q, %v", v, err)
	}
	if v, err := loose.Resolve("file:" + p); err != nil || v != "from-file" {
		t.Errorf("file = %q, %v", v, err)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	os.WriteFile(empty, []byte("\n"), 0o600)
	if _, err := loose.Resolve("file:" + empty); err == nil {
		t.Error("an empty credential file must be rejected")
	}
}

func TestResolveVaultReference(t *testing.T) {
	v, _, _ := newVault(t)
	v.Set("imap-1", "pw-1")
	r := Resolver{Vault: v}
	if got, err := r.Resolve("vault:imap-1"); err != nil || got != "pw-1" {
		t.Errorf("vault ref = %q, %v", got, err)
	}
	if _, err := r.Resolve("vault:missing"); err == nil {
		t.Error("missing entry resolved")
	}
	if _, err := (Resolver{}).Resolve("vault:imap-1"); err == nil {
		t.Error("vault ref without vault resolved")
	}
}

func TestResolveKeychainUsesTheSecurityTool(t *testing.T) {
	var got []string
	r := Resolver{Run: func(name string, args ...string) ([]byte, error) {
		got = append([]string{name}, args...)
		return []byte("kc-secret\n"), nil
	}}
	v, err := r.Resolve("keychain:Switchboard/sai@example.org")
	if err != nil || v != "kc-secret" {
		t.Fatalf("keychain = %q, %v", v, err)
	}
	want := []string{"security", "find-generic-password", "-s", "Switchboard", "-a", "sai@example.org", "-w"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("command = %v, want %v", got, want)
	}
	bad := Resolver{Run: func(string, ...string) ([]byte, error) { return nil, errors.New("not found") }}
	if _, err := bad.Resolve("keychain:Switchboard/x"); err == nil {
		t.Error("missing item must be an error")
	}
}

func TestResolveRejectsBadReferences(t *testing.T) {
	for _, ref := range []string{"", "plain-password", "env:", "keychain:onlyservice", "other:x"} {
		if _, err := (Resolver{AllowPlaintext: true}).Resolve(ref); err == nil {
			t.Errorf("%q should fail", ref)
		}
	}
}

// Intent (finding "independently running commands can lose vault entries"): the CLI and a running hub
// open the same vault as separate handles; entries written by both at once must all survive.
func TestTwoHandlesWritingTheSameVaultLoseNothing(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{7}, 32)
	path := filepath.Join(dir, "secrets.enc")
	var wg sync.WaitGroup
	const each = 25
	for h := 0; h < 2; h++ {
		v, err := OpenVault(path, key)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(h int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := v.Set(fmt.Sprintf("h%d-%d", h, i), "value"); err != nil {
					t.Error(err)
				}
			}
		}(h)
	}
	wg.Wait()
	v, _ := OpenVault(path, key)
	for h := 0; h < 2; h++ {
		for i := 0; i < each; i++ {
			if _, ok, _ := v.Get(fmt.Sprintf("h%d-%d", h, i)); !ok {
				t.Errorf("entry h%d-%d was lost", h, i)
			}
		}
	}
}
