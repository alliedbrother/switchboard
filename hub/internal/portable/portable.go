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

func Export(st *store.Store, v *secret.Vault, pass string) ([]byte, error) {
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

func Import(data []byte, pass string, st *store.Store, v *secret.Vault) (Counts, error) {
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
	for _, ac := range a.Accounts {
		name, ok := strings.CutPrefix(ac.SecretName, "vault:")
		if !ok {
			return Counts{}, fmt.Errorf("account %q keeps its password outside the vault; this export cannot restore it", ac.Name)
		}
		if _, ok := a.AccountSecrets[name]; !ok {
			return Counts{}, fmt.Errorf("the export has no password for account %q", ac.Name)
		}
		sn.Accounts = append(sn.Accounts, store.Account{ID: ac.ID, Name: ac.Name, Kind: ac.Kind, Addr: ac.Addr, Security: ac.Security,
			User: ac.User, Folders: ac.Folders, SecretName: ac.SecretName})
	}
	for _, m := range a.Messages {
		if !hasAccount(sn.Accounts, m.Account) {
			return Counts{}, fmt.Errorf("the export holds mail for an account it does not list")
		}
	}
	// Passwords go in as one atomic write first; if the database step then fails they are put back, so a
	// failed import leaves the hub as it was.
	previous := map[string]*string{}
	for name := range a.AccountSecrets {
		old, found, err := v.Get(name)
		if err != nil {
			return Counts{}, err
		}
		if found {
			previous[name] = &old
		} else {
			previous[name] = nil
		}
	}
	if err := v.SetMany(a.AccountSecrets); err != nil {
		return Counts{}, err
	}
	n, err := st.Restore(sn)
	if err != nil {
		for name, old := range previous {
			if old == nil {
				v.Delete(name)
			} else {
				v.Set(name, *old)
			}
		}
		return Counts{}, err
	}
	return Counts{Accounts: len(a.Accounts), Messages: n}, nil
}

func hasAccount(as []store.Account, id string) bool {
	for _, a := range as {
		if a.ID == id {
			return true
		}
	}
	return false
}
