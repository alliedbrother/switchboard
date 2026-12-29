package config

import (
	"os"
	"path/filepath"
	"testing"
)

// Intent: a bad configuration stops the hub at start-up, never leaving an empty inbox (SCR-34 piece 1).

func write(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "hub.json")
	os.WriteFile(p, []byte(s), 0o600)
	return p
}

func TestLoadDefaultsAndStableAccountIdentity(t *testing.T) {
	c, err := Load(write(t, `{"data_dir":"/data","accounts":[{"name":"personal","addr":"imap.example.org:993","user":"sai@example.org","password_ref":"vault:imap-1"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8443" || c.VaultPath != "/data/secrets.enc" {
		t.Errorf("defaults: listen=%q vault=%q", c.Listen, c.VaultPath)
	}
	as := c.StoreAccounts()
	if len(as) != 1 || as[0].Security != "tls" || as[0].SecretName != "vault:imap-1" || as[0].Folders[0] != "INBOX" {
		t.Errorf("accounts = %+v", as)
	}
	// Renaming the label keeps the identity; a different login changes it.
	c2, _ := Load(write(t, `{"data_dir":"/data","accounts":[{"name":"work","addr":"imap.example.org:993","user":"sai@example.org","password_ref":"vault:x"},{"name":"personal","addr":"imap.example.org:993","user":"other@example.org","password_ref":"vault:y"}]}`))
	got := c2.StoreAccounts()
	if got[0].ID != as[0].ID || got[1].ID == as[0].ID {
		t.Errorf("ids: renamed=%s same login=%s, reused name with other login=%s", got[0].ID, as[0].ID, got[1].ID)
	}
}

func TestLoadRejectsBrokenConfigs(t *testing.T) {
	cases := map[string]string{
		"no data dir":      `{}`,
		"unknown key":      `{"data_dir":"/d","password":"oops"}`,
		"half tls":         `{"data_dir":"/d","tls_cert":"c.pem"}`,
		"bad public url":   `{"data_dir":"/d","public_url":"hub.example.net"}`,
		"duplicate name":   `{"data_dir":"/d","accounts":[{"name":"a","addr":"h:1","user":"u","password_ref":"vault:X"},{"name":"a","addr":"h:1","user":"v","password_ref":"vault:X"}]}`,
		"missing password": `{"data_dir":"/d","accounts":[{"name":"a","addr":"h:1","user":"u"}]}`,
	}
	for name, body := range cases {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// Intent (finding "hub-transport-defaults"): a declared account may use unencrypted IMAP only toward this
// machine, unless the operator says so in the config.
func TestDeclaredAccountsNeedEncryptedIMAPUnlessLoopbackOrAllowed(t *testing.T) {
	acct := func(addr, security string) string {
		return `"accounts":[{"name":"a","addr":"` + addr + `","security":"` + security + `","user":"u","password_ref":"vault:X"}]`
	}
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"remote cleartext":          {`{"data_dir":"/d",` + acct("mail.example.org:143", "none") + `}`, false},
		"remote cleartext, allowed": {`{"data_dir":"/d","allow_insecure_imap":true,` + acct("mail.example.org:143", "none") + `}`, true},
		"loopback cleartext":        {`{"data_dir":"/d",` + acct("127.0.0.1:143", "none") + `}`, true},
		"remote starttls":           {`{"data_dir":"/d",` + acct("mail.example.org:143", "starttls") + `}`, true},
		"remote tls by default":     {`{"data_dir":"/d","accounts":[{"name":"a","addr":"mail.example.org:993","user":"u","password_ref":"vault:X"}]}`, true},
		"unknown security":          {`{"data_dir":"/d",` + acct("mail.example.org:993", "ssl") + `}`, false},
	} {
		_, err := Load(write(t, tc.body))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, tc.ok)
		}
	}
}
