package main

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// The installer leaves the terminal as it is unless asked: clearing it hid
// the command the user had just run. --clear opts in; --no-clear, the old
// way to keep the screen, is still accepted so existing commands work.
func TestInstallerKeepsTheTerminalByDefault(t *testing.T) {
	const path = "../../packaging/install.sh"
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !regexp.MustCompile(`(?m)^CLEAR=0$`).MatchString(s) {
		t.Error("install.sh must start with CLEAR=0 (no screen clearing by default)")
	}
	for _, want := range []string{
		"--clear) CLEAR=1; shift ;;",
		"--no-clear) CLEAR=0; shift ;;",
		"--plain) PLAIN=1; CLEAR=0; shift ;;",
		`[ "$CLEAR" = 1 ] && [ "$TTY" = 1 ] && printf '\033[H\033[2J'`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		if out, err := exec.Command(sh, "-n", path).CombinedOutput(); err != nil {
			t.Errorf("sh -n install.sh: %v\n%s", err, out)
		}
	}
}

// The installer's output is built for an 80-column terminal: a longer
// line wraps in the middle of a word. --help and the questions are fixed
// text, so they are checked here; the rest was measured on real runs.
func TestInstallerTextFitsEightyColumns(t *testing.T) {
	const path = "../../packaging/install.sh"
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	out, err := exec.Command(sh, path, "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --help: %v\n%s", err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if n := utf8.RuneCountInString(l); n > 79 {
			t.Errorf("--help line is %d columns: %q", n, l)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// ask "<question, maybe over several lines>" — printed with " [Y/n] "
	asks := regexp.MustCompile(`(?s)\bask "([^"]*)"`).FindAllStringSubmatch(string(b), -1)
	if len(asks) < 4 {
		t.Fatalf("found %d questions in install.sh, want at least 4", len(asks))
	}
	for _, m := range asks {
		lines := strings.Split(m[1], "\n")
		lines[len(lines)-1] += " [Y/n] "
		for _, l := range lines {
			if n := utf8.RuneCountInString(l); n > 79 {
				t.Errorf("question line is %d columns: %q", n, l)
			}
		}
	}
}

// A fresh install starts the agent once: updates.auto is written before
// the service starts (a running agent restarts on a changed agent.yml),
// and the uid above SYS_UID_MAX is created without useradd's warning.
func TestInstallerStartsTheServiceOnce(t *testing.T) {
	b, err := os.ReadFile("../../packaging/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	au := strings.Index(s, `step "turning auto-update $_au"`)
	svc := strings.Index(s, `step "installing the systemd service"`)
	if au < 0 || svc < 0 || au > svc {
		t.Error("install.sh must write updates.auto (auto-update on|off) before it installs and starts the service")
	}
	if strings.Contains(s, "try-restart") {
		t.Error("install.sh restarts the service only when it was running before; try-restart after enable --now restarts a service it has just started")
	}
	for _, want := range []string{"useradd -K SYS_UID_MAX=61183", "groupadd -K SYS_GID_MAX=61183"} {
		if !strings.Contains(s, want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
}
