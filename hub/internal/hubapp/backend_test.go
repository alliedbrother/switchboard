package hubapp

import (
	"os"
	"testing"

	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
)

// memStore is a disposable stand-in for the Keychain.
type memStore struct{ m map[string]string }

func (s *memStore) Get(n string) (string, bool, error) { v, ok := s.m[n]; return v, ok, nil }
func (s *memStore) Set(n, v string) error              { s.m[n] = v; return nil }
func (s *memStore) SetMany(e map[string]string) error {
	for k, v := range e {
		s.m[k] = v
	}
	return nil
}
func (s *memStore) Delete(n string) error { delete(s.m, n); return nil }

func TestMain(m *testing.M) {
	newKeychain = func() secret.Store { panic("a test reached the real Keychain constructor") }
	os.Exit(m.Run())
}

func withBackend(t *testing.T, os string) *memStore {
	t.Helper()
	mem := &memStore{m: map[string]string{}}
	oldGoos, oldNew := goos, newKeychain
	goos, newKeychain = os, func() secret.Store { return mem }
	t.Cleanup(func() { goos, newKeychain = oldGoos, oldNew })
	return mem
}

// Intent (finding "mac-hub-credential-backend"): on macOS without a master key file the hub keeps its
// admin token in the Keychain; with one, or on Linux, it keeps them in the encrypted file.
func TestMacHubUsesTheKeychainAndLinuxTheEncryptedFile(t *testing.T) {
	mem := withBackend(t, "darwin")
	c := cfg(t, func(c *config.Config) { c.MasterKeyFile = "" })
	a, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if mem.m["admin-token"] != a.AdminToken || len(a.AdminToken) != 64 {
		t.Errorf("admin token is not in the keychain store: %v", mem.m)
	}
	if _, err := os.Stat(c.VaultPath); err == nil {
		t.Error("an encrypted vault file was created on the keychain path")
	}

	withBackend(t, "darwin")
	withKey := cfg(t, nil)
	b, err := Open(withKey)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	if _, err := os.Stat(withKey.VaultPath); err != nil {
		t.Errorf("a configured master key did not select the file vault: %v", err)
	}

	withBackend(t, "linux")
	if _, err := Open(cfg(t, func(c *config.Config) { c.MasterKeyFile = "" })); err == nil {
		t.Error("linux without a master key started")
	}
	if _, err := Open(cfg(t, func(c *config.Config) { c.SecretBackend = "keychain" })); err == nil {
		t.Error("keychain backend accepted on linux")
	}
}
