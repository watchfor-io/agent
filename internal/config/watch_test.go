package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// steppedClock makes the watchers look only when the test says so.
// Each step hands the watcher a tick and then a second one: the channel
// is unbuffered, so the second is taken only once the first look is over.
// look(why) fails the test if the watcher returned during that look;
// returned() wants it to have returned and gives its result. No sleeps:
// a busy CI machine cannot reorder anything.
func steppedClock(t *testing.T, done <-chan error) (look func(why string), returned func() error) {
	t.Helper()
	ticks := make(chan time.Time)
	old := newTicker
	newTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	t.Cleanup(func() { newTicker = old })
	step := func() (bool, error) {
		t.Helper()
		for range 2 {
			select {
			case ticks <- time.Now():
			case err := <-done:
				return true, err
			case <-time.After(10 * time.Second):
				t.Fatal("the watcher stopped looking")
			}
		}
		return false, nil
	}
	look = func(why string) {
		t.Helper()
		if ok, err := step(); ok {
			t.Fatalf("watch returned %s: %v", why, err)
		}
	}
	returned = func() error {
		t.Helper()
		ok, err := step()
		if !ok {
			t.Fatal("watch did not return")
		}
		return err
	}
	return look, returned
}

// writer writes the file with a strictly newer mtime every time, even on
// filesystems with coarse timestamps.
func writer(t *testing.T, p string) func(string) {
	stamp := time.Now()
	return func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp = stamp.Add(2 * time.Second)
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
}

const validYAML = "server:\n  url: https://ingest.example\n  token: wfh_a\ninterval: 15s\n"

func TestWatchReloadsOnlyOnValidChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.yml")
	write := writer(t, p)
	write(validYAML)

	invalid := make(chan error, 8)
	done := make(chan error, 1)
	look, returned := steppedClock(t, done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- Watch(ctx, p, true, func(err error) { invalid <- err }) }()
	look("before anything changed") // the watcher has taken its first look at the file

	// broken file: reported, not reloaded
	write(validYAML + "bogus: 1\n")
	look("on an invalid file")
	select {
	case <-invalid:
	default:
		t.Fatal("invalid change not reported")
	}
	// same content touched again: nothing, and not reported twice
	write(validYAML + "bogus: 1\n")
	look("on a touch")
	if len(invalid) != 0 {
		t.Fatal("the same broken file was reported twice")
	}
	// a valid change: reload
	write(strings.Replace(validYAML, "15s", "30s", 1))
	if err := returned(); !errors.Is(err, ErrReload) {
		t.Fatalf("got %v, want ErrReload", err)
	}
}

// An editor that saves in place truncates the file and then writes it: a
// look in between finds it empty. That parses as all defaults — no
// token, no server — and must not restart the agent; the finished save
// decides. This is what made the test above fail once in CI, when the
// watcher's own ticker hit that moment.
func TestWatchIgnoresTheEmptyFileOfASaveInPlace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.yml")
	write := writer(t, p)
	write(validYAML)
	invalid := make(chan error, 4)
	done := make(chan error, 1)
	look, _ := steppedClock(t, done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- Watch(ctx, p, true, func(err error) { invalid <- err }) }()
	look("before anything changed")

	for _, mid := range []string{"", "\n", "  \n\n"} {
		write(mid)
		look(fmt.Sprintf("on an emptied file (%q)", mid))
	}
	if len(invalid) != 0 {
		t.Fatalf("an emptied file was reported as invalid: %v", <-invalid)
	}
	// the save finishes with the text it had: no change
	write(validYAML)
	look("when the old text came back")
	// the save finishes broken: reported, the agent keeps running
	write("")
	look("on an emptied file")
	write(validYAML + "bogus: 1\n")
	look("on an invalid file")
	if len(invalid) != 1 {
		t.Fatalf("%d invalid reports, want 1", len(invalid))
	}
}

// A broken edit is refused once; putting the old text back is not a
// change and must not restart the agent.
func TestRestoringAfterARejectedEditIsNoChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yml")
	write := writer(t, path)
	write(validYAML)
	invalid := make(chan error, 4)
	done := make(chan error, 1)
	look, _ := steppedClock(t, done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- Watch(ctx, path, true, func(err error) { invalid <- err }) }()
	look("before anything changed")
	write(validYAML + "bogus: 1\n")
	look("on an invalid file")
	select {
	case <-invalid:
	default:
		t.Fatal("the broken edit was not reported")
	}
	write(validYAML)
	for range 3 {
		look("when the old text came back")
	}
	if len(invalid) != 0 {
		t.Fatal("the restored text was reported as invalid")
	}
}

// A rotated token in token_file restarts the daemon on it; touching the
// file, or emptying it mid-edit, does not.
func TestWatchTokenReloadsOnNewToken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "token")
	write := writer(t, p)
	write("wfh_old\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	look, returned := steppedClock(t, done)
	go func() { done <- WatchToken(ctx, p) }()
	look("before anything changed")

	write("wfh_old\n") // touched
	look("on a touch")
	write("") // emptied mid-edit
	look("on an empty file")
	write("wfh_new\n")
	if err := returned(); !errors.Is(err, ErrReload) {
		t.Fatalf("new token: %v, want ErrReload", err)
	}
}
