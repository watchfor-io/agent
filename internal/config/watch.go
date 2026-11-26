package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"time"
)

// ErrReload is returned by Watch when agent.yml changed to something the
// agent accepts: the daemon starts itself again in place on the new file
// (or, if it cannot, exits with ExitReload for systemd to start it). A
// change that does not validate is reported through onInvalid and
// otherwise ignored, so a half-written or broken file never takes a
// running agent down.
var ErrReload = errors.New("config changed")

// ExitReload is the exit status for "restart me on the new config", the
// fallback when the daemon cannot start itself again in place; the unit
// lists it as SuccessExitStatus and RestartForceExitStatus.
const ExitReload = 75

// WatchInterval is how often the file's size and mtime are checked — one
// stat() call, a few microseconds; the file is only read when they moved.
// Half a minute: a change shows within one push interval, and nobody
// edits agent.yml often enough for the wait to matter.
var WatchInterval = 30 * time.Second // a variable so tests can hurry it

// newTicker is the clock the watchers look on; tests swap it for one they
// step by hand, so what they check never depends on how busy the machine is.
var newTicker = func(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// Watch blocks until ctx ends (nil) or the file at path changes into a
// valid config (ErrReload). withToken says whether the token source must
// resolve for the file to count as valid — true for the daemon. accept,
// when set, is asked about every config that parses: an error makes the
// change count as invalid, so the daemon can refuse a file it could not
// run on (no token, no server) the way it refuses a broken one. An empty
// file is no change: it is what an editor saving in place (truncate, then
// write) leaves for a moment, and on its own it would parse as all
// defaults and restart the agent onto whatever the save ends up as.
func Watch(ctx context.Context, path string, withToken bool, accept func(*Config) error, onInvalid func(err error)) error {
	last, lastSum := statAndSum(path)
	var badSum []byte // the last version that was refused
	tick, stop := newTicker(WatchInterval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			st, err := os.Stat(path)
			if err != nil || (st.Size() == last.size && st.ModTime().Equal(last.mtime)) {
				continue
			}
			cur, sum := statAndSum(path)
			last = cur
			if sum == nil || bytes.Equal(sum, lastSum) || len(bytes.TrimSpace(cur.data)) == 0 {
				continue // touched, not changed (Ansible, editors), mid-save — or unreadable
			}
			cfg, err := parseConfig(bytes.NewReader(cur.data), withToken)
			if err == nil && accept != nil {
				err = accept(cfg)
			}
			if err != nil {
				if !bytes.Equal(sum, badSum) { // say it once per broken version
					badSum = sum
					if onInvalid != nil {
						onInvalid(err)
					}
				}
				continue // the running config stays; putting the old text back is then no change
			}
			return ErrReload
		}
	}
}

type fileState struct {
	size  int64
	mtime time.Time
	data  []byte
}

func statAndSum(path string) (fileState, []byte) {
	st, err := os.Stat(path)
	if err != nil {
		return fileState{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileState{size: st.Size(), mtime: st.ModTime()}, nil
	}
	sum := sha256.Sum256(data)
	return fileState{size: st.Size(), mtime: st.ModTime(), data: data}, sum[:]
}

// WatchToken blocks until ctx ends (nil) or the token file at path holds
// a different, non-empty token (ErrReload): re-running the installer with
// a rotated token, or pasting one by hand, then takes effect within
// WatchInterval instead of after the old token has been rejected for two
// hours. A file emptied or removed mid-edit is no change. One the agent
// could not start on (two lines, readable by other users, not a plain
// file) is reported through onInvalid, once per version, and otherwise
// ignored: the running token stays.
func WatchToken(ctx context.Context, path string, onInvalid func(err error)) error {
	last, lastSum := statAndSum(path)
	var badSum []byte
	tick, stop := newTicker(WatchInterval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			st, err := os.Stat(path)
			if err != nil || (st.Size() == last.size && st.ModTime().Equal(last.mtime)) {
				continue
			}
			cur, sum := statAndSum(path)
			last = cur
			if sum == nil || bytes.Equal(sum, lastSum) || len(bytes.TrimSpace(cur.data)) == 0 {
				continue
			}
			if _, err := readSecretFile(path); err != nil {
				if !bytes.Equal(sum, badSum) {
					badSum = sum
					if onInvalid != nil {
						onInvalid(err)
					}
				}
				continue
			}
			return ErrReload
		}
	}
}
