package hubapp

import (
	"os"
	"sync"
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
	newKeychain = func(string) secret.Store { panic("a test reached the real Keychain constructor") }
	os.Exit(m.Run())
}

// withBackend stands in for one macOS login: every service name gets its own disposable store, as separate
// Keychain services do, and the stores are returned by service.
func withBackend(t *testing.T, os string) map[string]*memStore {
	t.Helper()
	services := map[string]*memStore{}
	oldGoos, oldNew := goos, newKeychain
	goos, newKeychain = os, func(service string) secret.Store {
		if services[service] == nil {
			services[service] = &memStore{m: map[string]string{}}
		}
		return services[service]
	}
	t.Cleanup(func() { goos, newKeychain = oldGoos, oldNew })
	return services
}

// Intent (finding "mac-hub-credential-backend"): on macOS without a master key file the hub keeps its
// admin token in the Keychain; with one, or on Linux, it keeps them in the encrypted file.
func TestMacHubUsesTheKeychainAndLinuxTheEncryptedFile(t *testing.T) {
	services := withBackend(t, "darwin")
	c := cfg(t, func(c *config.Config) { c.MasterKeyFile = "" })
	a, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if len(services) != 1 {
		t.Fatalf("services = %v", services)
	}
	for _, mem := range services {
		if mem.m["admin-token"] != a.AdminToken || len(a.AdminToken) != 64 {
			t.Errorf("admin token is not in the keychain store: %v", mem.m)
		}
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

// Intent (finding "mac-hub-credential-backend", round four): two hubs under one macOS login never share
// credentials, and one hub finds its own again after a restart.
func TestTwoHubsUnderOneLoginKeepSeparateCredentials(t *testing.T) {
	services := withBackend(t, "darwin")
	noKey := func(c *config.Config) { c.MasterKeyFile = "" }
	c1, c2 := cfg(t, noKey), cfg(t, noKey)
	a1, err := Open(c1)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := Open(c2)
	if err != nil {
		t.Fatal(err)
	}
	if a1.AdminToken == a2.AdminToken {
		t.Error("two hubs share one admin token")
	}
	a1.Vault.Set("imap-same", "first hub's password")
	a2.Vault.Set("imap-same", "second hub's password")
	if v, _, _ := a1.Vault.Get("imap-same"); v != "first hub's password" {
		t.Errorf("the second hub overwrote the first's mailbox password: %q", v)
	}
	a2.Vault.Delete("imap-same")
	if _, ok, _ := a1.Vault.Get("imap-same"); !ok {
		t.Error("the second hub removed the first's mailbox password")
	}
	a1.Close()
	a2.Close()
	again, err := Open(c1)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.AdminToken != a1.AdminToken || len(services) != 2 {
		t.Errorf("a restarted hub did not find its own namespace (services %d)", len(services))
	}
}

// Intent (review finding "mac-hub-credential-backend"): two processes opening one data directory for the first
// time agree on one Keychain namespace, so neither is left attached to a service later opens cannot find.
func TestFirstOpensOfOneDirectoryShareOneKeychainNamespace(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	ids := make([]string, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ids[i], errs[i] = keychainNamespace(dir)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range ids {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("opens disagree on the namespace: %q and %q", ids[0], ids[i])
		}
	}
	if again, _ := keychainNamespace(dir); again != ids[0] {
		t.Errorf("a later open found %q, want %q", again, ids[0])
	}
}
