package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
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

func selfSignedCert(t *testing.T, dir string) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "hub"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	certPath, keyPath = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return
}

// Intent (finding "hub-transport-defaults"): a hub configured with tls_cert and tls_key serves its API over
// HTTPS, so a private-network or Tailscale address can be reached without plain HTTP.
func TestServeAnswersOverHTTPSWhenACertificateIsConfigured(t *testing.T) {
	cfgPath, dir := setup(t)
	crt, key, pool := selfSignedCert(t, dir)
	var c map[string]any
	b, _ := os.ReadFile(cfgPath)
	json.Unmarshal(b, &c)
	c["tls_cert"], c["tls_key"] = crt, key
	b, _ = json.Marshal(c)
	os.WriteFile(cfgPath, b, 0o600)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	app, err := hubapp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveOn(ctx, app, ln) }()
	defer func() { cancel(); <-done }()

	https := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}, Timeout: 5 * time.Second}
	resp, err := https.Get("https://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("https: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status %d", resp.StatusCode)
	}
	if resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + ln.Addr().String() + "/healthz"); err == nil && resp.StatusCode == 200 {
		t.Error("plain HTTP is answered on the TLS listener")
	}
}

// Intent (finding "hub-transport-defaults"): the pairing address a hub prints without a public_url is the
// one its listener actually answers on, and an address that cannot be known is refused instead of guessed.
func TestPairingAddressFollowsTheRealTransport(t *testing.T) {
	cfgPath, dir := setup(t)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	app, err := hubapp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen, cfg.PublicURL = ln.Addr().String(), ""
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveOn(ctx, app, ln) }()
	defer func() { cancel(); <-done }()

	u, err := hubapp.PairingURL(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "http://") {
		t.Fatalf("plain loopback listener got %q", u)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(u + "/healthz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("the printed address %q does not reach the listener: %v", u, err)
	}
	resp.Body.Close()

	crt, key, _ := selfSignedCert(t, dir)
	cfg.TLSCert, cfg.TLSKey = crt, key
	if u, _ := hubapp.PairingURL(cfg); u != "https://"+cfg.Listen {
		t.Errorf("TLS listener got %q", u)
	}
	cfg.PublicURL = "https://hub.example.net"
	if u, _ := hubapp.PairingURL(cfg); u != "https://hub.example.net" {
		t.Errorf("public_url not used: %q", u)
	}
	for _, listen := range []string{"0.0.0.0:8443", ":8443", "192.168.1.5:8443"} {
		cfg.PublicURL, cfg.Listen = "", listen
		if u, err := hubapp.PairingURL(cfg); err == nil {
			t.Errorf("listen %q without public_url gave %q, want an error asking for public_url", listen, u)
		}
	}
}
