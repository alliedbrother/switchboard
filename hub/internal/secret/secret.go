// Package secret keeps credentials out of the config and out of plaintext.
//
// A password reference is one of:
//
//	vault:NAME                 an entry of the hub's encrypted vault (the normal case)
//	keychain:SERVICE/ACCOUNT   macOS Keychain
//	env:NAME, file:PATH        plaintext inputs, accepted only when the config sets
//	                           allow_plaintext_secrets (disposable tests and demos)
package secret

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Runner runs a command and returns its stdout; tests replace it.
type Runner func(name string, args ...string) ([]byte, error)

func execRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

type Resolver struct {
	Vault          *Vault
	AllowPlaintext bool
	Run            Runner
}

func (r Resolver) Resolve(ref string) (string, error) {
	kind, val, ok := strings.Cut(ref, ":")
	if !ok || val == "" {
		return "", fmt.Errorf("secret reference %q must look like vault:NAME, keychain:SERVICE/ACCOUNT, env:NAME or file:PATH", ref)
	}
	switch kind {
	case "vault":
		if r.Vault == nil {
			return "", fmt.Errorf("vault:%s needs the encrypted vault; set master_key_file", val)
		}
		v, ok, err := r.Vault.Get(val)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("vault has no entry %q", val)
		}
		return v, nil
	case "env", "file":
		if !r.AllowPlaintext {
			return "", fmt.Errorf("%s: references store credentials in plaintext; use vault:NAME, or set allow_plaintext_secrets for a disposable setup", kind)
		}
		if kind == "env" {
			v, ok := os.LookupEnv(val)
			if !ok || v == "" {
				return "", fmt.Errorf("environment variable %s is not set", val)
			}
			return v, nil
		}
		b, err := os.ReadFile(val)
		if err != nil {
			return "", fmt.Errorf("read secret file: %w", err)
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return "", fmt.Errorf("secret file %s is empty", val)
		}
		return v, nil
	case "keychain":
		svc, acct, ok := strings.Cut(val, "/")
		if !ok || svc == "" || acct == "" {
			return "", fmt.Errorf("keychain reference needs SERVICE/ACCOUNT")
		}
		run := r.Run
		if run == nil {
			run = execRunner
		}
		out, err := run("security", "find-generic-password", "-s", svc, "-a", acct, "-w")
		if err != nil {
			return "", fmt.Errorf("keychain item %s/%s not readable: %w", svc, acct, err)
		}
		v := strings.TrimRight(string(out), "\r\n")
		if v == "" {
			return "", fmt.Errorf("keychain item %s/%s is empty", svc, acct)
		}
		return v, nil
	}
	return "", fmt.Errorf("unknown secret kind %q", kind)
}
