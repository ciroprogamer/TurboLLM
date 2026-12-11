// Package cli is tdbg's commands. Each one drives the installed app through its own daemon, with the requests the
// app's web UI sends (see internal/client and internal/chat), and reads the device with its own tools.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/client"
	"turbollm.dev/tdbg/internal/config"
)

// Version is set at build time (-X).
var Version = "dev"

// DaemonPort is the daemon's port inside the app (MainActivity.kt ANDROID_DAEMON_PORT).
const DaemonPort = 7000

// Env is one run's shared state: global options, the daemon client, the app.
type Env struct {
	Package      string
	Host         string
	Port         int
	Key          string
	JSON         bool
	Interval     time.Duration
	Verbose      bool
	TraceHTTP    bool
	NoForeground bool

	Out io.Writer
	Err io.Writer

	cfg     config.Config
	cfgPath string
	client  *client.Client
}

// App is the app under test.
func (e *Env) App() android.App { return android.App{Package: e.Package} }

// Client is the daemon client, built once the flags are known.
func (e *Env) Client() *client.Client {
	if e.client == nil {
		e.client = client.New(fmt.Sprintf("http://%s:%d", e.Host, e.Port), e.Key, Version)
		e.client.Verbose = e.Verbose
		e.client.TraceBodies = e.TraceHTTP
		e.client.Trace = e.Err
	}
	return e.client
}

// globals registers the global flags on a command's flag set, so they are accepted before or after the command.
func (e *Env) globals(fs *flag.FlagSet) {
	fs.StringVar(&e.Package, "package", e.Package, "the app's package (a -PturbollmApplicationIdSuffix=.test build is com.turbollm.test)")
	fs.StringVar(&e.Host, "host", e.Host, "the daemon's address")
	fs.IntVar(&e.Port, "port", e.Port, "the daemon's port")
	fs.StringVar(&e.Key, "key", e.Key, "API key (default: $TDBG_KEY, else the one saved by `tdbg login`)")
	fs.BoolVar(&e.JSON, "json", e.JSON, "print raw JSON / JSON lines")
	fs.DurationVar(&e.Interval, "interval", e.Interval, "live report interval")
	fs.BoolVar(&e.Verbose, "v", e.Verbose, "log every HTTP request with its status and time")
	fs.BoolVar(&e.TraceHTTP, "trace-http", e.TraceHTTP, "log every HTTP request and response with headers and bodies (the key redacted)")
	fs.BoolVar(&e.NoForeground, "no-foreground", e.NoForeground, "do not bring the app to the front before chat/perf/load")
}

// flags is a command's flag set with the globals on it.
func (e *Env) flags(name, usage string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(e.Err)
	e.globals(fs)
	fs.Usage = func() {
		fmt.Fprintf(e.Err, "usage: tdbg %s\n\nflags:\n", usage)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses flags anywhere among the arguments (Go's flag stops at the first positional one), "--" ending flags.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		// fs.Parse consumed a "--" itself if it was before the first positional; handle a later one here.
		if rest[0] == "--" {
			return append(pos, rest[1:]...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// Main runs tdbg with args (without the program name) and returns the exit code.
func Main(args []string) int {
	e := &Env{Package: "com.turbollm", Host: "127.0.0.1", Port: DaemonPort, Interval: 500 * time.Millisecond, Out: os.Stdout, Err: os.Stderr}
	if cfg, p, err := config.Load(); err == nil {
		e.cfg, e.cfgPath = cfg, p
		if cfg.Package != "" {
			e.Package = cfg.Package
		}
		if cfg.Port != 0 {
			e.Port = cfg.Port
		}
		e.Key = cfg.Key
	}
	if k := os.Getenv("TDBG_KEY"); k != "" {
		e.Key = k
	}
	if p := os.Getenv("TDBG_PACKAGE"); p != "" {
		e.Package = p
	}
	if p := os.Getenv("TDBG_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			e.Port = n
		}
	}

	// Global flags before the command.
	pre := e.flags("tdbg", "[global flags] <command> [args]")
	pre.Usage = func() { usage(e.Err) }
	if err := pre.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args = pre.Args()
	if len(args) == 0 {
		usage(e.Err)
		return 2
	}
	name, rest := args[0], args[1:]
	cmd, ok := commands()[name]
	if !ok {
		if name == "help" || name == "-h" || name == "--help" {
			if len(rest) > 0 {
				if c, ok := commands()[rest[0]]; ok {
					fmt.Fprintln(e.Out, c.help)
					return 0
				}
			}
			usage(e.Out)
			return 0
		}
		if name == "version" {
			fmt.Fprintln(e.Out, "tdbg", Version)
			return 0
		}
		fmt.Fprintf(e.Err, "tdbg: unknown command %q (tdbg help)\n", name)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := cmd.run(ctx, e, rest)
	if err == nil {
		return 0
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ue usageError
	if errors.As(err, &ue) {
		fmt.Fprintln(e.Err, "tdbg:", ue.msg)
		return 2
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	fmt.Fprintln(e.Err, "tdbg:", explain(e, err))
	return 1
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// explain adds what to do about the common failures.
func explain(e *Env, err error) string {
	msg := err.Error()
	var ae *client.APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Status == 401 || (ae.Status == 403 && ae.Code == "api_key_required"):
			if e.Key == "" {
				return msg + "\n  no API key: create one in the app (Customize → Connect → API keys → New key), then run `tdbg login <key>`"
			}
			return msg + "\n  the key was refused: it may have been revoked in the app; create a new one and run `tdbg login <key>`"
		case ae.Code == "engine_running":
			return msg + "\n  a model is loaded: `tdbg engines use <id> --stop` ejects it first (or `tdbg unload`)"
		}
		return msg
	}
	if client.Unreachable(err) {
		return msg + fmt.Sprintf("\n  nothing answers on %s:%d: is the app running? `tdbg app start` launches it (the daemon starts with the app's main screen)", e.Host, e.Port)
	}
	return msg
}

type command struct {
	run   func(ctx context.Context, e *Env, args []string) error
	short string
	help  string
}

func commands() map[string]command {
	return map[string]command{
		"login":          {runLogin, "save an API key (create it in the app: Customize → Connect → API keys)", helpLogin},
		"logout":         {runLogout, "forget the saved key", "tdbg logout"},
		"whoami":         {runWhoami, "check the key and the connection", "tdbg whoami"},
		"app":            {runApp, "app status|start|restart|stop: the installed app's process", helpApp},
		"status":         {runStatus, "the daemon's status (engine, model, live generation, stats)", helpStatus},
		"models":         {runModels, "list the model library", helpModels},
		"model":          {runModel, "one model's detail: resolved load profile, saved settings, fit", helpModel},
		"load":           {runLoad, "load a model the way the app's model dialog does, with live progress", helpLoad},
		"unload":         {runUnload, "unload (eject) the model", "tdbg unload [modelKey]"},
		"restart-engine": {runRestartEngine, "restart the engine with the loaded model", "tdbg restart-engine"},
		"profile":        {runProfile, "get/set/reset a model's saved load settings", helpProfile},
		"settings":       {runSettings, "get/set the app's settings", helpSettings},
		"engines":        {runEngines, "list engines / select one", helpEngines},
		"chat":           {runChat, "chat through the app's own chat pipeline, with a live t/s meter", helpChat},
		"perf":           {runPerf, "repeat a turn N times through the chat pipeline and summarize the speeds", helpPerf},
		"bench":          {runBench, "the app's auto-tune benchmark (spawned llama-server only)", helpBench},
		"watch":          {runWatch, "live dashboard: status, generation, process, clocks, thermal", helpWatch},
		"events":         {runEvents, "the daemon's live invalidation events (SSE)", "tdbg events"},
		"logs":           {runLogs, "logs engine|requests|daemon|llama", helpLogs},
		"logcat":         {runLogcat, "the app's logcat (TurboLLM, TurboLLMSdk, turbollm-llama)", helpLogcat},
		"proc":           {runProc, "the app process: threads, CPU, cores, cpuset, clocks, thermal", helpProc},
		"hw":             {runHW, "the daemon's hardware view (hwstats, sysinfo)", "tdbg hw [--watch]"},
		"conv":           {runConv, "conversations: list|show|rm|export", helpConv},
		"downloads":      {runDownloads, "downloads: list|add|pause|resume|cancel|rm", helpDownloads},
		"engine-direct":  {runEngineDirect, "read-only GETs to the in-app llama-server (debug builds)", helpEngineDirect},
		"api":            {runAPI, "any daemon route: tdbg api GET /api/v1/status", helpAPI},
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `tdbg %s — terminal debugger for the TurboLLM Android app (com.turbollm)

Runs on the phone (adb shell, or Termux) and drives the installed app's own daemon with the
requests the app's UI sends: everything runs inside the app process, as it does when you
use the app.

  adb push tdbg /data/local/tmp/tdbg && adb shell chmod 755 /data/local/tmp/tdbg
  adb shell /data/local/tmp/tdbg login tllm-…     (key from Customize → Connect → API keys)
  adb shell -t /data/local/tmp/tdbg chat "hello"

commands:
`, Version)
	cmds := commands()
	names := make([]string, 0, len(cmds))
	for n := range cmds {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-15s %s\n", n, cmds[n].short)
	}
	fmt.Fprint(w, `
global flags (anywhere on the line):
  --package com.turbollm   --port 7000   --key tllm-…   --json   --interval 500ms
  -v (log requests)   --trace-http (requests with bodies)   --no-foreground

tdbg help <command> for a command's own flags and examples.
`)
}

// printJSON prints v indented.
func (e *Env) printJSON(v any) error {
	enc := json.NewEncoder(e.Out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// printRaw prints raw JSON indented.
func (e *Env) printRaw(raw []byte) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		_, err := e.Out.Write(raw)
		return err
	}
	return e.printJSON(v)
}

// get GETs a JSON path into a generic value.
func (e *Env) get(ctx context.Context, path string) (map[string]any, error) {
	var out map[string]any
	err := e.Client().Get(ctx, path, &out)
	return out, err
}

// needKey fails early, with the way to get one, when there is no key at all.
func (e *Env) needKey() error {
	if e.Key == "" {
		return errors.New("no API key: create one in the app (Customize → Connect → API keys → New key), then run `tdbg login <key>`, or pass --key / set $TDBG_KEY")
	}
	return nil
}

// foreground brings the app to the front (unless --no-foreground), so it is scheduled like an app on screen, the way
// a user chatting in it has it. It reports what it found.
func (e *Env) foreground(ctx context.Context) {
	if e.NoForeground {
		return
	}
	if awake, state, ok := android.ScreenAwake(ctx); ok && !awake {
		fmt.Fprintf(e.Err, "warning: the screen is %s: the app runs as it does with the screen off (background scheduling, lower clocks), not as it does while you use it. Wake the phone for comparable numbers.\n", strings.ToLower(state))
	}
	if top := android.ResumedActivity(ctx); top != "" && strings.HasPrefix(top, e.Package+"/") {
		return
	}
	if _, err := e.App().Start(ctx); err != nil {
		fmt.Fprintf(e.Err, "warning: could not bring the app to the front (%v); it may be scheduled as a background app\n", err)
	}
}

// str reads a string field of a decoded JSON object.
func str(m map[string]any, keys ...string) string {
	v, ok := dig(m, keys...)
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// num reads a number field.
func num(m map[string]any, keys ...string) (float64, bool) {
	v, ok := dig(m, keys...)
	if !ok {
		return 0, false
	}
	f, ok := v.(float64)
	return f, ok
}

func dig(m map[string]any, keys ...string) (any, bool) {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = mm[k]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
