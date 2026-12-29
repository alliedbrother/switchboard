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

type Counts struct{ Accounts, Messages int }

func Export(st *store.Store, v *secret.Vault, pass string) ([]byte, error) {
	if len(pass) < 8 {
		return nil, errors.New("passphrase must be at least 8 characters")
	}
	a := archive{Version: 1, AccountSecrets: map[string]string{}}
	var err error
	accts, err := st.Accounts()
	if err != nil {
		return nil, err
	}
	for _, x := range accts {
		a.Accounts = append(a.Accounts, account{x.ID, x.Name, x.Kind, x.Addr, x.Security, x.User, x.Folders, x.SecretName})
	}
	for _, ac := range a.Accounts {
		name, ok := strings.CutPrefix(ac.SecretName, "vault:")
		if !ok {
			continue
		}
		if v == nil {
			return nil, errors.New("accounts use the vault but no vault is open")
		}
		val, found, err := v.Get(name)
		if err != nil {
			return nil, err
		}
		if found {
			a.AccountSecrets[name] = val
		}
	}
	if a.Messages, err = st.AllMessages(); err != nil {
		return nil, err
	}
	if a.SyncState, err = st.SyncStates(); err != nil {
		return nil, err
	}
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
	if len(a.AccountSecrets) > 0 && v == nil {
		return Counts{}, errors.New("the export holds account passwords; configure master_key_file on this hub first")
	}
	for name, val := range a.AccountSecrets {
		if err := v.Set(name, val); err != nil {
			return Counts{}, err
		}
	}
	for _, ac := range a.Accounts {
		if err := st.UpsertAccount(store.Account{ID: ac.ID, Name: ac.Name, Kind: ac.Kind, Addr: ac.Addr, Security: ac.Security,
			User: ac.User, Folders: ac.Folders, SecretName: ac.SecretName}); err != nil {
			return Counts{}, err
		}
	}
	n := 0
	for _, m := range a.Messages {
		ok, err := st.AddMessage(m)
		if err != nil {
			return Counts{}, err
		}
		if ok {
			n++
		}
	}
	for _, s := range a.SyncState {
		if err := st.SetSyncPosition(s.Account, s.Folder, s.UIDValidity, s.LastUID); err != nil {
			return Counts{}, err
		}
	}
	return Counts{Accounts: len(a.Accounts), Messages: n}, nil
}
