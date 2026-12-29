package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Intent: a wrong credential reference is a start-up error, never an empty inbox (SCR-34 piece 1).

func write(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "hub.json")
	os.WriteFile(p, []byte(s), 0o600)
	return p
}

func TestLoadDefaultsAndAccounts(t *testing.T) {
	t.Setenv("SB_PW", "x")
	c, err := Load(write(t, `{"data_dir":"/data","accounts":[{"name":"personal","addr":"imap.example.org:993","user":"sai@example.org","password_ref":"env:SB_PW"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8443" {
		t.Errorf("listen default = %q", c.Listen)
	}
	as, err := c.IMAPAccounts()
	if err != nil || len(as) != 1 || as[0].Password != "x" {
		t.Errorf("accounts = %+v, %v", as, err)
	}
}

func TestLoadRejectsBrokenConfigs(t *testing.T) {
	cases := map[string]string{
		"no data dir":      `{}`,
		"unknown key":      `{"data_dir":"/d","password":"oops"}`,
		"half tls":         `{"data_dir":"/d","tls_cert":"c.pem"}`,
		"duplicate name":   `{"data_dir":"/d","accounts":[{"name":"a","addr":"h:1","user":"u","password_ref":"env:X"},{"name":"a","addr":"h:1","user":"u","password_ref":"env:X"}]}`,
		"missing password": `{"data_dir":"/d","accounts":[{"name":"a","addr":"h:1","user":"u"}]}`,
	}
	for name, body := range cases {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestUnresolvableSecretFailsStartup(t *testing.T) {
	c, err := Load(write(t, `{"data_dir":"/d","accounts":[{"name":"a","addr":"h:1","user":"u","password_ref":"file:/no/such/secret"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.IMAPAccounts(); err == nil || !strings.Contains(err.Error(), "account a") {
		t.Errorf("err = %v, want one naming account a", err)
	}
}
