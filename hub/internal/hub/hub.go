// Package hub ties accounts, connectors, the secret vault and the store together.
package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/connector"
	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type Hub struct {
	Store    *store.Store
	Vault    *secret.Vault
	Resolver secret.Resolver
	Now      func() time.Time

	mu sync.Mutex // one sync at a time keeps cursors and thread merges consistent
}

func (h *Hub) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// ErrInvalid wraps a request the caller can fix.
type ErrInvalid struct{ Msg string }

func (e ErrInvalid) Error() string { return e.Msg }

type AddAccountRequest struct {
	Name     string   `json:"name"`
	Addr     string   `json:"addr"`
	Security string   `json:"security"`
	User     string   `json:"user"`
	Password string   `json:"password"`
	Folders  []string `json:"folders"`
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (r *AddAccountRequest) validate() error {
	r.Name, r.Addr, r.User = strings.TrimSpace(r.Name), strings.TrimSpace(r.Addr), strings.TrimSpace(r.User)
	if r.Security == "" {
		r.Security = "tls"
	}
	switch {
	case r.Name == "" || len(r.Name) > 64:
		return ErrInvalid{"name is required (up to 64 characters)"}
	case r.User == "" || r.Password == "":
		return ErrInvalid{"user and password are required"}
	}
	host, _, err := net.SplitHostPort(r.Addr)
	if err != nil || host == "" {
		return ErrInvalid{"server must look like imap.example.org:993"}
	}
	switch r.Security {
	case "tls", "starttls":
	case "none":
		if !isLoopback(host) {
			return ErrInvalid{"unencrypted IMAP is only allowed for a server on this machine"}
		}
	default:
		return ErrInvalid{"security must be tls, starttls or none"}
	}
	if len(r.Folders) == 0 {
		r.Folders = []string{"INBOX"}
	}
	return nil
}

func (h *Hub) connectorFor(a store.Account) (connector.Connector, error) {
	pw, err := h.Resolver.Resolve(a.SecretName)
	if err != nil {
		return nil, fmt.Errorf("account %s: %w", a.Name, err)
	}
	return imapsync.Connector{Acct: imapsync.Account{ID: a.ID, Name: a.Name, Addr: a.Addr, Security: a.Security, User: a.User, Password: pw, Folders: a.Folders}}, nil
}

// SyncAccount syncs one account and records the outcome on it.
// It reads the account again under the lock, so work queued before a removal or a re-add syncs the
// account as it is now, or nothing if it is gone.
func (h *Hub) SyncAccount(ctx context.Context, a store.Account) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cur, ok, err := h.Store.Account(a.ID)
	if err != nil || !ok {
		return 0, err
	}
	return h.syncLocked(ctx, cur)
}

func (h *Hub) syncLocked(ctx context.Context, a store.Account) (int, error) {
	c, err := h.connectorFor(a)
	var n int
	if err == nil {
		n, err = c.Sync(ctx, h.Store)
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if serr := h.Store.SetAccountStatus(a.ID, msg, h.now()); serr != nil && err == nil {
		err = serr
	}
	return n, err
}

// SyncAll syncs every account; one failing account never stops the others,
// and the returned error names each failure.
func (h *Hub) SyncAll(ctx context.Context) error {
	accts, err := h.Store.Accounts()
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range accts {
		if _, err := h.SyncAccount(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name, err))
		}
	}
	return errors.Join(errs...)
}

// AddAccount stores the password in the vault, checks the login with a first
// sync and keeps the account only if that works.
func (h *Hub) AddAccount(ctx context.Context, req AddAccountRequest) (store.Account, error) {
	if err := req.validate(); err != nil {
		return store.Account{}, err
	}
	if h.Vault == nil {
		return store.Account{}, ErrInvalid{"adding accounts needs the encrypted vault (master_key_file)"}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id := store.AccountID(req.Addr, req.User)
	a := store.Account{ID: id, Name: req.Name, Kind: "imap", Addr: req.Addr, Security: req.Security, User: req.User,
		Folders: req.Folders, SecretName: "vault:imap-" + id}
	if err := h.Store.AddAccount(a); err != nil {
		return store.Account{}, err
	}
	rollback := func() { h.Store.DeleteAccount(id); h.Vault.Delete("imap-" + id) }
	if err := h.Vault.Set("imap-"+id, req.Password); err != nil {
		rollback()
		return store.Account{}, err
	}
	if _, err := h.syncLocked(ctx, a); err != nil {
		rollback()
		return store.Account{}, err
	}
	got, _, err := h.Store.Account(id)
	return got, err
}

// RemoveAccount waits for a running sync, deletes the mail and cursors, and deletes the credential only
// when the hub created it for this account; a config-declared credential is the operator's to manage.
func (h *Hub) RemoveAccount(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok, err := h.Store.Account(id)
	if err != nil || !ok {
		return err
	}
	if err := h.Store.DeleteAccount(id); err != nil {
		return err
	}
	if err := h.Store.MarkSeedRemoved(id); err != nil {
		return err
	}
	if own := "vault:imap-" + id; h.Vault != nil && a.SecretName == own {
		return h.Vault.Delete("imap-" + id)
	}
	return nil
}

// Seed adds or updates accounts declared in the config file, except those the operator removed.
func (h *Hub) Seed(accts []store.Account) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range accts {
		if gone, err := h.Store.SeedRemoved(a.ID); err != nil {
			return err
		} else if gone {
			continue
		}
		if err := h.Store.UpsertAccount(a); err != nil {
			return err
		}
	}
	return nil
}

// CheckSecrets resolves every declared account's credential, so a missing,
// empty or forbidden credential stops the hub at start-up instead of
// producing an inbox that silently stays empty.
func (h *Hub) CheckSecrets() error {
	accts, err := h.Store.Accounts()
	if err != nil {
		return err
	}
	for _, a := range accts {
		if _, err := h.Resolver.Resolve(a.SecretName); err != nil {
			return fmt.Errorf("account %s: %w", a.Name, err)
		}
	}
	return nil
}
