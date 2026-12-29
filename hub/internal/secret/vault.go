package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// Vault is an AES-256-GCM encrypted file of named secrets. The 32-byte master
// key lives in a separate file (a Docker secret, a systemd credential or a
// 0600 file), so the vault inside a backup or data volume is useless alone.
type Vault struct {
	path string
	key  []byte
	mu   sync.Mutex
}

// GenerateMasterKey writes a new random key file (mode 0600) and refuses to replace one.
func GenerateMasterKey(path string) error {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(hex.EncodeToString(k) + "\n")
	return err
}

// LoadMasterKey reads a key file; it must not be readable by group or others.
func LoadMasterKey(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("master key %s is accessible to others (mode %o); chmod 600", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != 32 {
		return nil, errors.New("master key must be 64 hex characters")
	}
	return k, nil
}

func OpenVault(path string, key []byte) (*Vault, error) {
	if len(key) != 32 {
		return nil, errors.New("vault key must be 32 bytes")
	}
	v := &Vault{path: path, key: key}
	if _, err := v.load(); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *Vault) load() (map[string]string, error) {
	b, err := os.ReadFile(v.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := Open(v.key, b)
	if err != nil {
		return nil, fmt.Errorf("vault %s: %w", v.path, err)
	}
	m := map[string]string{}
	return m, json.Unmarshal(plain, &m)
}

func (v *Vault) Get(name string) (string, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	m, err := v.load()
	if err != nil {
		return "", false, err
	}
	s, ok := m[name]
	return s, ok, nil
}

func (v *Vault) Set(name, value string) error {
	if name == "" || value == "" {
		return errors.New("secret name and value are required")
	}
	return v.update(func(m map[string]string) { m[name] = value })
}

// SetMany writes every entry in one atomic update: all of them are stored or none.
func (v *Vault) SetMany(entries map[string]string) error {
	return v.update(func(m map[string]string) {
		for k, val := range entries {
			m[k] = val
		}
	})
}

func (v *Vault) Delete(name string) error {
	return v.update(func(m map[string]string) { delete(m, name) })
}

func (v *Vault) update(f func(map[string]string)) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	// The CLI and a running hub are separate processes; without this lock one's read-modify-write
	// could overwrite the other's entry.
	lock, err := os.OpenFile(v.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	m, err := v.load()
	if err != nil {
		return err
	}
	f(m)
	plain, _ := json.Marshal(m)
	sealed, err := Seal(v.key, plain)
	if err != nil {
		return err
	}
	// Write then rename so a crash never leaves a half-written vault.
	tmp, err := os.CreateTemp(filepath.Dir(v.path), ".vault-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(sealed); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), v.path)
}

// Seal encrypts with AES-256-GCM; the random nonce is the output's prefix.
func Seal(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, nil), nil
}

func Open(key, sealed []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, errors.New("encrypted data is too short")
	}
	plain, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("cannot decrypt: wrong key or damaged data")
	}
	return plain, nil
}
