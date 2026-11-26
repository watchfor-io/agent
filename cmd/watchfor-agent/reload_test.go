//go:build linux

package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/watchfor-io/agent/internal/config"
)

type execCall struct {
	path      string
	argv, env []string
	calls     int
	fail      error
}

func (e *execCall) exec(path string, argv, env []string) error {
	e.calls++
	e.path, e.argv, e.env = path, argv, env
	return e.fail
}

var discardLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// A validated config change starts the daemon again in place: the same
// executable path, argv and env, no exit for systemd to see.
func TestReloadInPlaceExecsOnlyForExitReload(t *testing.T) {
	argv := []string{"/usr/local/bin/watchfor-agent", "run", "-config", "/etc/watchfor-agent/agent.yml"}
	env := []string{"GOMAXPROCS=2", "INVOCATION_ID=abc"}

	for _, code := range []int{exitOK, exitError, exitUsage, exitAuth} {
		e := &execCall{}
		if got := reloadInPlace(code, argv[0], argv, env, e.exec, discardLog); got != code || e.calls != 0 {
			t.Errorf("exit %d: returned %d after %d execs, want %d and none", code, got, e.calls, code)
		}
	}

	e := &execCall{fail: errors.New("exec should not return")}
	got := reloadInPlace(config.ExitReload, argv[0], argv, env, e.exec, discardLog)
	if e.calls != 1 || e.path != argv[0] || strings.Join(e.argv, " ") != strings.Join(argv, " ") || strings.Join(e.env, " ") != strings.Join(env, " ") {
		t.Fatalf("exec(%q, %q, %q) ×%d, want the same path, argv and env once", e.path, e.argv, e.env, e.calls)
	}
	// an exec that fails leaves the old way: exit 75, the unit restarts on it
	if got != config.ExitReload {
		t.Errorf("a failed exec returned %d, want %d", got, config.ExitReload)
	}

	// no trustworthy path: no exec, exit 75
	e = &execCall{}
	if got := reloadInPlace(config.ExitReload, "", argv, env, e.exec, discardLog); got != config.ExitReload || e.calls != 0 {
		t.Errorf("no path: returned %d after %d execs, want %d and none", got, e.calls, config.ExitReload)
	}
}

// The path to exec is the one the process was started by, as long as it
// is this binary; anything else falls back to os.Executable.
func TestSelfPathIsThisBinary(t *testing.T) {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		t.Skip("no /proc/self/exe")
	}
	for _, argv0 := range []string{os.Args[0], "watchfor-agent", "/bin/sh", ""} {
		p := selfPath(argv0)
		st, err := os.Stat(p)
		if p == "" || err != nil || !os.SameFile(st, self) {
			t.Errorf("selfPath(%q) = %q, not this binary", argv0, p)
		}
	}
	if abs, _ := filepath.Abs(os.Args[0]); abs == os.Args[0] && selfPath(os.Args[0]) != os.Args[0] {
		t.Errorf("selfPath(%q) = %q, want argv[0] kept", os.Args[0], selfPath(os.Args[0]))
	}
}

// The watch refuses a config the daemon could not start on, with the
// reason the start would give.
func TestRunnableRefusesWhatTheDaemonCannotRunOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { // a 002 umask makes it group-writable
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent.yml")
	parse := func(text string) *config.Config {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := config.Parse(strings.NewReader(text))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return c
	}
	check := runnable(path)
	ok := "server:\n  url: https://ingest.example\n  token: wfh_a\ninterval: 15s\n"
	if err := check(parse(ok)); err != nil {
		t.Fatalf("a config the daemon runs on was refused: %v", err)
	}
	for _, c := range []struct{ name, text, want string }{
		{"token removed", "server:\n  url: https://ingest.example\ninterval: 15s\n", "no token"},
		{"server.url removed", "server:\n  token: wfh_a\ninterval: 15s\n", "server.url"},
		{"module setting refused", ok + "modules:\n  processes:\n    top: 500\n", "modules"},
	} {
		err := check(parse(c.text))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error about %q", c.name, err, c.want)
		}
	}
	// writable by other users: start refuses it, so the watch does too
	parse(ok)
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := check(parse(ok)); err == nil || !strings.Contains(err.Error(), "writable by other users") {
		t.Errorf("group/world-writable agent.yml: got %v", err)
	}
}
