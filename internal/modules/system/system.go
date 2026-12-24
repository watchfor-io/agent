//go:build linux

// Package system collects CPU, load, memory, swap and kernel-wide process
// counters from /proc. In a container with limits, CPU and memory are the
// container's own, measured against what it may use: /proc shows the whole
// machine there, which may be half idle while the container is at its limit.
package system

import (
	"context"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/watchfor-io/agent/internal/metric"
	"github.com/watchfor-io/agent/internal/modules"
	"github.com/watchfor-io/agent/internal/procfs"
)

// Config is the `system:` section of agent.yml; PerCore adds a set of
// CPU percentages per core on top of the machine-wide ones.
type Config struct {
	PerCore bool `yaml:"per_core"`
}

type module struct {
	cfg    Config
	prev   procfs.Stat
	prevAt time.Time
	have   bool

	prevCgroup procfs.Cgroup
	haveCgroup bool
	prevOOM    uint64
	haveOOM    bool
}

func init() { modules.Register("system", New) }

// New is the system module's factory.
func New(node *yaml.Node) (modules.Module, error) {
	m := &module{}
	if err := modules.Decode(node, &m.cfg); err != nil {
		return nil, err
	}
	return m, nil
}

// Name is the module's key under modules: in agent.yml.
func (m *module) Name() string { return "system" }

// Collect adds CPU percentages and kernel rates once two readings exist,
// then load, uptime, memory and swap, which need only one.
func (m *module) Collect(_ context.Context, b *metric.Batch) error {
	st, err := procfs.ReadStat()
	if err != nil {
		return err
	}
	own, inContainer, err := procfs.ReadOwnCgroup()
	if err != nil {
		return err
	}
	now := time.Now()
	cpuLimited := inContainer && own.CPUs > 0 && own.CPUs < float64(len(st.PerCPU))
	if cpuLimited {
		b.Add("cpu.limit", own.CPUs)
		if m.haveCgroup {
			containerCPU(b, own, m.prevCgroup, now.Sub(m.prevAt))
		}
	}
	// Rates need two samples; the first tick after start only primes them.
	if m.have && st.CPU.Total() >= m.prev.CPU.Total() {
		if !cpuLimited {
			cpuPercent(b, nil, st.CPU.Sub(m.prev.CPU))
		}
		if m.cfg.PerCore && !cpuLimited {
			for i := range st.PerCPU {
				if i < len(m.prev.PerCPU) {
					cpuPercent(b, metric.Labels{"cpu": strconv.Itoa(i)}, st.PerCPU[i].Sub(m.prev.PerCPU[i]))
				}
			}
		}
		if s := now.Sub(m.prevAt).Seconds(); s > 0 {
			b.Add("sys.context_switches_per_s", rate(st.ContextSwitches, m.prev.ContextSwitches, s))
			b.Add("sys.forks_per_s", rate(st.Forks, m.prev.Forks, s))
		}
	}
	m.prev, m.prevAt, m.have = st, now, true
	m.prevCgroup, m.haveCgroup = own, inContainer
	m.oomKills(b, own, inContainer)

	b.Add("cpu.count", float64(len(st.PerCPU)))
	b.Add("sys.procs_running", float64(st.ProcsRunning))
	b.Add("sys.procs_blocked", float64(st.ProcsBlocked))

	if la, err := procfs.ReadLoadAvg(); err == nil {
		b.Add("load.1", la.Load1)
		b.Add("load.5", la.Load5)
		b.Add("load.15", la.Load15)
	}
	if up, err := procfs.ReadUptime(); err == nil {
		b.Add("sys.uptime_s", up.Seconds())
	}

	mem, err := procfs.ReadMeminfo()
	if err != nil {
		return err
	}
	if inContainer && own.MemLimit > 0 && own.MemLimit < mem["MemTotal"] {
		containerMemory(b, own, mem)
		return nil
	}
	total := mem["MemTotal"]
	avail := mem["MemAvailable"]
	if avail == 0 {
		// Pre-3.14 kernels: the classic approximation.
		avail = mem["MemFree"] + mem["Buffers"] + mem["Cached"]
	}
	used := total - min(avail, total)
	b.Add("mem.total_bytes", float64(total))
	b.Add("mem.used_bytes", float64(used))
	b.Add("mem.available_bytes", float64(avail))
	b.Add("mem.free_bytes", float64(mem["MemFree"]))
	b.Add("mem.cached_bytes", float64(mem["Cached"]+mem["SReclaimable"]))
	b.Add("mem.buffers_bytes", float64(mem["Buffers"]))
	b.Add("mem.used_pct", procfs.Pct(used, total))
	addSwap(b, mem["SwapTotal"], mem["SwapTotal"]-min(mem["SwapFree"], mem["SwapTotal"]))
	return nil
}

func addSwap(b *metric.Batch, total, used uint64) {
	b.Add("swap.total_bytes", float64(total))
	b.Add("swap.used_bytes", float64(used))
	if total > 0 {
		b.Add("swap.used_pct", procfs.Pct(used, total))
	}
}

// oomKills adds how many processes the kernel killed for memory since the
// last sample. The counter is as old as the machine (or the container), so
// the first reading only primes it: what died before the agent started is
// not news.
func (m *module) oomKills(b *metric.Batch, own procfs.Cgroup, inContainer bool) {
	kills, ok := own.OOMKills, inContainer
	if !inContainer {
		kills, ok = procfs.ReadOOMKills()
	}
	if ok && m.haveOOM && kills >= m.prevOOM {
		b.Add("mem.oom_kills", float64(kills-m.prevOOM))
	}
	m.prevOOM, m.haveOOM = kills, ok
}

// containerCPU is the share of the container's limit in use. I/O wait and
// steal stay out: the kernel keeps them per machine only.
func containerCPU(b *metric.Batch, cur, prev procfs.Cgroup, since time.Duration) {
	allowed := since.Seconds() * 1e6 * cur.CPUs
	if allowed <= 0 || cur.UsageUsec < prev.UsageUsec {
		return
	}
	p := func(cur, prev uint64) float64 {
		// A burst, or a limit raised between two samples, may go over.
		return min(float64(cur-min(prev, cur))/allowed*100, 100)
	}
	usage := p(cur.UsageUsec, prev.UsageUsec)
	b.Add("cpu.usage_pct", usage)
	b.Add("cpu.user_pct", p(cur.UserUsec, prev.UserUsec))
	b.Add("cpu.system_pct", p(cur.SystemUsec, prev.SystemUsec))
	b.Add("cpu.idle_pct", 100-usage)
}

// containerMemory is memory against the container's limit. Cache the kernel
// takes back before it kills anything does not count as used, the way
// `docker stats` and Kubernetes count it.
func containerMemory(b *metric.Batch, c procfs.Cgroup, machine procfs.Meminfo) {
	used := min(c.MemCurrent-min(c.InactiveFile, c.MemCurrent), c.MemLimit)
	b.Add("mem.total_bytes", float64(c.MemLimit))
	b.Add("mem.used_bytes", float64(used))
	b.Add("mem.available_bytes", float64(c.MemLimit-used))
	b.Add("mem.free_bytes", float64(c.MemLimit-min(c.MemCurrent, c.MemLimit)))
	b.Add("mem.cached_bytes", float64(c.File))
	b.Add("mem.used_pct", procfs.Pct(used, c.MemLimit))

	swap := machine["SwapTotal"]
	if c.HasSwapLimit {
		swap = min(c.SwapLimit, swap)
	}
	addSwap(b, swap, min(c.SwapCurrent, swap))
}

func cpuPercent(b *metric.Batch, l metric.Labels, d procfs.CPUTimes) {
	total := d.Total()
	if total == 0 {
		return
	}
	p := func(v uint64) float64 { return float64(v) / float64(total) * 100 }
	b.Add("cpu.usage_pct", p(total-d.Idle-d.IOWait), l)
	b.Add("cpu.user_pct", p(d.User+d.Nice), l)
	b.Add("cpu.system_pct", p(d.System+d.IRQ+d.SoftIRQ), l)
	b.Add("cpu.iowait_pct", p(d.IOWait), l)
	b.Add("cpu.steal_pct", p(d.Steal), l)
	b.Add("cpu.idle_pct", p(d.Idle), l)
}

func rate(cur, prev uint64, seconds float64) float64 {
	if cur < prev {
		return 0
	}
	return float64(cur-prev) / seconds
}
