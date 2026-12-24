//go:build linux

package system

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/watchfor-io/agent/internal/metric"
	"github.com/watchfor-io/agent/internal/procfs"
	"github.com/watchfor-io/agent/internal/testutil"
)

// machine is a /proc and /sys that a test can change between two ticks: 8
// CPUs, 16 GB, 30 % busy.
type machine struct {
	t         *testing.T
	proc, sys string
	ticks     int
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{t: t, proc: t.TempDir(), sys: t.TempDir()}
	oldProc, oldSys := procfs.Root, procfs.SysRoot
	procfs.Root, procfs.SysRoot = m.proc, m.sys
	t.Cleanup(func() { procfs.Root, procfs.SysRoot = oldProc, oldSys })
	m.write(m.proc, "meminfo", "MemTotal: 16777216 kB\nMemFree: 8388608 kB\nMemAvailable: 12582912 kB\nCached: 1024 kB\nSwapTotal: 2097152 kB\nSwapFree: 2097152 kB\n")
	m.write(m.proc, "1/cgroup", "0::/\n")
	m.write(m.proc, "vmstat", "oom_kill 100\n")
	m.busy()
	return m
}

func (m *machine) write(root, name, body string) {
	m.t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) busy() {
	m.ticks++
	stat := fmt.Sprintf("cpu %d 0 0 %d 0 0 0 0\n", 30*m.ticks, 70*m.ticks)
	for i := range 8 {
		stat += fmt.Sprintf("cpu%d %d 0 0 %d 0 0 0 0\n", i, 30*m.ticks, 70*m.ticks)
	}
	m.write(m.proc, "stat", stat)
}

// limit gives the agent's own container half a CPU and 256 MB; usage is
// the CPU time it used so far.
func (m *machine) limit(usage time.Duration, oomKills int) {
	for name, body := range map[string]string{
		"cpu.max":             "50000 100000\n",
		"cpu.stat":            fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec 0\n", usage.Microseconds(), usage.Microseconds()),
		"memory.max":          "268435456\n",
		"memory.current":      "241591910\n",
		"memory.stat":         "file 41943040\ninactive_file 26843546\n",
		"memory.swap.max":     "0\n",
		"memory.swap.current": "0\n",
		"memory.events":       fmt.Sprintf("oom_kill %d\n", oomKills),
	} {
		m.write(m.sys, "fs/cgroup/"+name, body)
	}
}

func collect(t *testing.T, m interface {
	Collect(context.Context, *metric.Batch) error
}) *metric.Batch {
	t.Helper()
	b := metric.NewBatch(time.Now())
	if err := m.Collect(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	return b
}

func value(t *testing.T, b *metric.Batch, name string) float64 {
	t.Helper()
	s, ok := testutil.Find(b, name, nil)
	if !ok {
		t.Fatalf("%s is missing", name)
	}
	return s.V
}

// The machine is 30 % busy with plenty of memory free, while the container
// is at its limits: the container's numbers are the ones that matter.
func TestContainerAtItsLimits(t *testing.T) {
	host := newMachine(t)
	host.limit(time.Second, 3)
	m, err := New(testutil.Node(t, "per_core: true"))
	if err != nil {
		t.Fatal(err)
	}
	first := collect(t, m)
	if names := testutil.Names(first); names["cpu.usage_pct"] || names["mem.oom_kills"] {
		t.Error("the first tick has nothing to compare with")
	}

	// Far more CPU time than half a CPU gives: a burst reads as 100 %.
	host.busy()
	host.limit(time.Minute, 5)
	time.Sleep(20 * time.Millisecond)
	b := collect(t, m)
	for name, want := range map[string]float64{
		"cpu.limit":           0.5,
		"cpu.count":           8,
		"cpu.usage_pct":       100,
		"cpu.idle_pct":        0,
		"mem.total_bytes":     256 << 20,
		"mem.used_bytes":      241591910 - 26843546,
		"mem.available_bytes": 268435456 - (241591910 - 26843546),
		"swap.total_bytes":    0,
		"mem.oom_kills":       2,
	} {
		if got := value(t, b, name); math.Abs(got-want) > 1e-6 {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if got := value(t, b, "mem.used_pct"); math.Abs(got-80) > 0.1 {
		t.Errorf("mem.used_pct = %v, want 80", got)
	}
	names := testutil.Names(b)
	for _, machineOnly := range []string{"cpu.iowait_pct", "cpu.steal_pct", "swap.used_pct"} {
		if names[machineOnly] {
			t.Errorf("%s is the machine's, not the container's", machineOnly)
		}
	}
	if _, ok := testutil.Find(b, "cpu.usage_pct", metric.Labels{"cpu": "0"}); ok {
		t.Error("the machine's cores are not the container's")
	}
	if !names["sys.context_switches_per_s"] || !names["sys.procs_running"] {
		t.Error("the machine-wide counters should still be there")
	}

	// Nothing new was killed.
	host.busy()
	if got := value(t, collect(t, m), "mem.oom_kills"); got != 0 {
		t.Errorf("mem.oom_kills = %v, want 0", got)
	}
}

func TestContainerCPUShare(t *testing.T) {
	b := metric.NewBatch(time.Now())
	prev := procfs.Cgroup{UsageUsec: 1e6, UserUsec: 1e6}
	cur := procfs.Cgroup{CPUs: 2, UsageUsec: 16e6, UserUsec: 13e6, SystemUsec: 3e6}
	containerCPU(b, cur, prev, 10*time.Second)
	for name, want := range map[string]float64{"cpu.usage_pct": 75, "cpu.user_pct": 60, "cpu.system_pct": 15, "cpu.idle_pct": 25} {
		if got := value(t, b, name); math.Abs(got-want) > 1e-6 {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	// The counters went back: the container was replaced under the agent.
	b = metric.NewBatch(time.Now())
	containerCPU(b, prev, cur, 10*time.Second)
	if b.Len() != 0 {
		t.Error("a counter that went back is no usage")
	}
}

// Without limits, or on a server, everything is as it was.
func TestMachineNumbersWithoutLimits(t *testing.T) {
	for name, prepare := range map[string]func(*machine){
		"a server": func(*machine) {},
		"a container without limits": func(h *machine) {
			h.limit(time.Second, 100)
			h.write(h.sys, "fs/cgroup/cpu.max", "max 100000\n")
			h.write(h.sys, "fs/cgroup/memory.max", "max\n")
		},
		"limits above the machine": func(h *machine) {
			h.limit(time.Second, 100)
			h.write(h.sys, "fs/cgroup/cpu.max", "1600000 100000\n")
			h.write(h.sys, "fs/cgroup/memory.max", "68719476736\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := newMachine(t)
			prepare(host)
			m, err := New(testutil.Node(t, "{}"))
			if err != nil {
				t.Fatal(err)
			}
			collect(t, m)
			host.busy()
			b := collect(t, m)
			for name, want := range map[string]float64{
				"cpu.usage_pct": 30, "cpu.steal_pct": 0, "mem.total_bytes": 16 << 30, "mem.used_pct": 25, "mem.oom_kills": 0,
			} {
				if got := value(t, b, name); math.Abs(got-want) > 1e-6 {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
			if testutil.Names(b)["cpu.limit"] {
				t.Error("there is no limit to report")
			}
		})
	}
}

func TestServerOOMKills(t *testing.T) {
	host := newMachine(t)
	m, err := New(testutil.Node(t, "{}"))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, m)
	host.write(host.proc, "vmstat", "oom_kill 101\n")
	if got := value(t, collect(t, m), "mem.oom_kills"); got != 1 {
		t.Errorf("mem.oom_kills = %v, want 1", got)
	}
	// A kernel that does not count them says nothing, not "none".
	host.write(host.proc, "vmstat", "nr_free_pages 1\n")
	if testutil.Names(collect(t, m))["mem.oom_kills"] {
		t.Error("no counter, no number")
	}
}
