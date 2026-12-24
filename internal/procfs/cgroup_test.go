//go:build linux

package procfs

import (
	"os"
	"path/filepath"
	"testing"
)

// container lays out what a container sees: its own cgroup at the root of
// /sys/fs/cgroup, and a /proc whose pid 1 is its own.
func container(t *testing.T, files map[string]string) {
	t.Helper()
	proc, sys := t.TempDir(), t.TempDir()
	oldProc, oldSys := Root, SysRoot
	Root, SysRoot = proc, sys
	t.Cleanup(func() { Root, SysRoot = oldProc, oldSys })
	all := map[string]string{
		"proc/1/cgroup": "0::/\n",
		// As a container started with --memory 256m --cpus 0.5 shows them.
		"memory.events":       "low 0\nhigh 0\nmax 12\noom 1\noom_kill 1\noom_group_kill 0\n",
		"memory.max":          "268435456\n",
		"memory.current":      "209715200\n",
		"memory.stat":         "anon 100000000\nfile 80000000\ninactive_file 52428800\n",
		"memory.swap.max":     "0\n",
		"memory.swap.current": "0\n",
		"cpu.max":             "50000 100000\n",
		"cpu.stat":            "usage_usec 9122\nuser_usec 1303\nsystem_usec 7819\nnr_periods 0\n",
	}
	for name, body := range files {
		all[name] = body
	}
	for name, body := range all {
		if body == "" {
			continue // the file is not there
		}
		p := filepath.Join(sys, "fs/cgroup", name)
		if rest, ok := cutDir(name); ok {
			p = filepath.Join(proc, rest)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func cutDir(name string) (string, bool) {
	const dir = "proc/"
	if len(name) > len(dir) && name[:len(dir)] == dir {
		return name[len(dir):], true
	}
	return "", false
}

func TestReadOwnCgroup(t *testing.T) {
	container(t, nil)
	c, ok, err := ReadOwnCgroup()
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	want := Cgroup{
		CPUs: 0.5, UsageUsec: 9122, UserUsec: 1303, SystemUsec: 7819,
		MemLimit: 256 << 20, MemCurrent: 200 << 20, File: 80000000, InactiveFile: 50 << 20,
		HasSwapLimit: true, OOMKills: 1,
	}
	if c != want {
		t.Errorf("got  %+v\nwant %+v", c, want)
	}
}

func TestReadOwnCgroupLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		cpus  float64
		mem   uint64
	}{
		"no limits":              {map[string]string{"cpu.max": "max 100000\n", "memory.max": "max\n"}, 0, 0},
		"pinned to CPUs":         {map[string]string{"cpu.max": "max 100000\n", "cpuset.cpus.effective": "0-1,8\n"}, 3, 256 << 20},
		"the tighter of the two": {map[string]string{"cpu.max": "400000 100000\n", "cpuset.cpus.effective": "0-1\n"}, 2, 256 << 20},
		"unreadable CPU list":    {map[string]string{"cpu.max": "150000 100000\n", "cpuset.cpus.effective": "\n"}, 1.5, 256 << 20},
		"no controllers":         {map[string]string{"cpu.max": "", "memory.max": "", "memory.swap.max": "", "memory.swap.current": ""}, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			container(t, tc.files)
			c, ok, err := ReadOwnCgroup()
			if err != nil || !ok {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
			if c.CPUs != tc.cpus || c.MemLimit != tc.mem {
				t.Errorf("CPUs %v, memory %d; want %v, %d", c.CPUs, c.MemLimit, tc.cpus, tc.mem)
			}
		})
	}
}

func TestReadOwnCgroupOnAHost(t *testing.T) {
	// The root of the machine's own tree has cpu.stat, but no memory.events.
	container(t, map[string]string{"memory.events": "", "memory.max": "", "cpu.max": ""})
	if _, ok, err := ReadOwnCgroup(); ok || err != nil {
		t.Errorf("a host: ok=%v err=%v", ok, err)
	}
	// An agent in a container that was given the host's processes to watch.
	container(t, map[string]string{"proc/1/cgroup": "0::/../../../../../../init.scope\n"})
	if _, ok, err := ReadOwnCgroup(); ok || err != nil {
		t.Errorf("--pid=host: ok=%v err=%v", ok, err)
	}
}

func TestReadOOMKills(t *testing.T) {
	container(t, map[string]string{"proc/vmstat": "nr_free_pages 1\noom_kill 6\n"})
	if n, ok := ReadOOMKills(); !ok || n != 6 {
		t.Errorf("got %d, %v", n, ok)
	}
	container(t, map[string]string{"proc/vmstat": "nr_free_pages 1\n"})
	if _, ok := ReadOOMKills(); ok {
		t.Error("a kernel that does not count must not read as zero kills")
	}
}
