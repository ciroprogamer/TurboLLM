// Package android reads and drives the installed app with the device's own tools (am, pidof, dumpsys, logcat,
// run-as) and /proc. Nothing here changes how the app runs: `am start` is the launcher's own intent, the rest only
// reads.
//
// Under `adb shell` (uid shell) all of it works: the shell user is in the readproc and log groups. Under Termux, other
// apps' /proc entries and logs are hidden; those parts say so instead of failing silently.
package android

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MainActivity is the app's launcher activity, the only component that starts the daemon (MainActivity.onCreate).
const MainActivity = "com.turbollm.app.MainActivity"

// App is the installed app under test.
type App struct {
	Package string
}

// Component is the launcher activity of this package (a `.test` build has its own package, same activity class).
func (a App) Component() string { return a.Package + "/" + MainActivity }

// Run runs a device tool and returns its stdout. A missing tool is reported as such.
func Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("%s is not available here (run tdbg from `adb shell`)", name)
		}
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, msg)
	}
	return out.String(), nil
}

// Pid is the app's main process id (the package name is its process name), or 0 when it is not running.
func (a App) Pid(ctx context.Context) int {
	if out, err := Run(ctx, "pidof", a.Package); err == nil {
		for _, f := range strings.Fields(out) {
			if p, err := strconv.Atoi(f); err == nil {
				return p
			}
		}
	}
	// pidof may be missing or the shell may not see other apps: scan /proc for the exact cmdline.
	return scanPid(ProcRoot, a.Package)
}

func scanPid(root, name string) int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(fmt.Sprintf("%s/%d/cmdline", root, pid))
		if err != nil {
			continue
		}
		if string(bytes.TrimRight(bytes.SplitN(raw, []byte{0}, 2)[0], "\x00")) == name {
			return pid
		}
	}
	return 0
}

// Start launches (or brings to the front) the app with the launcher's own intent: `am start -W -n pkg/activity`.
// With a live process this only brings it to the front: Node starts once per process (MainActivity nodeStarted).
func (a App) Start(ctx context.Context) (string, error) {
	return Run(ctx, "am", "start", "-W", "-n", a.Component(),
		"-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER")
}

// ForceStop ends the app process (`am force-stop`): the daemon, its engines and any reply die with it.
func (a App) ForceStop(ctx context.Context) error {
	_, err := Run(ctx, "am", "force-stop", a.Package)
	return err
}

// PackageInfo is what `dumpsys package` says about the install.
type PackageInfo struct {
	VersionName    string
	VersionCode    string
	Debuggable     bool
	LastUpdateTime string
	FirstInstall   string
	TargetSdk      string
	Installed      bool
}

var (
	reVersionName = regexp.MustCompile(`versionName=(\S+)`)
	reVersionCode = regexp.MustCompile(`versionCode=(\d+)`)
	reTargetSdk   = regexp.MustCompile(`targetSdk=(\d+)`)
	reLastUpdate  = regexp.MustCompile(`lastUpdateTime=([^\n]+)`)
	reFirst       = regexp.MustCompile(`firstInstallTime=([^\n]+)`)
	rePkgFlags    = regexp.MustCompile(`(?m)^\s*(?:pkgFlags|flags)=\[([^\]]*)\]`)
)

// Package reads `dumpsys package <pkg>`.
func (a App) PackageInfo(ctx context.Context) (PackageInfo, error) {
	out, err := Run(ctx, "dumpsys", "package", a.Package)
	if err != nil {
		return PackageInfo{}, err
	}
	return parsePackageInfo(out, a.Package), nil
}

func parsePackageInfo(out, pkg string) PackageInfo {
	var p PackageInfo
	p.Installed = strings.Contains(out, "Package ["+pkg+"]")
	if m := reVersionName.FindStringSubmatch(out); m != nil {
		p.VersionName = m[1]
	}
	if m := reVersionCode.FindStringSubmatch(out); m != nil {
		p.VersionCode = m[1]
	}
	if m := reTargetSdk.FindStringSubmatch(out); m != nil {
		p.TargetSdk = m[1]
	}
	if m := reLastUpdate.FindStringSubmatch(out); m != nil {
		p.LastUpdateTime = strings.TrimSpace(m[1])
	}
	if m := reFirst.FindStringSubmatch(out); m != nil {
		p.FirstInstall = strings.TrimSpace(m[1])
	}
	for _, m := range rePkgFlags.FindAllStringSubmatch(out, -1) {
		if strings.Contains(m[1], "DEBUGGABLE") {
			p.Debuggable = true
		}
	}
	return p
}

// ScreenAwake reads `dumpsys power` (mWakefulness=Awake). ok is false when it could not be read.
func ScreenAwake(ctx context.Context) (awake bool, state string, ok bool) {
	out, err := Run(ctx, "dumpsys", "power")
	if err != nil {
		return false, "", false
	}
	m := regexp.MustCompile(`mWakefulness=(\w+)`).FindStringSubmatch(out)
	if m == nil {
		return false, "", false
	}
	return m[1] == "Awake", m[1], true
}

// ResumedActivity is the activity on top of the screen (`dumpsys activity activities`), "" when unknown.
func ResumedActivity(ctx context.Context) string {
	out, err := Run(ctx, "dumpsys", "activity", "activities")
	if err != nil {
		return ""
	}
	re := regexp.MustCompile(`(?:topResumedActivity|mResumedActivity|ResumedActivity)[:=]\s*ActivityRecord\{[^ ]+ [^ ]+ ([^ }]+)`)
	if m := re.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// ThermalStatus is `dumpsys thermalservice`'s "Thermal Status: N" (0 none … 6 shutdown), -1 when unknown.
func ThermalStatus(ctx context.Context) int {
	out, err := Run(ctx, "dumpsys", "thermalservice")
	if err != nil {
		return -1
	}
	m := regexp.MustCompile(`Thermal Status: (\d+)`).FindStringSubmatch(out)
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// ThermalStatusName is PowerManager's name for a thermal status.
func ThermalStatusName(n int) string {
	names := []string{"none", "light", "moderate", "severe", "critical", "emergency", "shutdown"}
	if n >= 0 && n < len(names) {
		return names[n]
	}
	return "unknown"
}

// RunAs reads a file of the app's private data with `run-as` (debuggable builds only). path is relative to the app's
// data directory (files/daemon.log, cache/turbollm/llama-engine.log).
func (a App) RunAs(ctx context.Context, args ...string) (string, error) {
	out, err := Run(ctx, "run-as", append([]string{a.Package}, args...)...)
	if err != nil && strings.Contains(err.Error(), "not debuggable") {
		return "", fmt.Errorf("%s is a release (non-debuggable) build: its private files can only be read from a debug build (run-as refuses)", a.Package)
	}
	return out, err
}

// SDKServer is the in-app SDK server's address and token, as a debuggable build logs them once per process
// (MainActivity.logSdkServerInDebugBuilds: "sdk-server <baseUrl> <token>", tag TurboLLMSdk).
type SDKServer struct {
	URL   string
	Token string
}

// FindSDKServer reads the newest sdk-server line for the app's current process from the logcat buffer.
func (a App) FindSDKServer(ctx context.Context) (SDKServer, error) {
	pid := a.Pid(ctx)
	args := []string{"-d", "-v", "brief", "-s", "TurboLLMSdk:I"}
	if pid > 0 {
		args = append(args, "--pid="+strconv.Itoa(pid))
	}
	out, err := Run(ctx, "logcat", args...)
	if err != nil {
		return SDKServer{}, err
	}
	var found SDKServer
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	re := regexp.MustCompile(`sdk-server (http://\S+) ([0-9a-fA-F]+)`)
	for sc.Scan() {
		if m := re.FindStringSubmatch(sc.Text()); m != nil {
			found = SDKServer{URL: m[1], Token: m[2]}
		}
	}
	if found.URL == "" {
		return found, errors.New("no `sdk-server <url> <token>` line for the app's process in logcat: only a debuggable build logs it, " +
			"once per process at start (restart the app with `tdbg app restart` if the log buffer rotated), " +
			"or pass --sdk-url and --sdk-token")
	}
	return found, nil
}

// WaitFor polls f every step until it returns true or the timeout passes.
func WaitFor(ctx context.Context, timeout, step time.Duration, f func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(step):
		}
	}
}
