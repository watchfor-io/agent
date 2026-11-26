//go:build linux

package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/watchfor-io/agent/internal/config"
	"github.com/watchfor-io/agent/internal/push"
)

// A daemon whose agent.yml or token file changed into something it
// accepts starts itself again in place: the same executable path, command
// line and environment, through execve, after every deferred cleanup has
// run (the instance lock released, the signal handlers gone). The process
// keeps its PID, so systemd sees no exit: no "Failed" line, no RestartSec
// wait, the unit never leaves "active". Only when that is not possible
// does the daemon exit with config.ExitReload for the service manager to
// start it again, as before.

// execFn is syscall.Exec; tests record the call instead.
type execFn func(path string, argv, env []string) error

// selfPath is the executable to start again, resolved when the process
// starts: the path it was started by (systemd's ExecStart), not
// /proc/self/exe. `upgrade` renames a new binary over that path and then
// restarts the service; a reload in between must run the new binary, the
// way a restart by systemd would, and /proc/self/exe would still be the
// old one. Empty when the path cannot be trusted to be this binary.
func selfPath(argv0 string) string {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		return ""
	}
	same := func(p string) bool {
		st, err := os.Stat(p) // #nosec G703 -- this process's own argv[0] or executable, only compared with /proc/self/exe
		return err == nil && os.SameFile(st, self)
	}
	// argv[0] keeps a symlink as systemd was given it (a packaged
	// /usr/local/bin link to a versioned file follows the link's new target)
	if filepath.IsAbs(argv0) && same(argv0) {
		return argv0
	}
	if exe, err := os.Executable(); err == nil && !strings.HasSuffix(exe, " (deleted)") && same(exe) {
		return exe
	}
	return ""
}

// reloadInPlace turns the daemon's ExitReload into an exec of self with
// the same argv and env. It returns only when it did not exec: with code
// itself for anything but ExitReload, and with ExitReload when there is
// no path to exec or the exec failed — then the service manager starts
// the agent again (the unit restarts on 75).
func reloadInPlace(code int, self string, argv, env []string, exec execFn, log *slog.Logger) int {
	if code != config.ExitReload {
		return code
	}
	if self == "" {
		log.Warn("cannot start again in place: the executable's path is unknown; exiting for the service manager to start it", "exit", code)
		return code
	}
	closeOnExec()
	err := exec(self, argv, env)
	log.Error("cannot start again in place; exiting for the service manager to start it", "exe", self, "error", err, "exit", code)
	return code
}

// closeOnExec marks every descriptor above stderr close-on-exec, so
// nothing this process opened reaches the new image: Go opens its files
// and sockets that way already; this covers anything that did not.
// stdin, stdout and stderr stay — the journal stream among them.
func closeOnExec() {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

// runnable says whether the daemon could start on cfg — the checks
// runCollector makes before it sends. The agent.yml watch refuses a file
// that fails them like a broken one, so an edit that drops the token or
// server.url (or makes the file writable by others, or names a module
// setting the agent refuses) leaves the agent running on what it has,
// with a warning, instead of restarting it into an error every 5 seconds.
func runnable(configPath string) func(*config.Config) error {
	return func(cfg *config.Config) error {
		if err := cfg.CheckOwnership(configPath); err != nil {
			return err
		}
		if _, err := buildModules(cfg); err != nil {
			return fmt.Errorf("modules: %w", err)
		}
		if !cfg.HasToken() {
			return errors.New("no token: set server.token_file (or server.token: env:NAME)")
		}
		if cfg.Server.URL == "" {
			return errors.New("server.url is not set")
		}
		if _, err := push.New(cfg.Server.URL, cfg.Server.Token, cfg.Server.CAFile, cfg.Server.Timeout, Version); err != nil {
			return fmt.Errorf("client: %w", err)
		}
		return nil
	}
}
