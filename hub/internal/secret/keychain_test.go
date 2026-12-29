package secret

import (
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

func TestKeychainSetManyUndoesEarlierEntriesOnFailure(t *testing.T) {
	f := &fakeSecurity{}
	k := &Keychain{Service: "s", Run: f.run}
	k.Set("keep", "old")
	f.failItem = "zz"
	// Whatever order the entries are written in, the failing one leaves nothing of the batch behind.
	if err := k.SetMany(map[string]string{"keep": "new", "fresh": "v", "zz": "v"}); err == nil {
		t.Fatal("failed write reported success")
	}
	if got, _, _ := k.Get("keep"); got != "old" {
		t.Errorf("replaced entry not restored: %q", got)
	}
	if _, ok, _ := k.Get("fresh"); ok {
		t.Error("new entry left behind")
	}
}
