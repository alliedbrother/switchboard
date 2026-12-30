package secret

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Intent (review finding "mac-hub-keychain-scenario"): the macOS store works against the real `security` tool
// and OS storage. It runs only when SWITCHBOARD_SCRATCH_KEYCHAIN=1 and only against a scratch keychain file in
// the test's own folder. The guarantee comes from the runner below, not from HOME: it refuses, before any
// process starts, a `security` call that does not name the scratch file, so a regression that drops the file
// target fails the test instead of reaching the login keychain. Real denied access stays covered by the
// stand-in tool tests; this check does not touch the normal search-list path.
func TestKeychainAgainstAScratchKeychain(t *testing.T) {
	if os.Getenv("SWITCHBOARD_SCRATCH_KEYCHAIN") != "1" {
		t.Skip("set SWITCHBOARD_SCRATCH_KEYCHAIN=1 on a Mac to run against a scratch keychain")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, "scratch.keychain-db")

	pinned := func(stdin string, args []string) bool {
		if len(args) > 0 && args[0] == "-i" {
			// Every command line of the batch must end with the scratch file, not merely mention it.
			lines := strings.Split(strings.TrimSpace(stdin), "\n")
			for _, l := range lines {
				if !strings.HasSuffix(l, ` "`+file+`"`) {
					return false
				}
			}
			return len(lines) > 0 && lines[0] != ""
		}
		return len(args) > 0 && args[len(args)-1] == file
	}
	run := func(stdin string, args ...string) (string, int, error) {
		if !pinned(stdin, args) {
			t.Errorf("refused an unpinned security call: %v", args[:1])
			return "", 1, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, securityTool, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode(), nil
		}
		return string(out), 0, err
	}
	setup := func(args ...string) {
		if _, exit, err := run("", args...); err != nil || exit != 0 {
			t.Fatalf("security %s: exit %d err %v", args[0], exit, err)
		}
	}
	setup("create-keychain", "-p", "scratch-pass", file)
	t.Cleanup(func() {
		run("", "delete-keychain", file)
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("scratch keychain was not removed: %v", err)
		}
	})
	setup("unlock-keychain", "-p", "scratch-pass", file)
	setup("set-keychain-settings", file) // no auto-lock, so the test never waits on a prompt

	open := func() *Keychain {
		return &Keychain{Service: "switchboard-hub.scratchtest", Run: run, File: file}
	}
	get := func(name string) (string, bool) {
		t.Helper()
		v, ok, err := open().Get(name)
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		return v, ok
	}
	k := open()
	if _, ok := get("imap-a1"); ok {
		t.Fatal("item present before it was written")
	}
	if err := k.Set("imap-a1", "p@ss \"quoted\" ünï"); err != nil {
		t.Fatal(err)
	}
	if v, ok := get("imap-a1"); !ok || v != "p@ss \"quoted\" ünï" {
		t.Fatalf("after reopen: %q present=%v", v, ok)
	}
	if err := k.SetMany(map[string]string{"imap-a1": "changed", "imap-b2": "second"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"imap-a1": "changed", "imap-b2": "second"} {
		if v, ok := get(name); !ok || v != want {
			t.Errorf("batch entry %s = %q present=%v, want %q", name, v, ok, want)
		}
	}
	for _, name := range []string{"imap-a1", "imap-b2"} {
		if err := k.Delete(name); err != nil {
			t.Fatal(err)
		}
		if _, ok := get(name); ok {
			t.Errorf("deleted item %s still present", name)
		}
	}
	if err := k.Delete("imap-a1"); err != nil {
		t.Errorf("deleting an absent item: %v", err)
	}
}
