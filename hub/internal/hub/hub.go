// Package hub ties accounts, connectors, the secret vault and the store together.
package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/connector"
	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type Hub struct {
	Store    *store.Store
	Vault    secret.Store
	Resolver secret.Resolver
	Now      func() time.Time

	// LockPath names a file whose lock is held across account changes and syncs by every process using the
	// same data directory, so a command-line sync and the server never interleave with a removal.
	LockPath string

	mu sync.Mutex // the same boundary between goroutines of this process
}

// Lock takes the hub-wide lifecycle lock: nothing else adds, removes, seeds or syncs accounts until the
// returned function is called. Backup and restore hold it too.
func (h *Hub) Lock() (func(), error) { return h.lock() }

func (h *Hub) lock() (func(), error) {
	h.mu.Lock()
	if h.LockPath == "" {
		return h.mu.Unlock, nil
	}
	f, err := os.OpenFile(h.LockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != nil {
			f.Close()
		}
	}
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		h.mu.Unlock()
	}, nil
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
	unlock, err := h.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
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
	unlock, err := h.lock()
	if err != nil {
		return store.Account{}, err
	}
	defer unlock()
	id := store.AccountID(req.Addr, req.User)
	// The hub writes only an entry that is free: one that exists is the operator's (or another mailbox's)
	// and is never overwritten, so a second name is tried before the add is refused.
	secretName, err := h.freeSecretName(id)
	if err != nil {
		return store.Account{}, err
	}
	a := store.Account{ID: id, Name: req.Name, Kind: "imap", Addr: req.Addr, Security: req.Security, User: req.User,
		Folders: req.Folders, SecretName: "vault:" + secretName}
	if err := h.Store.AddAccount(a); err != nil {
		return store.Account{}, err
	}
	rollback := func() error {
		return errors.Join(h.Store.RemoveAccount(id, false), h.drainCleanups())
	}
	if err := h.Store.OwnSecret(secretName); err != nil {
		return store.Account{}, errors.Join(err, rollback())
	}
	if err := h.Vault.Set(secretName, req.Password); err != nil {
		return store.Account{}, errors.Join(err, rollback())
	}
	// Placeholders for unreadable large messages do not reject an account whose login worked; the account
	// keeps the note as its status.
	var skipped *imapsync.SkippedError
	if _, err := h.syncLocked(ctx, a); err != nil && !errors.As(err, &skipped) {
		return store.Account{}, errors.Join(err, rollback())
	}
	if err := h.Store.CommitReAdd(id); err != nil {
		return store.Account{}, errors.Join(err, rollback())
	}
	got, _, err := h.Store.Account(id)
	return got, err
}

// freeSecretName picks the vault entry for an added account: imap-<id>, or imap-<id>-app when that name is
// taken. A hub-created leftover of a failed removal is deleted first, but only the candidate's own, so an
// unrelated failed deletion never blocks an add.
func (h *Hub) freeSecretName(id string) (string, error) {
	for _, name := range []string{"imap-" + id, "imap-" + id + "-app"} {
		pending, err := h.Store.PendingCleanups()
		if err != nil {
			return "", err
		}
		if slices.Contains(pending, name) {
			if err := h.Vault.Delete(name); err != nil {
				return "", fmt.Errorf("deleting credential %q: %w", name, err)
			}
			if err := h.Store.CleanupDone(name); err != nil {
				return "", err
			}
		}
		shared, err := h.Store.SecretSharedWith(name, "")
		if err != nil {
			return "", err
		}
		_, present, err := h.Vault.Get(name)
		if err != nil {
			return "", err
		}
		if !shared && !present {
			return name, nil
		}
	}
	return "", ErrInvalid{"the credential names for this mailbox are already in use"}
}

// SetSecret stores a credential an operator provides, under the lifecycle lock. A deletion still pending for
// the name is carried out and its record cleared first, so no retry can delete the new value; if either step
// fails the write is refused, and a rejected write afterwards leaves the name empty, never holding the old
// account's password.
func (h *Hub) SetSecret(name, value string) error {
	if h.Vault == nil {
		return ErrInvalid{"secrets need the vault"}
	}
	unlock, err := h.lock()
	if err != nil {
		return err
	}
	defer unlock()
	// A name still queued for deletion is finished first: the queued deletion must never be able to remove
	// the value written here, whichever step fails or stops.
	pending, err := h.Store.PendingCleanups()
	if err != nil {
		return err
	}
	for _, n := range pending {
		if n != name {
			continue
		}
		if err := h.Vault.Delete(name); err != nil {
			return fmt.Errorf("finishing the pending deletion of credential %q: %w", name, err)
		}
		if err := h.Store.CleanupDone(name); err != nil {
			return fmt.Errorf("clearing the pending deletion of credential %q: %w", name, err)
		}
	}
	return h.Vault.Set(name, value)
}

// drainCleanups deletes the credentials of removed accounts that the hub created. A failure leaves the name
// pending, so the next removal or start retries it; an add or a secret write retries only the name it reuses.
func (h *Hub) drainCleanups() error {
	if h.Vault == nil {
		return nil
	}
	names, err := h.Store.PendingCleanups()
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if err := h.Vault.Delete(n); err != nil {
			errs = append(errs, fmt.Errorf("deleting credential %q: %w", n, err))
			continue
		}
		errs = append(errs, h.Store.CleanupDone(n))
	}
	return errors.Join(errs...)
}

// RemoveAccount waits for a running sync and deletes the mail and cursors. The credential is deleted only
// when the hub created it (a config-declared one is the operator's); if that deletion fails it stays
// pending and every later removal or start retries it.
func (h *Hub) RemoveAccount(id string) error {
	unlock, err := h.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok, err := h.Store.Account(id); err != nil {
		return err
	} else if ok {
		if err := h.Store.RemoveAccount(id, true); err != nil {
			return err
		}
	}
	return h.drainCleanups()
}

// Seed adds or updates accounts declared in the config file, except those the operator removed.
func (h *Hub) Seed(accts []store.Account) error {
	unlock, err := h.lock()
	if err != nil {
		return err
	}
	defer unlock()
	for _, a := range accts {
		if gone, err := h.Store.SeedRemoved(a.ID); err != nil {
			return err
		} else if gone {
			continue
		}
		if mine, err := h.Store.UserAdded(a.ID); err != nil {
			return err
		} else if mine {
			continue
		}
		if err := h.Store.UpsertAccount(a); err != nil {
			return err
		}
	}
	return h.drainCleanups()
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
