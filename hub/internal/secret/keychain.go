package secret

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// Store holds named secrets: the encrypted file vault on Linux, the login Keychain on macOS.
type Store interface {
	Get(name string) (string, bool, error)
	Set(name, value string) error
	SetMany(entries map[string]string) error
	Delete(name string) error
}

// KeychainExec runs the macOS `security` tool with stdin and returns stdout and the exit status.
// Tests replace it, so they never reach a real Keychain.
type KeychainExec func(stdin string, args ...string) (stdout string, exit int, err error)

const securityTool = "/usr/bin/security"

func execSecurity(stdin string, args ...string) (string, int, error) {
	return execTool(securityTool, stdin, args...)
}

func execTool(tool, stdin string, args ...string) (string, int, error) {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), 0, err
}

// exitNotFound is the status `security` returns for an item that does not exist.
const exitNotFound = 44

var keychainName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Keychain keeps secrets as generic passwords of one service in the user's keychain. The value is written
// through `security -i` on stdin, so it never appears in a process list, and hex-encoded so the interactive
// parser's quoting cannot alter it.
type Keychain struct {
	Service string
	Run     KeychainExec
	// File names one keychain file to use instead of the user's search list. Empty in production; the
	// scratch-keychain check sets it so it never reads or writes the login keychain.
	File string
}

func NewKeychain(service string) *Keychain { return &Keychain{Service: service, Run: execSecurity} }

// NewKeychainWithTool talks to another program that speaks the security tool's commands. Tests use it to run
// the real process boundary (stdin, exit statuses) against a disposable stand-in.
func NewKeychainWithTool(service, tool string) *Keychain {
	return &Keychain{Service: service, Run: func(stdin string, args ...string) (string, int, error) { return execTool(tool, stdin, args...) }}
}

func (k *Keychain) run(stdin string, args ...string) (string, int, error) {
	if k.Run == nil {
		return execSecurity(stdin, args...)
	}
	return k.Run(stdin, args...)
}

func (k *Keychain) withFile(args ...string) []string {
	if k.File != "" {
		return append(args, k.File)
	}
	return args
}

func (k *Keychain) check(name string) error {
	if !keychainName.MatchString(name) {
		return fmt.Errorf("keychain: %q is not a valid secret name", name)
	}
	return nil
}

func (k *Keychain) Get(name string) (string, bool, error) {
	if err := k.check(name); err != nil {
		return "", false, err
	}
	out, exit, err := k.run("", k.withFile("find-generic-password", "-s", k.Service, "-a", name, "-w")...)
	switch {
	case err != nil:
		return "", false, fmt.Errorf("keychain: %w", err)
	case exit == exitNotFound:
		return "", false, nil
	case exit != 0:
		return "", false, fmt.Errorf("keychain: reading %q failed (status %d)", name, exit)
	}
	b, err := hex.DecodeString(strings.TrimSpace(out))
	if err != nil {
		return "", false, fmt.Errorf("keychain: item %q was not written by Switchboard", name)
	}
	return string(b), true, nil
}

func (k *Keychain) Set(name, value string) error {
	if err := k.check(name); err != nil {
		return err
	}
	cmd := fmt.Sprintf("add-generic-password -U -s %q -a %q -w %q", k.Service, name, hex.EncodeToString([]byte(value)))
	if k.File != "" {
		cmd += fmt.Sprintf(" %q", k.File)
	}
	cmd += "\n"
	_, exit, err := k.run(cmd, "-i")
	if err != nil {
		return fmt.Errorf("keychain: %w", err)
	}
	if exit != 0 {
		return fmt.Errorf("keychain: storing %q failed (status %d)", name, exit)
	}
	return nil
}

func (k *Keychain) Delete(name string) error {
	if err := k.check(name); err != nil {
		return err
	}
	_, exit, err := k.run("", k.withFile("delete-generic-password", "-s", k.Service, "-a", name)...)
	if err != nil {
		return fmt.Errorf("keychain: %w", err)
	}
	if exit != 0 && exit != exitNotFound {
		return fmt.Errorf("keychain: deleting %q failed (status %d)", name, exit)
	}
	return nil
}

// SetMany writes each entry and, if one fails, puts the earlier ones back as they were.
func (k *Keychain) SetMany(entries map[string]string) error {
	type was struct {
		val   string
		found bool
	}
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	// Everything is read before anything is written, so a failed read changes nothing.
	prev := map[string]was{}
	for _, name := range names {
		old, found, err := k.Get(name)
		if err != nil {
			return err
		}
		prev[name] = was{old, found}
	}
	for i, name := range names {
		if err := k.Set(name, entries[name]); err != nil {
			errs := []error{err}
			for _, n := range names[:i+1] {
				if w := prev[n]; w.found {
					errs = append(errs, k.Set(n, w.val))
				} else {
					errs = append(errs, k.Delete(n))
				}
			}
			return errors.Join(errs...)
		}
	}
	return nil
}
