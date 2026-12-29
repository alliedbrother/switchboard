// Package portable moves a hub to another machine: one passphrase-encrypted
// archive holds the accounts, mail, sync positions and the accounts' vault
// secrets. Device tokens are not exported; each device pairs again.
package portable

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/scrypt"

	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

var magic = []byte("SBX1")

type archive struct {
	Version        int
	Accounts       []account
	AccountSecrets map[string]string // vault entry name -> value
	Messages       []store.Message
	Refs           []store.FolderRef
	SyncState      []store.SyncState
}

func deriveKey(pass string, salt []byte) ([]byte, error) {
	return scrypt.Key([]byte(pass), salt, 1<<15, 8, 1, 32)
}

// account carries the secret reference, which the API's account type hides.
type account struct {
	ID, Name, Kind, Addr, Security, User string
	Folders                              []string
	SecretName                           string
}

func refKind(ref string) string {
	if i := strings.Index(ref, ":"); i > 0 {
		return ref[:i] + ":"
	}
	return "unknown reference"
}

type Counts struct{ Accounts, Messages int }

func Export(st *store.Store, v secret.Store, pass string) ([]byte, error) {
	if len(pass) < 8 {
		return nil, errors.New("passphrase must be at least 8 characters")
	}
	a := archive{Version: 1, AccountSecrets: map[string]string{}}
	sn, err := st.Snapshot()
	if err != nil {
		return nil, err
	}
	for _, x := range sn.Accounts {
		a.Accounts = append(a.Accounts, account{x.ID, x.Name, x.Kind, x.Addr, x.Security, x.User, x.Folders, x.SecretName})
		name, ok := strings.CutPrefix(x.SecretName, "vault:")
		if !ok {
			return nil, fmt.Errorf("account %q keeps its password outside the vault (%s), so an export could not restore it; move it into the vault with `switchboard-hub secret` first", x.Name, refKind(x.SecretName))
		}
		if v == nil {
			return nil, errors.New("accounts use the vault but no vault is open")
		}
		val, found, err := v.Get(name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("account %q has no password in the vault (entry %q), so an export could not restore it; create it with `switchboard-hub secret`", x.Name, name)
		}
		a.AccountSecrets[name] = val
	}
	a.Messages, a.Refs, a.SyncState = sn.Messages, sn.Refs, sn.Sync
	return seal(a, pass)
}

func seal(a archive, pass string) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(a); err != nil {
		return nil, err
	}
	zw.Close()
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, err := deriveKey(pass, salt)
	if err != nil {
		return nil, err
	}
	sealed, err := secret.Seal(key, buf.Bytes())
	if err != nil {
		return nil, err
	}
	return append(append(append([]byte{}, magic...), salt...), sealed...), nil
}

func Import(data []byte, pass string, st *store.Store, v secret.Store) (Counts, error) {
	if len(data) < len(magic)+16 || !bytes.Equal(data[:len(magic)], magic) {
		return Counts{}, errors.New("not a Switchboard export")
	}
	key, err := deriveKey(pass, data[len(magic):len(magic)+16])
	if err != nil {
		return Counts{}, err
	}
	plain, err := secret.Open(key, data[len(magic)+16:])
	if err != nil {
		return Counts{}, errors.New("wrong passphrase or damaged export")
	}
	zr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return Counts{}, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return Counts{}, err
	}
	var a archive
	if err := json.Unmarshal(raw, &a); err != nil {
		return Counts{}, err
	}
	if a.Version != 1 {
		return Counts{}, fmt.Errorf("unsupported export version %d", a.Version)
	}
	// Everything is checked before the destination changes.
	if len(a.Accounts) > 0 && v == nil {
		return Counts{}, errors.New("the export holds account passwords; configure master_key_file on this hub first")
	}
	sn := store.Snapshot{Messages: a.Messages, Refs: a.Refs, Sync: a.SyncState}
	ids := map[string]bool{}
	referenced := map[string]bool{}
	existing, err := st.Accounts()
	if err != nil {
		return Counts{}, err
	}
	for _, ac := range a.Accounts {
		name, ok := strings.CutPrefix(ac.SecretName, "vault:")
		if !ok {
			return Counts{}, fmt.Errorf("account %q keeps its password outside the vault; this export cannot restore it", ac.Name)
		}
		if _, ok := a.AccountSecrets[name]; !ok {
			return Counts{}, fmt.Errorf("the export has no password for account %q", ac.Name)
		}
		for _, e := range existing {
			if e.ID == ac.ID || e.Name == ac.Name {
				return Counts{}, fmt.Errorf("this hub already has an account named %q or with the same login; import into a hub without it", ac.Name)
			}
		}
		if ids[ac.ID] {
			return Counts{}, fmt.Errorf("the export lists account %q twice", ac.Name)
		}
		ids[ac.ID], referenced[name] = true, true
		sn.Accounts = append(sn.Accounts, store.Account{ID: ac.ID, Name: ac.Name, Kind: ac.Kind, Addr: ac.Addr, Security: ac.Security,
			User: ac.User, Folders: ac.Folders, SecretName: ac.SecretName})
	}
	for name := range a.AccountSecrets {
		if !referenced[name] {
			return Counts{}, fmt.Errorf("the export holds a password (%q) that no account uses", name)
		}
	}
	held := map[string]bool{} // account + message-id of every message the archive carries
	for _, m := range a.Messages {
		if !ids[m.Account] {
			return Counts{}, errors.New("the export holds mail for an account it does not list")
		}
		held[m.Account+"\x00"+m.MessageID] = true
	}
	for _, r := range a.Refs {
		if !ids[r.Account] || !held[r.Account+"\x00"+r.MessageID] {
			return Counts{}, errors.New("the export holds a folder membership for mail it does not carry")
		}
	}
	for _, c := range a.SyncState {
		if !ids[c.Account] {
			return Counts{}, errors.New("the export holds a sync position for an account it does not list")
		}
	}
	// Every credential the archive brings must be new here: the restore never overwrites one this hub
	// already holds, which belongs to a mailbox or an operator here.
	for name := range a.AccountSecrets {
		_, found, err := v.Get(name)
		if err != nil {
			return Counts{}, err
		}
		if found {
			return Counts{}, fmt.Errorf("this hub already holds a credential named %q; import into a hub without it", name)
		}
		sn.Owned = append(sn.Owned, name)
	}
	// Passwords go in first, then the database restore runs in one transaction. When it fails the new
	// passwords are deleted again; a deletion that fails is reported by name, because that entry stays in the
	// vault and blocks a retry (an existing name is never overwritten) until the operator removes it.
	// Ownership is recorded inside the database transaction with the accounts.
	if err := v.SetMany(a.AccountSecrets); err != nil {
		return Counts{}, err
	}
	n, err := st.Restore(sn)
	if err != nil {
		errs := []error{err}
		for name := range a.AccountSecrets {
			if derr := v.Delete(name); derr != nil {
				errs = append(errs, fmt.Errorf("credential %q was written and could not be removed: %w", name, derr))
			}
		}
		return Counts{}, errors.Join(errs...)
	}
	return Counts{Accounts: len(a.Accounts), Messages: n}, nil
}
