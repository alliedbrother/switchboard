package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/hubapp"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

// Intent: an operator can create the vault key, pair a device with a QR code, remove a lost
// device and move the hub by export and import, all from the command line (SCR-34 plan, piece 1).

func setup(t *testing.T) (cfgPath string, dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := run("keygen", []string{"-out", filepath.Join(dir, "master.key")}); err != nil {
		t.Fatal(err)
	}
	c := map[string]any{"data_dir": filepath.Join(dir, "data"), "master_key_file": filepath.Join(dir, "master.key"), "public_url": "https://hub.example.net:8443"}
	b, _ := json.Marshal(c)
	cfgPath = filepath.Join(dir, "hub.json")
	os.WriteFile(cfgPath, b, 0o600)
	return
}

func TestPairWritesAQRCodeAndRevokeRemovesTheDevice(t *testing.T) {
	cfgPath, dir := setup(t)
	png := filepath.Join(dir, "pair.png")
	if err := run("pair", []string{"-config", cfgPath, "-qr", png}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(png)
	if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) || len(b) < 500 {
		t.Fatalf("QR file is not a PNG (%d bytes)", len(b))
	}

	c, _ := config.Load(cfgPath)
	app, err := hubapp.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := app.Store.NewPairingCode(time.Minute, time.Now())
	tok, _ := app.Store.Redeem(code, "Lost phone", time.Now())
	app.Close()

	if err := run("revoke", []string{"1", "-config", cfgPath}); err != nil {
		t.Fatal(err)
	}
	app, _ = hubapp.Open(c)
	defer app.Close()
	if app.Store.ValidToken(tok) {
		t.Error("revoked device's token still works")
	}
	if err := run("revoke", []string{"1", "-config", cfgPath}); err == nil {
		t.Error("revoking an already revoked device should say so")
	}
}

func TestExportThenImportOnANewHub(t *testing.T) {
	cfgA, _ := setup(t)
	cfgB, _ := setup(t)
	t.Setenv("SWITCHBOARD_EXPORT_PASSPHRASE", "a long passphrase")
	if err := run("secret", []string{"imap-x", "-config", cfgA}); err == nil {
		t.Error("an empty secret (stdin is empty in tests) must be refused")
	}
	file := filepath.Join(t.TempDir(), "hub.sbx")
	if err := run("export", []string{file, "-config", cfgA}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Errorf("export mode = %o", st.Mode().Perm())
	}
	if err := run("import", []string{file, "-config", cfgB}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWITCHBOARD_EXPORT_PASSPHRASE", "wrong passphrase")
	if err := run("import", []string{file, "-config", cfgB}); err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
		t.Errorf("wrong passphrase: %v", err)
	}
}

// Intent (finding "unusable-account-state"): a rejected mail login is reported by the command line as a
// failure naming the rejection, not as an empty mailbox; a correct login reads the mail.
func TestSyncReportsARejectedLoginAndReadsMailWithAGoodOne(t *testing.T) {
	srv := testmail.Start(t)
	srv.AppendFixtures()
	for _, tc := range []struct{ password, wantErr string }{{"wrong-password", "login rejected"}, {testmail.Password, ""}} {
		cfgPath, _ := setup(t)
		t.Setenv("TEST_IMAP_PASSWORD", tc.password)
		var c map[string]any
		b, _ := os.ReadFile(cfgPath)
		json.Unmarshal(b, &c)
		c["allow_plaintext_secrets"] = true
		c["accounts"] = []map[string]any{{"name": "personal", "addr": srv.Addr, "security": "none", "user": testmail.User, "password_ref": "env:TEST_IMAP_PASSWORD"}}
		b, _ = json.Marshal(c)
		os.WriteFile(cfgPath, b, 0o600)
		err := run("sync", []string{"-config", cfgPath})
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("good password: %v", err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("wrong password: err = %v, want it to contain %q", err, tc.wantErr)
		}
	}
}

// Intent (finding "seeded-account-lifecycle"): the secret command can create the credential a declared
// account is missing, so a hub that refuses to start for it can be repaired without editing the config.
func TestSecretCommandProvisionsTheCredentialADeclaredAccountIsMissing(t *testing.T) {
	cfgPath, _ := setup(t)
	var c map[string]any
	b, _ := os.ReadFile(cfgPath)
	json.Unmarshal(b, &c)
	c["accounts"] = []map[string]any{{"name": "personal", "addr": "127.0.0.1:1", "security": "none", "user": "u", "password_ref": "vault:imap-personal"}}
	b, _ = json.Marshal(c)
	os.WriteFile(cfgPath, b, 0o600)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if app, err := hubapp.Open(cfg); err == nil {
		app.Close()
		t.Fatal("hub started although the declared account has no credential")
	}
	stdin := os.Stdin
	r, w, _ := os.Pipe()
	w.WriteString("a-password\n")
	w.Close()
	os.Stdin = r
	defer func() { os.Stdin = stdin }()
	if err := run("secret", []string{"-config", cfgPath, "imap-personal"}); err != nil {
		t.Fatalf("secret: %v", err)
	}
	app, err := hubapp.Open(cfg)
	if err != nil {
		t.Fatalf("hub still refuses to start after the credential was created: %v", err)
	}
	app.Close()
}
