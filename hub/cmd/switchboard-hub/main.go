// Command switchboard-hub runs the Switchboard hub: it syncs mail into SQLite
// and serves the inbox over HTTP.
//
//	switchboard-hub serve -config hub.json
//	switchboard-hub pair  -config hub.json   # prints a one-time pairing code
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/api"
	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/imapsync"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: switchboard-hub serve|pair -config hub.json")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	cfgPath := fs.String("config", "hub.json", "path to the hub configuration")
	fs.Parse(os.Args[2:])
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	switch os.Args[1] {
	case "serve":
		err = serve(cfg)
	case "pair":
		err = pair(cfg)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func adminToken(dir string) (string, error) {
	p := filepath.Join(dir, "admin-token")
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	t := hex.EncodeToString(raw)
	return t, os.WriteFile(p, []byte(t+"\n"), 0o600)
}

func pair(cfg *config.Config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	code, err := st.NewPairingCode(10*time.Minute, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("Pairing code (valid 10 minutes, single use): %s\n", code)
	return nil
}

func serve(cfg *config.Config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	accounts, err := cfg.IMAPAccounts()
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	admin, err := adminToken(cfg.DataDir)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var syncMu sync.Mutex
	syncAll := func() error {
		syncMu.Lock()
		defer syncMu.Unlock()
		var first error
		for _, a := range accounts {
			n, err := imapsync.Sync(ctx, a, st)
			if err != nil {
				log.Printf("sync %s: %v", a.Name, err)
				if first == nil {
					first = fmt.Errorf("%s: %w", a.Name, err)
				}
				continue
			}
			log.Printf("sync %s: %d new messages", a.Name, n)
		}
		return first
	}
	go func() {
		syncAll()
		t := time.NewTicker(cfg.Interval())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				syncAll()
			}
		}
	}()

	srv := &http.Server{Addr: cfg.Listen, ReadHeaderTimeout: 10 * time.Second,
		Handler: (&api.Server{Store: st, AdminToken: admin, OnSync: syncAll}).Handler()}
	go func() {
		<-ctx.Done()
		sc, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		srv.Shutdown(sc)
	}()
	log.Printf("hub listening on %s", cfg.Listen)
	if cfg.TLSCert != "" {
		err = srv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
	} else {
		log.Printf("warning: no TLS configured; serve only over a private network or a TLS proxy")
		err = srv.ListenAndServe()
	}
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
