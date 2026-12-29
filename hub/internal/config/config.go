// Package config loads the hub's JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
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
	Listen       string          `json:"listen"`
	DataDir      string          `json:"data_dir"`
	TLSCert      string          `json:"tls_cert"`
	TLSKey       string          `json:"tls_key"`
	SyncInterval string          `json:"sync_interval"`
	Accounts     []AccountConfig `json:"accounts"`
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
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, fmt.Errorf("config: tls_cert and tls_key go together")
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

// IMAPAccounts resolves every password reference; it fails at start-up, so a
// wrong credential file is an error and never an empty inbox.
func (c *Config) IMAPAccounts() ([]imapsync.Account, error) {
	var out []imapsync.Account
	for _, a := range c.Accounts {
		pw, err := secret.Resolve(a.PasswordRef)
		if err != nil {
			return nil, fmt.Errorf("account %s: %w", a.Name, err)
		}
		out = append(out, imapsync.Account{Name: a.Name, Addr: a.Addr, Security: a.Security, User: a.User, Password: pw, Folders: a.Folders})
	}
	return out, nil
}
