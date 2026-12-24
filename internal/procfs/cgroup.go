//go:build linux

package procfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Cgroup is what cgroup v2 says about the container the agent runs in:
// the limits set on it and what everything inside used so far.
type Cgroup struct {
	// CPUs is how many CPUs' worth of time the container may use, 0 for no
	// limit. It can be a fraction: `docker run --cpus 0.5`.
	CPUs float64
	// CPU time used, in microseconds since the container started.
	UsageUsec, UserUsec, SystemUsec uint64

	// MemLimit is the memory limit in bytes, 0 for none.
	MemLimit   uint64
	MemCurrent uint64
	// File cache inside MemCurrent; InactiveFile is the part the kernel
	// takes back first, before it kills anything.
	File, InactiveFile uint64
	// SwapLimit is on top of MemLimit; HasSwapLimit tells "no swap" (0)
	// from "as much as the machine has".
	SwapLimit, SwapCurrent uint64
	HasSwapLimit           bool

	// OOMKills counts the processes killed in the container for memory.
	OOMKills uint64
}

func cgroupPath(name string) string { return filepath.Join(SysRoot, "fs/cgroup", name) }

// ReadOwnCgroup reads the cgroup of the container the agent runs in; ok is
// false on a host. The root of a machine's cgroup tree has no memory.events
// or limits, while a container with its own cgroup namespace finds its own
// cgroup at that same place, so the files being there is the answer. An
// agent that shares the host's pid namespace (`--pid=host`) is there to
// watch the machine, whatever its own container may use.
//
// Not covered, and read as a host like before: cgroup v1, and a container
// that shares the host's cgroup namespace.
func ReadOwnCgroup() (c Cgroup, ok bool, err error) {
	events, err := readFlat(cgroupPath("memory.events"))
	if errors.Is(err, fs.ErrNotExist) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if sharesHostPIDs() {
		return c, false, nil
	}
	c.OOMKills = events["oom_kill"]

	cpu, err := readFlat(cgroupPath("cpu.stat"))
	if err != nil {
		return c, false, err
	}
	c.UsageUsec, c.UserUsec, c.SystemUsec = cpu["usage_usec"], cpu["user_usec"], cpu["system_usec"]
	c.CPUs = cpuLimit()

	if c.MemCurrent, _, err = readLimit("memory.current"); err != nil {
		return c, false, err
	}
	mem, err := readFlat(cgroupPath("memory.stat"))
	if err != nil {
		return c, false, err
	}
	c.File, c.InactiveFile = mem["file"], mem["inactive_file"]
	c.MemLimit, _, _ = readLimit("memory.max")
	// Absent on a kernel without swap accounting: no limit known, none used.
	c.SwapLimit, c.HasSwapLimit, _ = readLimit("memory.swap.max")
	c.SwapCurrent, _, _ = readLimit("memory.swap.current")
	return c, true, nil
}

// sharesHostPIDs reports a pid 1 that lives outside the agent's cgroup
// namespace: its path then starts with "/..", as cgroup_namespaces(7) says.
func sharesHostPIDs() bool {
	b, err := os.ReadFile(path("1", "cgroup"))
	return err == nil && strings.HasPrefix(string(b), "0::/..")
}

// cpuLimit is the tighter of the time quota (cpu.max, "50000 100000") and
// the CPUs the container is pinned to (cpuset.cpus.effective, "0-1,8").
func cpuLimit() float64 {
	limit := 0.0
	if b, err := os.ReadFile(cgroupPath("cpu.max")); err == nil {
		if f := strings.Fields(string(b)); len(f) == 2 {
			quota, err1 := strconv.ParseFloat(f[0], 64) // "max" is not a number
			period, err2 := strconv.ParseFloat(f[1], 64)
			if err1 == nil && err2 == nil && quota > 0 && period > 0 {
				limit = quota / period
			}
		}
	}
	if b, err := os.ReadFile(cgroupPath("cpuset.cpus.effective")); err == nil {
		if n := float64(countCPUs(strings.TrimSpace(string(b)))); n > 0 && (limit == 0 || n < limit) {
			limit = n
		}
	}
	return limit
}

// countCPUs counts a kernel CPU list; 0 when it is empty or unreadable.
func countCPUs(list string) int {
	n := 0
	for _, part := range strings.Split(list, ",") {
		from, to, ranged := strings.Cut(part, "-")
		if !ranged {
			to = from
		}
		a, err1 := strconv.Atoi(from)
		b, err2 := strconv.Atoi(to)
		if err1 != nil || err2 != nil || b < a {
			return 0
		}
		n += b - a + 1
	}
	return n
}

// readLimit reads a one-value cgroup file; limited is false for "max".
func readLimit(name string) (v uint64, limited bool, err error) {
	b, err := os.ReadFile(cgroupPath(name))
	if err != nil {
		return 0, false, err
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return 0, false, nil
	}
	v, err = strconv.ParseUint(s, 10, 64)
	return v, err == nil, err
}

// readFlat reads a flat keyed file: "oom_kill 3" per line.
func readFlat(name string) (map[string]uint64, error) {
	m := make(map[string]uint64, 64)
	err := readLines(name, func(f []string) error {
		if len(f) == 2 {
			if v, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				m[f[0]] = v
			}
		}
		return nil
	})
	return m, err
}

// ReadOOMKills is the machine's own count of processes killed for memory
// since boot, containers included. ok is false on kernels before 4.13,
// which do not count.
func ReadOOMKills() (n uint64, ok bool) {
	m, err := readFlat(path("vmstat"))
	if err != nil {
		return 0, false
	}
	n, ok = m["oom_kill"]
	return n, ok
}
