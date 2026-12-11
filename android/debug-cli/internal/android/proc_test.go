package android

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// statLine builds a /proc stat line: utime 14, stime 15, priority 18, nice 19, processor 39, policy 41.
func statLine(tid, comm string, utime, stime, nice, cpu, policy string) string {
	return tid + " (" + comm + ") R 1 100 100 0 -1 4194560 100 0 0 0 " + utime + " " + stime + " 0 0 20 " + nice +
		" 8 0 12345 100000 500 18446744073709551615 1 1 0 0 0 0 0 4096 1260 0 0 0 -1 " + cpu + " 0 " + policy + " 0 0 0"
}

func TestParseStat(t *testing.T) {
	ts, err := ParseStat(statLine("1240", "llama (worker) 2)", "250", "50", "-10", "5", "3"))
	if err != nil {
		t.Fatal(err)
	}
	want := TaskStat{Tid: 1240, Name: "llama (worker) 2)", State: "R", Ticks: 300, Priority: 20, Nice: -10, Processor: 5, Policy: 3}
	if ts != want {
		t.Errorf("got %+v\nwant %+v", ts, want)
	}
	if PolicyName(3) != "batch" || PolicyName(7) != "7" {
		t.Error("PolicyName")
	}
	if _, err := ParseStat("garbage"); err == nil {
		t.Error("no error on garbage")
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadProcAndDelta(t *testing.T) {
	root := t.TempDir()
	old := ProcRoot
	ProcRoot = root
	defer func() { ProcRoot = old }()
	base := filepath.Join(root, "100")
	writeFile(t, filepath.Join(base, "status"), "Name:\tcom.turbollm\nVmRSS:\t  204800 kB\n")
	writeFile(t, filepath.Join(base, "cgroup"), "4:cpuset:/top-app\n0::/uid_10234/pid_100\n")
	writeFile(t, filepath.Join(base, "oom_score_adj"), "0\n")
	set := func(tid, comm, ut, cpu string) {
		writeFile(t, filepath.Join(base, "task", tid, "stat"), statLine(tid, comm, ut, "0", "0", cpu, "0")+"\n")
	}
	set("100", "com.turbollm", "10", "0")
	set("101", "llama-worker", "100", "4")
	a, err := ReadProc(100)
	if err != nil {
		t.Fatal(err)
	}
	if a.RSSKB != 204800 || a.Cpuset != "/top-app" || a.OomScoreAdj != "0" || a.Threads != 2 {
		t.Errorf("snapshot %+v", a)
	}
	// One second later: the worker used 95 ticks (95% of a core) on core 6, a new thread 20 ticks.
	set("101", "llama-worker", "195", "6")
	set("102", "llama-worker", "20", "7")
	b, _ := ReadProc(100)
	b.At = a.At.Add(time.Second)
	d := Delta(a, b)
	if len(d.Threads) != 3 || d.Threads[0].Tid != 101 || d.Threads[0].CPUPct != 95 || d.Threads[1].CPUPct != 20 {
		t.Fatalf("delta %+v", d)
	}
	if d.CPUPct != 115 {
		t.Errorf("total %v", d.CPUPct)
	}
	busy := d.Busy(15)
	if got := FormatCores(Cores(busy)); got != "6-7" {
		t.Errorf("cores %q", got)
	}
	if _, err := ReadProc(999); err == nil {
		t.Error("missing pid: no error")
	}
}

func TestFormatCores(t *testing.T) {
	for in, want := range map[string][]int{"-": nil, "3": {3}, "4-7": {4, 5, 6, 7}, "0,2-3,7": {0, 2, 3, 7}} {
		if got := FormatCores(want); got != in {
			t.Errorf("FormatCores(%v) = %q, want %q", want, got, in)
		}
	}
}

func TestSysReaders(t *testing.T) {
	root := t.TempDir()
	old := SysRoot
	SysRoot = root
	defer func() { SysRoot = old }()
	cpu := filepath.Join(root, "devices/system/cpu")
	writeFile(t, filepath.Join(cpu, "cpu0/cpufreq/scaling_cur_freq"), "1800000\n")
	writeFile(t, filepath.Join(cpu, "cpu0/cpufreq/cpuinfo_max_freq"), "2000000\n")
	writeFile(t, filepath.Join(cpu, "cpu1/online"), "0\n")
	f := ReadCPUFreqs()
	if len(f) != 2 || f[0].CurKHz != 1800000 || f[0].MaxKHz != 2000000 || f[1].Online {
		t.Errorf("freqs %+v", f)
	}
	th := filepath.Join(root, "class/thermal")
	writeFile(t, filepath.Join(th, "thermal_zone0/temp"), "41000\n")
	writeFile(t, filepath.Join(th, "thermal_zone0/type"), "battery\n")
	writeFile(t, filepath.Join(th, "thermal_zone1/temp"), "63500\n")
	writeFile(t, filepath.Join(th, "thermal_zone1/type"), "cpu-1-0\n")
	z := ReadThermal()
	if len(z) != 2 || z[0].Type != "cpu-1-0" || z[0].MilliC != 63500 {
		t.Errorf("thermal %+v", z)
	}
}

func TestParsePackageInfo(t *testing.T) {
	out := `Packages:
  Package [com.turbollm] (2b1c3d):
    versionCode=1612 minSdk=26 targetSdk=35
    versionName=1.16.2
    flags=[ DEBUGGABLE HAS_CODE ALLOW_CLEAR_USER_DATA ]
    firstInstallTime=2026-12-01 10:00:00
    lastUpdateTime=2026-12-10 09:30:12
`
	p := parsePackageInfo(out, "com.turbollm")
	if !p.Installed || p.VersionName != "1.16.2" || p.VersionCode != "1612" || p.TargetSdk != "35" || !p.Debuggable ||
		p.LastUpdateTime != "2026-12-10 09:30:12" {
		t.Errorf("%+v", p)
	}
	if q := parsePackageInfo(out, "com.turbollm.test"); q.Installed {
		t.Error("another package read as installed")
	}
	if r := parsePackageInfo("  Package [com.turbollm] (1):\n    flags=[ HAS_CODE ]\n", "com.turbollm"); r.Debuggable {
		t.Error("release read as debuggable")
	}
}
