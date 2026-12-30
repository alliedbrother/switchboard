package secret

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Intent (review finding "mac-hub-keychain-scenario"): the macOS store works against the real `security` tool
// and OS storage. It runs only when SWITCHBOARD_SCRATCH_KEYCHAIN=1 and only against a scratch keychain file in
// the test's own folder. The guarantee comes from the runner below, not from HOME: it allows only the exact
// item-command shapes the store uses, each ending in the scratch file as its single target, and refuses
// anything else before a process starts. The file is created with SecKeychainCreate, which does not register
// it in the user's keychain search list as `security create-keychain` does, and removed with os.Remove, since
// `security delete-keychain` edits that list. The check calls no search-list command and reads nothing from
// that list. Real denied access stays covered by the stand-in tool tests.
func TestKeychainAgainstAScratchKeychain(t *testing.T) {
	if os.Getenv("SWITCHBOARD_SCRATCH_KEYCHAIN") != "1" {
		t.Skip("set SWITCHBOARD_SCRATCH_KEYCHAIN=1 on a Mac to run against a scratch keychain")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, "scratch.keychain-db")

	pinned := func(stdin string, args []string) bool { return scratchShape(file, stdin, args) }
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
	if out, err := exec.Command("python3", "-I", "-c", createScratchKeychain, file).CombinedOutput(); err != nil {
		t.Fatalf("creating the scratch keychain file: %v: %s", err, out)
	}
	t.Cleanup(func() {
		// security delete-keychain also edits the user's keychain search list, so the file is removed directly.
		os.Remove(file)
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("scratch keychain was not removed: %v", err)
		}
	})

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

var (
	itemName   = `[A-Za-z0-9._-]{1,128}`
	readShape  = regexp.MustCompile(`^find-generic-password -s ` + itemName + ` -a ` + itemName + ` -w (\S+)$`)
	delShape   = regexp.MustCompile(`^delete-generic-password -s ` + itemName + ` -a ` + itemName + ` (\S+)$`)
	writeShape = regexp.MustCompile(`^add-generic-password -U -s "` + itemName + `" -a "` + itemName + `" -w "[0-9a-f]*" "([^"\s]+)"$`)
)

// createScratchKeychain makes one keychain file at argv[1] through the Security framework. Unlike the
// create-keychain command it does not add the file to the user's search list.
const createScratchKeychain = `
import ctypes, sys
sec = ctypes.CDLL("/System/Library/Frameworks/Security.framework/Security")
sec.SecKeychainCreate.argtypes = [ctypes.c_char_p, ctypes.c_uint32, ctypes.c_char_p, ctypes.c_bool, ctypes.c_void_p, ctypes.POINTER(ctypes.c_void_p)]
kc = ctypes.c_void_p()
pw = b"scratch-pass"
sys.exit(1 if sec.SecKeychainCreate(sys.argv[1].encode(), len(pw), pw, False, None, ctypes.byref(kc)) else 0)
`

// scratchShape allows exactly: one read, one delete,
// and one interactive write, every one naming only the scratch file as its keychain.
func scratchShape(file, stdin string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "-i" {
		lines := strings.Split(strings.TrimSuffix(stdin, "\n"), "\n")
		m := writeShape.FindStringSubmatch(lines[0])
		return len(args) == 1 && len(lines) == 1 && m != nil && m[1] == file
	}
	if stdin != "" {
		return false
	}
	switch args[0] {
	case "find-generic-password":
		m := readShape.FindStringSubmatch(strings.Join(args, " "))
		return len(args) == 7 && m != nil && m[1] == file
	case "delete-generic-password":
		m := delShape.FindStringSubmatch(strings.Join(args, " "))
		return len(args) == 6 && m != nil && m[1] == file
	}
	return false
}

// Intent (review finding "scratch-keychain-execution-boundary"): the runner's allowlist accepts only the
// shapes the scratch check needs and rejects every other command or second target, so a regression cannot
// send an operation to a keychain other than the scratch file. It needs no keychain: it runs on every change.
func TestScratchRunnerAllowsOnlyTheScratchShapes(t *testing.T) {
	f := "/scratch/s.keychain-db"
	ok := []struct {
		stdin string
		args  []string
	}{
		{"", []string{"find-generic-password", "-s", "svc.x", "-a", "imap-a1", "-w", f}},
		{"", []string{"delete-generic-password", "-s", "svc.x", "-a", "imap-a1", f}},
		{`add-generic-password -U -s "svc.x" -a "imap-a1" -w "00ff" "` + f + `"` + "\n", []string{"-i"}},
	}
	for _, c := range ok {
		if !scratchShape(f, c.stdin, c.args) {
			t.Errorf("rejected an allowed shape %v %q", c.args, c.stdin)
		}
	}
	bad := []struct {
		stdin string
		args  []string
	}{
		{"", []string{"find-generic-password", "-s", "svc", "-a", "n", "-w"}},                       // no file: search list
		{"", []string{"find-generic-password", "-s", "svc", "-a", "n", "-w", "/other.keychain", f}}, // second keychain
		{"", []string{"find-generic-password", "-D", "x", "-s", "svc", "-a", "n", "-w", f}},         // extra option
		{"", []string{"find-generic-password", "-s", "svc", "-a", "n", "-w", "/other.keychain"}},    // another file
		{"", []string{"list-keychains", "-d", "user", "-s", f}},                                     // changes the search list
		{"", []string{"default-keychain", "-s", f}},                                                 // changes the default
		{"", []string{"delete-keychain", f}},                                                        // edits the search list
		{"", []string{"create-keychain", "-p", "pw", f}},                                            // registers with the search list
		{"", []string{"unlock-keychain", "-p", "pw", f}},
		{"", []string{"create-keychain", "-p", "pw", "/other.keychain"}},                                       // another file
		{`add-generic-password -U -s "svc" -a "n" -w "00" ` + "\n", []string{"-i"}},                            // no file
		{`add-generic-password -U -s "svc" -a "n" -w "00" "` + f + `"` + "\nlist-keychains\n", []string{"-i"}}, // second line
		{`add-generic-password -U -s "svc" -a "n" -w "00" "/other" "` + f + `"` + "\n", []string{"-i"}},        // extra operand
		{`delete-keychain ` + "\n", []string{"-i"}},
		{"", nil},
	}
	for _, c := range bad {
		if scratchShape(f, c.stdin, c.args) {
			t.Errorf("accepted a shape outside the allowlist: %v %q", c.args, c.stdin)
		}
	}
}
