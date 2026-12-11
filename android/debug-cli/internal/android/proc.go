package android

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ProcRoot and SysRoot are /proc and /sys; tests point them at fixtures.
var (
	ProcRoot = "/proc"
	SysRoot  = "/sys"
)

// ClockTicks is USER_HZ, 100 on every Android kernel.
const ClockTicks = 100

// TaskStat is one thread's line of /proc/<pid>/task/<tid>/stat.
type TaskStat struct {
	Tid       int
	Name      string
	State     string
	Ticks     uint64 // utime + stime
	Priority  int
	Nice      int
	Processor int // the CPU it last ran on
	Policy    int // 0 normal, 1 fifo, 2 rr, 3 batch, 5 idle
}

// ParseStat parses a /proc/<pid>/stat or task stat line. The comm may hold spaces and parentheses: it runs to the
// last ')'.
func ParseStat(line string) (TaskStat, error) {
	var t TaskStat
	open := strings.IndexByte(line, '(')
	closeIdx := strings.LastIndexByte(line, ')')
	if open < 0 || closeIdx < open {
		return t, fmt.Errorf("bad stat line")
	}
	tid, err := strconv.Atoi(strings.TrimSpace(line[:open]))
	if err != nil {
		return t, err
	}
	t.Tid = tid
	t.Name = line[open+1 : closeIdx]
	rest := strings.Fields(line[closeIdx+1:])
	// rest[0] is field 3 (state); field N is rest[N-3].
	field := func(n int) string {
		if n-3 < len(rest) {
			return rest[n-3]
		}
		return ""
	}
	t.State = field(3)
	ut, _ := strconv.ParseUint(field(14), 10, 64)
	st, _ := strconv.ParseUint(field(15), 10, 64)
	t.Ticks = ut + st
	t.Priority, _ = strconv.Atoi(field(18))
	t.Nice, _ = strconv.Atoi(field(19))
	t.Processor, _ = strconv.Atoi(field(39))
	t.Policy, _ = strconv.Atoi(field(41))
	return t, nil
}

// PolicyName names a scheduling policy.
func PolicyName(p int) string {
	switch p {
	case 0:
		return "normal"
	case 1:
		return "fifo"
	case 2:
		return "rr"
	case 3:
		return "batch"
	case 5:
		return "idle"
	}
	return strconv.Itoa(p)
}

// ProcSnapshot is the app process at one instant.
type ProcSnapshot struct {
	Pid         int
	At          time.Time
	Tasks       map[int]TaskStat
	RSSKB       int64
	Threads     int
	Cpuset      string // /proc/<pid>/cpuset, e.g. /top-app
	Cgroups     []string
	OomScoreAdj string
}

// ReadProc reads the process; an error means /proc/<pid> is not visible (not running, or hidden: Termux).
func ReadProc(pid int) (*ProcSnapshot, error) {
	base := filepath.Join(ProcRoot, strconv.Itoa(pid))
	s := &ProcSnapshot{Pid: pid, At: time.Now(), Tasks: map[int]TaskStat{}}
	entries, err := os.ReadDir(filepath.Join(base, "task"))
	if err != nil {
		return nil, fmt.Errorf("cannot read /proc/%d (the app is not running, or this shell cannot see other apps' processes: run tdbg from `adb shell`): %w", pid, err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(base, "task", e.Name(), "stat"))
		if err != nil {
			continue
		}
		if t, err := ParseStat(strings.TrimSpace(string(raw))); err == nil {
			s.Tasks[t.Tid] = t
		}
	}
	s.Threads = len(s.Tasks)
	if raw, err := os.ReadFile(filepath.Join(base, "status")); err == nil {
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(l, "VmRSS:") {
				f := strings.Fields(l)
				if len(f) >= 2 {
					s.RSSKB, _ = strconv.ParseInt(f[1], 10, 64)
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(base, "cpuset")); err == nil {
		s.Cpuset = strings.TrimSpace(string(raw))
	}
	if raw, err := os.ReadFile(filepath.Join(base, "cgroup")); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if l != "" {
				s.Cgroups = append(s.Cgroups, l)
			}
		}
	}
	if s.Cpuset == "" {
		for _, l := range s.Cgroups {
			if parts := strings.SplitN(l, ":", 3); len(parts) == 3 && strings.Contains(parts[1], "cpuset") {
				s.Cpuset = parts[2]
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(base, "oom_score_adj")); err == nil {
		s.OomScoreAdj = strings.TrimSpace(string(raw))
	}
	return s, nil
}

// OomLabel names Android's oom_score_adj bands (ProcessList.java).
func OomLabel(adj string) string {
	n, err := strconv.Atoi(adj)
	if err != nil {
		return "?"
	}
	switch {
	case n < 0:
		return "system/persistent"
	case n == 0:
		return "foreground (on screen)"
	case n < 200:
		return "visible"
	case n < 300:
		return "perceptible (foreground service)"
	case n < 400:
		return "backup"
	case n < 500:
		return "heavy-weight"
	case n < 600:
		return "service"
	case n < 700:
		return "home"
	case n < 800:
		return "previous"
	case n < 900:
		return "service-b"
	default:
		return "cached (freezable)"
	}
}

// ThreadLoad is one thread's CPU use between two snapshots.
type ThreadLoad struct {
	TaskStat
	CPUPct float64 // 100 = one full core
}

// ProcDelta is the process's CPU use between two snapshots.
type ProcDelta struct {
	Seconds float64
	CPUPct  float64 // sum over threads, 100 per busy core
	Threads []ThreadLoad
}

// Delta computes per-thread CPU use from prev to cur (threads that appeared count from zero).
func Delta(prev, cur *ProcSnapshot) ProcDelta {
	d := ProcDelta{Seconds: cur.At.Sub(prev.At).Seconds()}
	if d.Seconds <= 0 {
		return d
	}
	for tid, t := range cur.Tasks {
		var before uint64
		if p, ok := prev.Tasks[tid]; ok {
			before = p.Ticks
		}
		if t.Ticks < before {
			before = t.Ticks
		}
		pct := float64(t.Ticks-before) / ClockTicks / d.Seconds * 100
		d.CPUPct += pct
		d.Threads = append(d.Threads, ThreadLoad{TaskStat: t, CPUPct: pct})
	}
	sort.Slice(d.Threads, func(i, j int) bool {
		if d.Threads[i].CPUPct != d.Threads[j].CPUPct {
			return d.Threads[i].CPUPct > d.Threads[j].CPUPct
		}
		return d.Threads[i].Tid < d.Threads[j].Tid
	})
	return d
}

// Busy is the threads above minPct.
func (d ProcDelta) Busy(minPct float64) []ThreadLoad {
	var out []ThreadLoad
	for _, t := range d.Threads {
		if t.CPUPct >= minPct {
			out = append(out, t)
		}
	}
	return out
}

// Cores is the sorted, distinct CPUs the given threads last ran on.
func Cores(ts []ThreadLoad) []int {
	seen := map[int]bool{}
	var out []int
	for _, t := range ts {
		if !seen[t.Processor] {
			seen[t.Processor] = true
			out = append(out, t.Processor)
		}
	}
	sort.Ints(out)
	return out
}

// CPUFreq is one core's clock.
type CPUFreq struct {
	CPU    int
	CurKHz int64
	MaxKHz int64
	Online bool
}

// ReadCPUFreqs reads every core's scaling_cur_freq and cpuinfo_max_freq.
func ReadCPUFreqs() []CPUFreq {
	var out []CPUFreq
	for cpu := 0; cpu < 64; cpu++ {
		dir := filepath.Join(SysRoot, "devices/system/cpu", "cpu"+strconv.Itoa(cpu))
		if _, err := os.Stat(dir); err != nil {
			break
		}
		f := CPUFreq{CPU: cpu, Online: true}
		if raw, err := os.ReadFile(filepath.Join(dir, "online")); err == nil {
			f.Online = strings.TrimSpace(string(raw)) != "0"
		}
		f.CurKHz = readInt(filepath.Join(dir, "cpufreq/scaling_cur_freq"))
		f.MaxKHz = readInt(filepath.Join(dir, "cpufreq/cpuinfo_max_freq"))
		out = append(out, f)
	}
	return out
}

// ThermalZone is one /sys/class/thermal zone.
type ThermalZone struct {
	Name   string
	Type   string
	MilliC int64
}

// ReadThermal reads every readable thermal zone, hottest first.
func ReadThermal() []ThermalZone {
	matches, _ := filepath.Glob(filepath.Join(SysRoot, "class/thermal/thermal_zone*"))
	var out []ThermalZone
	for _, m := range matches {
		raw, err := os.ReadFile(filepath.Join(m, "temp"))
		if err != nil {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || v <= 0 {
			continue
		}
		typ := ""
		if t, err := os.ReadFile(filepath.Join(m, "type")); err == nil {
			typ = strings.TrimSpace(string(t))
		}
		out = append(out, ThermalZone{Name: filepath.Base(m), Type: typ, MilliC: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MilliC > out[j].MilliC })
	return out
}

func readInt(p string) int64 {
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return v
}

// FormatCores renders a core list compactly: 4-7 or 0,4,5.
func FormatCores(cores []int) string {
	if len(cores) == 0 {
		return "-"
	}
	var parts []string
	start, prev := cores[0], cores[0]
	flush := func() {
		if start == prev {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
	}
	for _, c := range cores[1:] {
		if c == prev+1 {
			prev = c
			continue
		}
		flush()
		start, prev = c, c
	}
	flush()
	return strings.Join(parts, ",")
}
