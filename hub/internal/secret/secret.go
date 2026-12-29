// Package secret resolves credential references so passwords never sit in the
// config file: "env:NAME", "file:/path" (a Docker or Kubernetes secret) or
// "keychain:service/account" (macOS Keychain).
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

func Resolve(ref string) (string, error) { return ResolveWith(ref, execRunner) }

func ResolveWith(ref string, run Runner) (string, error) {
	kind, val, ok := strings.Cut(ref, ":")
	if !ok || val == "" {
		return "", fmt.Errorf("secret reference %q must look like env:NAME, file:PATH or keychain:SERVICE/ACCOUNT", ref)
	}
	switch kind {
	case "env":
		v, ok := os.LookupEnv(val)
		if !ok || v == "" {
			return "", fmt.Errorf("environment variable %s is not set", val)
		}
		return v, nil
	case "file":
		b, err := os.ReadFile(val)
		if err != nil {
			return "", fmt.Errorf("read secret file: %w", err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	case "keychain":
		svc, acct, ok := strings.Cut(val, "/")
		if !ok || svc == "" || acct == "" {
			return "", fmt.Errorf("keychain reference needs SERVICE/ACCOUNT")
		}
		out, err := run("security", "find-generic-password", "-s", svc, "-a", acct, "-w")
		if err != nil {
			return "", fmt.Errorf("keychain item %s/%s not readable: %w", svc, acct, err)
		}
		return strings.TrimRight(string(out), "\r\n"), nil
	}
	return "", fmt.Errorf("unknown secret kind %q", kind)
}
