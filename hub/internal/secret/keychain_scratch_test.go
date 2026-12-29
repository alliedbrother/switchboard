package secret

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Intent (review finding "mac-hub-keychain-scenario"): the macOS store works against the real `security` tool
// and OS storage. It runs only when SWITCHBOARD_SCRATCH_KEYCHAIN=1 and always against a scratch keychain file
// created under a scratch HOME in the test's own folder; the login keychain and the real search list are never
// named. Without the variable it is skipped, so automation never reaches a Keychain by accident.
func TestKeychainAgainstAScratchKeychain(t *testing.T) {
	if os.Getenv("SWITCHBOARD_SCRATCH_KEYCHAIN") != "1" {
		t.Skip("set SWITCHBOARD_SCRATCH_KEYCHAIN=1 on a Mac to run against a scratch keychain")
	}
	home := t.TempDir()
	t.Setenv("HOME", home) // the user search list lives under HOME, so the scratch tool sees its own
	file := filepath.Join(home, "scratch.keychain-db")
	run := func(args ...string) string {
		out, err := exec.Command("/usr/bin/security", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("security %s: %v\n%s", strings.Join(args[:1], " "), err, out)
		}
		return string(out)
	}
	run("create-keychain", "-p", "scratch-pass", file)
	t.Cleanup(func() { exec.Command("/usr/bin/security", "delete-keychain", file).Run() })
	run("unlock-keychain", "-p", "scratch-pass", file)
	run("set-keychain-settings", file) // no auto-lock, so the test never waits on a prompt

	open := func() *Keychain { k := NewKeychain("switchboard-hub.scratchtest"); k.File = file; return k }
	k := open()
	if _, ok, err := k.Get("imap-a1"); ok || err != nil {
		t.Fatalf("absent item: present=%v err=%v", ok, err)
	}
	if err := k.Set("imap-a1", "p@ss \"quoted\" ünï"); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := open().Get("imap-a1"); !ok || err != nil || v != "p@ss \"quoted\" ünï" {
		t.Fatalf("after reopen: %q present=%v err=%v", v, ok, err)
	}
	if err := k.SetMany(map[string]string{"imap-a1": "changed", "imap-b2": "second"}); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := open().Get("imap-a1"); v != "changed" {
		t.Errorf("batch did not update: %q", v)
	}
	if err := k.Delete("imap-a1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := open().Get("imap-a1"); ok {
		t.Error("deleted item still present")
	}
	if err := k.Delete("imap-a1"); err != nil {
		t.Errorf("deleting an absent item: %v", err)
	}
}
