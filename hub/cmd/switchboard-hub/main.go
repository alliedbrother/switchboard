// Command switchboard-hub runs the Switchboard hub: it syncs mail into SQLite
// and serves the inbox over HTTP.
//
//	switchboard-hub keygen -out master.key            create the vault's master key
//	switchboard-hub serve  -config hub.json
//	switchboard-hub pair   -config hub.json [-qr pair.png]   print a one-time pairing link and QR code
//	switchboard-hub secret -config hub.json NAME      store a secret (read from stdin) in the vault
//	switchboard-hub sync   -config hub.json           read mail once; exits non-zero if any account fails
//	switchboard-hub devices|revoke ID -config hub.json
//	switchboard-hub export|import FILE -config hub.json   passphrase from SWITCHBOARD_EXPORT_PASSPHRASE
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/config"
	"github.com/switchboard-app/switchboard/hub/internal/hubapp"
	"github.com/switchboard-app/switchboard/hub/internal/portable"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: switchboard-hub keygen|serve|pair|sync|secret|devices|revoke|export|import ...")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		log.Fatal(err)
	}
}

func run(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", "hub.json", "path to the hub configuration")
	out := fs.String("out", "", "keygen: key file to create")
	qr := fs.String("qr", "", "pair: also write the QR code as a PNG")
	// Flags may follow the positional argument, as in `secret NAME -config x`.
	var pos []string
	for len(args) > 0 {
		fs.Parse(args)
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	if cmd == "keygen" {
		if *out == "" {
			return fmt.Errorf("keygen needs -out FILE")
		}
		return secret.GenerateMasterKey(*out)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	app, err := hubapp.OpenWith(cfg, cmd == "secret")
	if err != nil {
		return err
	}
	defer app.Close()

	switch cmd {
	case "serve":
		return serve(app)
	case "pair":
		return pair(app, *qr)
	case "sync":
		return app.Hub.SyncAll(context.Background())
	case "secret":
		if len(pos) != 1 {
			return fmt.Errorf("secret needs NAME; the value is read from stdin")
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		// The same lock as sync, add, remove, export and import: a credential never changes under them.
		unlock, err := app.Hub.Lock()
		if err != nil {
			return err
		}
		defer unlock()
		return app.Vault.Set(pos[0], strings.TrimRight(string(b), "\r\n"))
	case "devices":
		ds, err := app.Store.Devices()
		for _, d := range ds {
			state := "active"
			if d.Revoked {
				state = "revoked"
			}
			fmt.Printf("%d\t%s\t%s\t%s\n", d.ID, d.Name, d.CreatedAt.Format(time.RFC3339), state)
		}
		return err
	case "revoke":
		if len(pos) != 1 {
			return fmt.Errorf("revoke needs a device ID (see: devices)")
		}
		id, err := strconv.ParseInt(pos[0], 10, 64)
		if err != nil {
			return err
		}
		ok, err := app.Store.RevokeDevice(id)
		if err == nil && !ok {
			err = fmt.Errorf("no active device %d", id)
		}
		return err
	case "export", "import":
		if len(pos) != 1 {
			return fmt.Errorf("%s needs a FILE", cmd)
		}
		pass := os.Getenv("SWITCHBOARD_EXPORT_PASSPHRASE")
		// A running hub's sync, add and removal hold the same lock, so the archive and the restore see
		// one state.
		unlock, err := app.Hub.Lock()
		if err != nil {
			return err
		}
		defer unlock()
		if cmd == "export" {
			data, err := portable.Export(app.Store, app.Vault, pass)
			if err != nil {
				return err
			}
			return os.WriteFile(pos[0], data, 0o600)
		}
		data, err := os.ReadFile(pos[0])
		if err != nil {
			return err
		}
		c, err := portable.Import(data, pass, app.Store, app.Vault)
		if err == nil {
			fmt.Printf("imported %d accounts and %d messages\n", c.Accounts, c.Messages)
		}
		return err
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func pair(app *hubapp.App, qrPath string) error {
	code, err := app.Store.NewPairingCode(10*time.Minute, time.Now())
	if err != nil {
		return err
	}
	hubURL, err := hubapp.PairingURL(app.Cfg)
	if err != nil {
		return err
	}
	link := hubapp.PairingLink(hubURL, code)
	q, err := hubapp.PairingQR(link)
	if err != nil {
		return err
	}
	fmt.Println(q.ToSmallString(false))
	fmt.Printf("Pairing link (valid 10 minutes, single use):\n%s\n", link)
	if qrPath != "" {
		return q.WriteFile(512, qrPath)
	}
	return nil
}

func serve(app *hubapp.App) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", app.Cfg.Listen)
	if err != nil {
		return err
	}
	return serveOn(ctx, app, ln)
}

// serveOn serves the API on ln over HTTPS when the config names a certificate, plain HTTP otherwise.
func serveOn(ctx context.Context, app *hubapp.App, ln net.Listener) error {
	go app.SyncLoop(ctx)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: app.Handler()}
	go func() {
		<-ctx.Done()
		sc, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		srv.Shutdown(sc)
	}()
	log.Printf("hub listening on %s", ln.Addr())
	var err error
	if app.Cfg.TLSCert != "" {
		err = srv.ServeTLS(ln, app.Cfg.TLSCert, app.Cfg.TLSKey)
	} else {
		log.Printf("warning: no TLS configured; serve only on loopback, or behind a TLS proxy")
		err = srv.Serve(ln)
	}
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
