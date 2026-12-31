package secret

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSecurity stands in for /usr/bin/security with an in-memory keychain and records every argument
// list it was given.
type fakeSecurity struct {
	items    map[string]string
	args     [][]string
	fail     map[string]int // command -> exit status
	failItem string         // an add for this item name fails
}

func (f *fakeSecurity) run(stdin string, args ...string) (string, int, error) {
	f.args = append(f.args, args)
	if f.items == nil {
		f.items = map[string]string{}
	}
	cmd, rest := args[0], args[1:]
	if cmd == "-i" {
		fields := strings.Fields(stdin)
		cmd, rest = fields[0], fields[1:]
	}
	if cmd == "add-generic-password" && f.failItem != "" && strings.Contains(stdin, `"`+f.failItem+`"`) {
		return "", 36, nil
	}
	if st := f.fail[cmd]; st != 0 {
		return "", st, nil
	}
	opt := func(flag string) string {
		for i, a := range rest {
			if a == flag && i+1 < len(rest) {
				return strings.Trim(rest[i+1], `"`)
			}
		}
		return ""
	}
	key := opt("-s") + "/" + opt("-a")
	switch cmd {
	case "add-generic-password":
		f.items[key] = opt("-w")
	case "find-generic-password":
		v, ok := f.items[key]
		if !ok {
			return "", exitNotFound, nil
		}
		return v + "\n", 0, nil
	case "delete-generic-password":
		if _, ok := f.items[key]; !ok {
			return "", exitNotFound, nil
		}
		delete(f.items, key)
	}
	return "", 0, nil
}

// Intent (finding "mac-hub-credential-backend"): on a Mac the hub keeps credentials in the Keychain; a
// secret is stored, read back, replaced and deleted, and a missing one reads as absent.
func TestKeychainStoresReadsReplacesAndDeletes(t *testing.T) {
	f := &fakeSecurity{}
	k := &Keychain{Service: "switchboard-hub", Run: f.run}
	if _, ok, err := k.Get("imap-abc"); ok || err != nil {
		t.Fatalf("missing item: ok=%v err=%v", ok, err)
	}
	const pw = `S3CR3T"a b\$'x'`
	if err := k.Set("imap-abc", pw); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := k.Get("imap-abc"); got != pw || !ok || err != nil {
		t.Fatalf("read back %q ok=%v err=%v", got, ok, err)
	}
	k.Set("imap-abc", "second")
	if got, _, _ := k.Get("imap-abc"); got != "second" {
		t.Errorf("replace: %q", got)
	}
	if err := k.Delete("imap-abc"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := k.Get("imap-abc"); ok {
		t.Error("still there after delete")
	}
	if err := k.Delete("imap-abc"); err != nil {
		t.Errorf("deleting an absent item: %v", err)
	}
	for _, a := range f.args {
		if line := strings.Join(a, " "); strings.Contains(line, "S3CR3T") || strings.Contains(line, "second") {
			t.Errorf("a secret value reached the command line: %v", a)
		}
	}
}

func TestKeychainReportsFailuresAndRejectsOddNames(t *testing.T) {
	f := &fakeSecurity{fail: map[string]int{"add-generic-password": 36, "find-generic-password": 51, "delete-generic-password": 51}}
	k := &Keychain{Service: "switchboard-hub", Run: f.run}
	if err := k.Set("x", "v"); err == nil {
		t.Error("failed store reported success")
	}
	if _, _, err := k.Get("x"); err == nil {
		t.Error("failed read reported as absent")
	}
	if err := k.Delete("x"); err == nil {
		t.Error("failed delete reported success")
	}
	for _, bad := range []string{"", "a b", `a"b`, "a\nb"} {
		if err := k.Set(bad, "v"); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
}

// Intent (finding "remaining-rejection-evidence"): a batch whose last write fails restores what the earlier
// writes changed, and the failure is the first error reported. Entries are written in name order, so "zz"
// fails after "fresh" and "keep" were written.
func TestKeychainSetManyUndoesEarlierEntriesOnFailure(t *testing.T) {
	f := &fakeSecurity{}
	k := &Keychain{Service: "s", Run: f.run}
	if err := k.Set("keep", "old"); err != nil {
		t.Fatal(err)
	}
	f.failItem = "zz"
	err := k.SetMany(map[string]string{"keep": "new", "fresh": "v", "zz": "v"})
	if err == nil || !strings.Contains(err.Error(), "storing \"zz\" failed") {
		t.Fatalf("err = %v, want the failed write of zz", err)
	}
	if got, _, _ := k.Get("keep"); got != "old" {
		t.Errorf("replaced entry not restored: %q", got)
	}
	if _, ok, _ := k.Get("fresh"); ok {
		t.Error("new entry left behind")
	}
}

// A rollback that itself fails is reported with the original failure, not hidden.
func TestKeychainSetManyReportsAFailedRollback(t *testing.T) {
	f := &fakeSecurity{}
	k := &Keychain{Service: "s", Run: f.run}
	f.failItem = "zz"
	f.fail = map[string]int{"delete-generic-password": 51}
	err := k.SetMany(map[string]string{"fresh": "v", "zz": "v"})
	if err == nil || !strings.Contains(err.Error(), "deleting \"fresh\" failed") || !strings.Contains(err.Error(), "storing \"zz\" failed") {
		t.Errorf("err = %v, want both the failed write and the failed undo", err)
	}
}

// A failed read stops the batch before anything is written.
func TestKeychainSetManyReadsBeforeItWrites(t *testing.T) {
	f := &fakeSecurity{fail: map[string]int{"find-generic-password": 51}}
	k := &Keychain{Service: "s", Run: f.run}
	if err := k.SetMany(map[string]string{"a": "1", "b": "2"}); err == nil {
		t.Fatal("failed read accepted")
	}
	if len(f.items) != 0 {
		t.Errorf("a failed read still wrote %v", f.items)
	}
}

const standIn = `#!/bin/sh
# A disposable stand-in for /usr/bin/security: items live as files under $STANDIN_DIR.
d="$STANDIN_DIR"
[ -e "$d/denied" ] && exit 36
if [ "$1" = "-i" ]; then read -r line; set -- $line; fi
cmd=$1; shift
svc=; acct=; val=
while [ $# -gt 0 ]; do case $1 in -s) svc=$2; shift;; -a) acct=$2; shift;; -w) if [ "$cmd" = add-generic-password ]; then val=$2; shift; fi;; esac; shift; done
svc=$(printf %s "$svc" | tr -d '"'); acct=$(printf %s "$acct" | tr -d '"'); val=$(printf %s "$val" | tr -d '"')
f="$d/$svc.$acct"
case $cmd in
  add-generic-password) printf %s "$val" > "$f";;
  find-generic-password) [ -e "$f" ] || exit 44; cat "$f"; echo;;
  delete-generic-password) [ -e "$f" ] || exit 44; rm "$f";;
esac
`

// Intent (finding "mac-hub-keychain-scenario"): the process boundary of the macOS backend, with a
// disposable stand-in for the security tool: a value survives reopening, removal makes it absent, an absent
// item reads as absent, and a refused request is an error. The real Keychain is not touched; running this
// against a real disposable keychain file needs the captain's consent and is not part of this test.
func TestKeychainThroughTheProcessBoundary(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "security")
	if err := os.WriteFile(tool, []byte(standIn), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STANDIN_DIR", dir)
	first := NewKeychainWithTool("switchboard-hub.test", tool)
	if _, ok, err := first.Get("admin-token"); ok || err != nil {
		t.Fatalf("absent item: ok=%v err=%v", ok, err)
	}
	if err := first.Set("admin-token", "S3CR3T value"); err != nil {
		t.Fatal(err)
	}
	reopened := NewKeychainWithTool("switchboard-hub.test", tool)
	if got, ok, err := reopened.Get("admin-token"); got != "S3CR3T value" || !ok || err != nil {
		t.Fatalf("after reopening: %q ok=%v err=%v", got, ok, err)
	}
	if err := reopened.Delete("admin-token"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := first.Get("admin-token"); ok {
		t.Error("still present after removal")
	}
	os.WriteFile(filepath.Join(dir, "denied"), nil, 0o600)
	if err := first.Set("admin-token", "x"); err == nil {
		t.Error("a refused store reported success")
	}
	if _, _, err := first.Get("admin-token"); err == nil {
		t.Error("a refused read reported absent")
	}
}
