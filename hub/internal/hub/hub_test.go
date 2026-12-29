package hub_test

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/switchboard-app/switchboard/hub/internal/hub"
	"github.com/switchboard-app/switchboard/hub/internal/secret"
	"github.com/switchboard-app/switchboard/hub/internal/store"
	"github.com/switchboard-app/switchboard/hub/internal/testmail"
)

func newHub(t *testing.T) *hub.Hub {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := filepath.Join(dir, "master.key")
	if err := secret.GenerateMasterKey(key); err != nil {
		t.Fatal(err)
	}
	k, err := secret.LoadMasterKey(key)
	if err != nil {
		t.Fatal(err)
	}
	v, err := secret.OpenVault(filepath.Join(dir, "secrets.enc"), k)
	if err != nil {
		t.Fatal(err)
	}
	return &hub.Hub{Store: st, Vault: v, Resolver: secret.Resolver{Vault: v}}
}

// gate is a TCP front for the mail server that holds every new connection without answering while
// stalled is set, and forwards otherwise.
type gate struct {
	addr    string
	stalled atomic.Bool
}

func newGate(t *testing.T, target string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if g.stalled.Load() {
				t.Cleanup(func() { c.Close() })
				continue
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, c)
				io.Copy(c, up)
			}()
		}
	}()
	return g
}

// Intent (finding "account-removal-sync-race"): a sync that is still running when its account is removed
// and added again must not write into the replacement, and the removal must not delete the replacement's
// credential.
func TestStalledSyncAcrossRemoveAndReAddLeavesTheReplacementWhole(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	g := newGate(t, mail.Addr)
	req := hub.AddAccountRequest{Name: "mail", Addr: g.addr, Security: "none", User: testmail.User, Password: testmail.Password}
	first, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// From here a sync of the account hangs until its context ends.
	g.stalled.Store(true)
	stalled := first
	ctx, cancel := context.WithCancel(context.Background())
	syncDone := make(chan struct{})
	go func() { h.SyncAccount(ctx, stalled); close(syncDone) }()
	time.Sleep(200 * time.Millisecond)

	removed := make(chan error, 1)
	go func() { removed <- h.RemoveAccount(first.ID) }()
	select {
	case <-removed:
		t.Fatal("removal finished while a sync of the account was still running")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	<-syncDone
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("imap-" + first.ID); ok {
		t.Error("removed account's credential is still in the vault")
	}

	g.stalled.Store(false)
	again, err := h.AddAccount(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Work queued before the removal now arrives late, with the old account's address.
	if _, err := h.SyncAccount(context.Background(), stalled); err != nil {
		t.Fatalf("late sync of a replaced account: %v", err)
	}
	cur, ok, _ := h.Store.Account(again.ID)
	if !ok || cur.Addr != g.addr {
		t.Errorf("replacement was changed by the late sync: %+v", cur)
	}
	if pw, ok, _ := h.Vault.Get("imap-" + again.ID); !ok || pw != testmail.Password {
		t.Error("replacement lost its credential")
	}
	if convs, _ := h.Store.Conversations(again.ID, 50, 0); len(convs) == 0 {
		t.Error("replacement has no mail")
	}
}

// Intent (finding "account-removal-sync-race"): a late sync for an account that is gone does nothing.
func TestSyncOfARemovedAccountDoesNothing(t *testing.T) {
	h := newHub(t)
	mail := testmail.Start(t)
	mail.AppendFixtures()
	a, err := h.AddAccount(context.Background(), hub.AddAccountRequest{Name: "mail", Addr: mail.Addr, Security: "none", User: testmail.User, Password: testmail.Password})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount(a.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := h.SyncAccount(context.Background(), a); n != 0 || err != nil {
		t.Fatalf("sync of removed account = %d, %v", n, err)
	}
	if accts, _ := h.Store.Accounts(); len(accts) != 0 {
		t.Errorf("accounts after late sync: %+v", accts)
	}
	if _, pos, _ := h.Store.SyncPosition(a.ID, "INBOX"); pos != 0 {
		t.Error("a cursor was recreated for a removed account")
	}
}

// Intent (finding "seeded-account-lifecycle"): removing a config-declared account keeps it removed when
// the hub restarts with the same config, and leaves the operator's credential alone.
func TestRemovedSeededAccountStaysRemovedAcrossRestart(t *testing.T) {
	h := newHub(t)
	seeded := store.Account{ID: store.AccountID("127.0.0.1:1", "u"), Name: "seeded", Kind: "imap", Addr: "127.0.0.1:1", Security: "none", User: "u", Folders: []string{"INBOX"}, SecretName: "vault:ops-secret"}
	if err := h.Vault.Set("ops-secret", "pw"); err != nil {
		t.Fatal(err)
	}
	if err := h.Seed([]store.Account{seeded}); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAccount(seeded.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Vault.Get("ops-secret"); !ok {
		t.Error("removal deleted the operator's credential")
	}
	if err := h.Seed([]store.Account{seeded}); err != nil {
		t.Fatal(err)
	}
	if accts, _ := h.Store.Accounts(); len(accts) != 0 {
		t.Errorf("removed seeded account came back: %+v", accts)
	}
}
