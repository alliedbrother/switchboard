// Command testhub runs a disposable hub beside a disposable IMAP server holding
// the fixture mail, for the Mac app's screen journey. It prints one JSON line
// with the addresses, a pairing code and a QR picture of the pairing link, then runs until its stdin closes.
// It touches no real account, keychain or network beyond loopback.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/hubapp"
	"github.com/switchboard-app/switchboard/hub/internal/mailsim"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "testhub:", err)
		os.Exit(1)
	}
}

func run() error {
	dir, err := os.MkdirTemp("", "testhub-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	mail, err := mailsim.Start()
	if err != nil {
		return err
	}
	defer mail.Close()
	if err := mail.AppendFixtures(); err != nil {
		return err
	}
	key := filepath.Join(dir, "master.key")
	if err := secret.GenerateMasterKey(key); err != nil {
		return err
	}
	app, err := hubapp.Open(&config.Config{DataDir: dir, MasterKeyFile: key, VaultPath: filepath.Join(dir, "secrets.enc")})
	if err != nil {
		return err
	}
	defer app.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())
	code, err := app.Store.NewPairingCode(10*time.Minute, time.Now())
	if err != nil {
		return err
	}
	hubURL := "http://" + ln.Addr().String()
	qr := filepath.Join(dir, "pairing.png")
	link := "switchboard://pair?hub=" + url.QueryEscape(hubURL) + "&code=" + code
	if err := qrcode.WriteFile(link, qrcode.Medium, 512, qr); err != nil {
		return err
	}
	json.NewEncoder(os.Stdout).Encode(map[string]string{
		"hub_url": hubURL, "pairing_code": code, "pairing_link": link, "pairing_qr_png": qr,
		"imap_addr": mail.Addr, "imap_user": mailsim.User, "imap_password": mailsim.Password,
	})
	io.Copy(io.Discard, os.Stdin)
	return nil
}
