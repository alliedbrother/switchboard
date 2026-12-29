// Package hubapp assembles a running hub from its configuration.
package hubapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/api"
	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type App struct {
	Cfg        *config.Config
	Store      *store.Store
	Vault      secret.Store
	Hub        *hub.Hub
	AdminToken string
}

// Open prepares the store and vault. The vault is required: it holds account
// passwords and the admin token, so none of them sit in plaintext.
func Open(cfg *config.Config) (*App, error) { return OpenWith(cfg, false) }

// OpenWith with lenient set skips the start-up credential check, so `switchboard-hub secret` can create
// the credential a declared account is missing.
func OpenWith(cfg *config.Config, lenient bool) (*App, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	v, err := openSecrets(cfg)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.db"))
	if err != nil {
		return nil, err
	}
	h := &hub.Hub{Store: st, Vault: v, LockPath: filepath.Join(cfg.DataDir, "lifecycle.lock"), Resolver: secret.Resolver{Vault: v, AllowPlaintext: cfg.AllowPlaintextSecrets}}
	if err := h.Seed(cfg.StoreAccounts()); err != nil {
		st.Close()
		return nil, err
	}
	// The credential check and the admin token's get-or-create run under the lifecycle lock, so two first opens
	// of one directory end with one persisted token.
	unlock, err := h.Lock()
	if err != nil {
		st.Close()
		return nil, err
	}
	defer unlock()
	if !lenient {
		if err := h.CheckSecrets(); err != nil {
			st.Close()
			return nil, err
		}
	}
	admin, ok, err := v.Get("admin-token")
	if err == nil && !ok {
		raw := make([]byte, 32)
		if _, err = rand.Read(raw); err == nil {
			admin = hex.EncodeToString(raw)
			err = v.Set("admin-token", admin)
		}
	}
	if err != nil {
		st.Close()
		return nil, err
	}
	return &App{Cfg: cfg, Store: st, Vault: v, Hub: h, AdminToken: admin}, nil
}

// goos and newKeychain are replaced by tests, which never reach the real Keychain.
var (
	goos        = runtime.GOOS
	newKeychain = func(service string) secret.Store { return secret.NewKeychain(service) }
)

// openSecrets picks where credentials live: the macOS Keychain on a Mac unless a master key file is
// configured, the encrypted file vault everywhere else.
func openSecrets(cfg *config.Config) (secret.Store, error) {
	useKeychain := cfg.SecretBackend == "keychain" || (cfg.SecretBackend == "" && cfg.MasterKeyFile == "" && goos == "darwin")
	if useKeychain {
		if goos != "darwin" {
			return nil, fmt.Errorf("config: secret_backend keychain needs macOS")
		}
		ns, err := keychainNamespace(cfg.DataDir)
		if err != nil {
			return nil, err
		}
		return newKeychain("switchboard-hub." + ns), nil
	}
	if cfg.MasterKeyFile == "" {
		return nil, fmt.Errorf("config: master_key_file is required (create one with: switchboard-hub keygen -out FILE)")
	}
	key, err := secret.LoadMasterKey(cfg.MasterKeyFile)
	if err != nil {
		return nil, err
	}
	return secret.OpenVault(cfg.VaultPath, key)
}

func (a *App) Close() { a.Store.Close() }

func (a *App) Handler() http.Handler {
	return (&api.Server{Store: a.Store, Backend: a.Hub, AdminToken: a.AdminToken}).Handler()
}

// SyncLoop syncs now and then on every interval until ctx ends. A failing
// account is recorded on the account and shown by GET /v1/accounts.
func (a *App) SyncLoop(ctx context.Context) {
	run := func() {
		if err := a.Hub.SyncAll(ctx); err != nil {
			log.Printf("sync: %v", err)
		}
	}
	run()
	t := time.NewTicker(a.Cfg.Interval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// keychainNamespace is a random name kept in the data directory, so two hubs under one macOS login never
// share the admin token or a mailbox credential, and a hub finds its own items again after a restart.
func keychainNamespace(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "keychain-id")
	read := func() (string, bool) {
		b, err := os.ReadFile(path)
		id := strings.TrimSpace(string(b))
		return id, err == nil && len(id) == 32
	}
	if id, ok := read(); ok {
		return id, nil
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw)
	// The id is written to a private file and linked into place: the link is atomic and fails if another
	// process got there first, so two first opens of one directory end up with the same id and no reader
	// ever sees a half-written file.
	tmp, err := os.CreateTemp(dataDir, "keychain-id-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if got, ok := read(); ok {
			return got, nil
		}
		return "", err
	}
	return id, nil
}
