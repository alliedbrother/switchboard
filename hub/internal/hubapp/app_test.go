package hubapp

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
)

// Intent: the hub refuses an unusable credential setup at start-up, and keeps its own
// admin token only in the encrypted vault (review findings linux-secret-storage, unusable-account-state).

func cfg(t *testing.T, mutate func(c *config.Config)) *config.Config {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "master.key")
	if err := secret.GenerateMasterKey(key); err != nil {
		t.Fatal(err)
	}
	c := &config.Config{DataDir: filepath.Join(dir, "data"), MasterKeyFile: key, VaultPath: filepath.Join(dir, "data", "secrets.enc")}
	if mutate != nil {
		mutate(c)
	}
	return c
}

func account(ref string) config.AccountConfig {
	return config.AccountConfig{Name: "personal", Addr: "127.0.0.1:1", Security: "none", User: "u", PasswordRef: ref}
}

func TestOpenKeepsAdminTokenOnlyInTheVault(t *testing.T) {
	c := cfg(t, nil)
	a, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	tok := a.AdminToken
	a.Close()
	if len(tok) != 64 {
		t.Fatalf("admin token = %q", tok)
	}
	entries, _ := os.ReadDir(c.DataDir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(c.DataDir, e.Name()))
		if strings.Contains(string(b), tok) {
			t.Errorf("%s holds the admin token in plaintext", e.Name())
		}
	}
	again, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.AdminToken != tok {
		t.Error("admin token changed between starts")
	}
}

func TestOpenRejectsUnusableCredentials(t *testing.T) {
	withBackend(t, "linux")
	empty := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(empty, []byte("\n"), 0o600)
	for name, c := range map[string]*config.Config{
		"no master key":         cfg(t, func(c *config.Config) { c.MasterKeyFile = "" }),
		"plaintext not allowed": cfg(t, func(c *config.Config) { c.Accounts = []config.AccountConfig{account("env:ANY")} }),
		"empty credential file": cfg(t, func(c *config.Config) {
			c.AllowPlaintextSecrets = true
			c.Accounts = []config.AccountConfig{account("file:" + empty)}
		}),
		"missing vault entry": cfg(t, func(c *config.Config) { c.Accounts = []config.AccountConfig{account("vault:nope")} }),
		"world-readable key":  cfg(t, func(c *config.Config) { os.Chmod(c.MasterKeyFile, 0o644) }),
	} {
		if a, err := Open(c); err == nil {
			a.Close()
			t.Errorf("%s: hub started", name)
		}
	}
}

// Intent (review finding "hub-startup-bypasses-lifecycle"): simultaneous first opens of one data directory
// all receive the one admin token that ends up persisted.
func TestSimultaneousFirstOpensShareOneAdminToken(t *testing.T) {
	c := cfg(t, nil)
	const n = 6
	tokens := make([]string, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			a, err := Open(c)
			if err == nil {
				tokens[i] = a.AdminToken
				a.Close()
			}
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()
	later, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer later.Close()
	for i := range tokens {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if tokens[i] != later.AdminToken {
			t.Fatalf("open %d got a token that is not the persisted one", i)
		}
	}
}
