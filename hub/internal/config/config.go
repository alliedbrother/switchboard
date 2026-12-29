// Package config loads the hub's JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type AccountConfig struct {
	Name        string   `json:"name"`
	Addr        string   `json:"addr"`
	Security    string   `json:"security"`
	User        string   `json:"user"`
	PasswordRef string   `json:"password_ref"`
	Folders     []string `json:"folders"`
}

type Config struct {
	Listen        string `json:"listen"`
	PublicURL     string `json:"public_url"` // address devices use; goes into pairing links
	DataDir       string `json:"data_dir"`
	TLSCert       string `json:"tls_cert"`
	TLSKey        string `json:"tls_key"`
	MasterKeyFile string `json:"master_key_file"`
	VaultPath     string `json:"vault_path"`
	// SecretBackend is "file" (encrypted vault, needs master_key_file) or "keychain" (macOS login keychain).
	// Empty means the file vault when master_key_file is set, else the keychain on macOS.
	SecretBackend string `json:"secret_backend"`
	// AllowPlaintextSecrets lets env: and file: references hold passwords. For disposable tests and demos only.
	AllowPlaintextSecrets bool `json:"allow_plaintext_secrets"`
	// AllowInsecureIMAP lets a declared account use security "none" toward a server that is not on this machine.
	// For disposable test servers on a private container network only.
	AllowInsecureIMAP bool            `json:"allow_insecure_imap"`
	SyncInterval      string          `json:"sync_interval"`
	Accounts          []AccountConfig `json:"accounts"`
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8443"
	}
	if c.DataDir == "" {
		return nil, fmt.Errorf("config: data_dir is required")
	}
	if c.VaultPath == "" {
		c.VaultPath = filepath.Join(c.DataDir, "secrets.enc")
	}
	switch c.SecretBackend {
	case "", "file", "keychain":
	default:
		return nil, fmt.Errorf("config: secret_backend must be file or keychain")
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, fmt.Errorf("config: tls_cert and tls_key go together")
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("config: public_url must be an http(s) address")
		}
	}
	seen := map[string]bool{}
	for _, a := range c.Accounts {
		if a.Name == "" || a.Addr == "" || a.User == "" || a.PasswordRef == "" {
			return nil, fmt.Errorf("config: account needs name, addr, user and password_ref")
		}
		if seen[a.Name] {
			return nil, fmt.Errorf("config: duplicate account name %q", a.Name)
		}
		seen[a.Name] = true
		switch a.Security {
		case "", "tls", "starttls":
		case "none":
			host, _, err := net.SplitHostPort(a.Addr)
			ip := net.ParseIP(host)
			if err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
				if !c.AllowInsecureIMAP {
					return nil, fmt.Errorf("config: account %q uses unencrypted IMAP to a server that is not on this machine; use tls or starttls", a.Name)
				}
			}
		default:
			return nil, fmt.Errorf("config: account %q: security must be tls, starttls or none", a.Name)
		}
	}
	return &c, nil
}

func (c *Config) Interval() time.Duration {
	d, err := time.ParseDuration(c.SyncInterval)
	if err != nil || d < 10*time.Second {
		return time.Minute
	}
	return d
}

// StoreAccounts converts the declared accounts; the stable id comes from server and login.
func (c *Config) StoreAccounts() []store.Account {
	var out []store.Account
	for _, a := range c.Accounts {
		sec := a.Security
		if sec == "" {
			sec = "tls"
		}
		f := a.Folders
		if len(f) == 0 {
			f = []string{"INBOX"}
		}
		out = append(out, store.Account{ID: store.AccountID(a.Addr, a.User), Name: a.Name, Kind: "imap", Addr: a.Addr,
			Security: sec, User: a.User, Folders: f, SecretName: a.PasswordRef})
	}
	return out
}
