package secret

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Intent: SCR-34 rule that secrets live in the Keychain or a secret file, never the config.

func TestResolveEnvAndFile(t *testing.T) {
	t.Setenv("SB_TEST_PW", "hunter2")
	if v, err := Resolve("env:SB_TEST_PW"); err != nil || v != "hunter2" {
		t.Errorf("env = %q, %v", v, err)
	}
	p := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(p, []byte("from-file\n"), 0o600)
	if v, err := Resolve("file:" + p); err != nil || v != "from-file" {
		t.Errorf("file = %q, %v", v, err)
	}
}

func TestResolveKeychainUsesTheSecurityTool(t *testing.T) {
	var got []string
	run := func(name string, args ...string) ([]byte, error) {
		got = append([]string{name}, args...)
		return []byte("kc-secret\n"), nil
	}
	v, err := ResolveWith("keychain:Switchboard/sai@example.org", run)
	if err != nil || v != "kc-secret" {
		t.Fatalf("keychain = %q, %v", v, err)
	}
	want := []string{"security", "find-generic-password", "-s", "Switchboard", "-a", "sai@example.org", "-w"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("command = %v, want %v", got, want)
	}
	if _, err := ResolveWith("keychain:Switchboard/x", func(string, ...string) ([]byte, error) { return nil, errors.New("not found") }); err == nil {
		t.Error("missing item must be an error")
	}
}

func TestResolveRejectsBadReferences(t *testing.T) {
	for _, ref := range []string{"", "plain-password", "env:", "env:SB_DEFINITELY_UNSET", "file:/no/such/file", "keychain:onlyservice", "vault:x"} {
		if _, err := Resolve(ref); err == nil {
			t.Errorf("%q should fail", ref)
		}
	}
}
