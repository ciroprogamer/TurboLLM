package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/client"
	"turbollm.dev/tdbg/internal/config"
	"turbollm.dev/tdbg/internal/kv"
)

const helpLogin = `tdbg login <key>

Saves an API key for the app's daemon. Create it in the app: Customize → Connect → API keys →
New key (it is shown once). The key is checked against the running app (GET /api/v1/keys) and
stored 0600 in the first writable of $TDBG_HOME, $HOME/.config/tdbg, /data/local/tmp/.tdbg.
$TDBG_KEY or --key override it for one run. Revoking the key in the app ends its access.`

func runLogin(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("login", "login <key>")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: tdbg login <key>")
	}
	key := strings.TrimSpace(pos[0])
	if !strings.HasPrefix(key, "tllm-") {
		fmt.Fprintln(e.Err, "warning: TurboLLM keys start with tllm-")
	}
	e.Key = key
	e.client = nil
	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	verr := e.Client().Get(ctx, "/api/v1/keys", &keys)
	switch {
	case verr == nil:
		name := ""
		for _, k := range keys.Keys {
			if p := str(k, "prefix"); p != "" && strings.HasPrefix(key, p) {
				name = str(k, "name")
			}
		}
		if name != "" {
			fmt.Fprintf(e.Out, "key accepted by the app's daemon (key %q)\n", name)
		} else {
			fmt.Fprintln(e.Out, "key accepted by the app's daemon")
		}
	case client.Unreachable(verr):
		fmt.Fprintf(e.Err, "warning: could not check the key, nothing answers on %s:%d (the app is not running?); saving it anyway\n", e.Host, e.Port)
	default:
		return verr
	}
	cfg := e.cfg
	cfg.Key = key
	if e.Package != "com.turbollm" {
		cfg.Package = e.Package
	}
	if e.Port != DaemonPort {
		cfg.Port = e.Port
	}
	p, err := config.Save(cfg)
	if err != nil {
		return fmt.Errorf("saving %s: %w", p, err)
	}
	fmt.Fprintln(e.Out, "saved to", p)
	return nil
}

func runLogout(ctx context.Context, e *Env, args []string) error {
	cfg := e.cfg
	cfg.Key = ""
	p, err := config.Save(cfg)
	if err != nil {
		return err
	}
	fmt.Fprintln(e.Out, "key removed from", p)
	return nil
}

func runWhoami(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("whoami", "whoami")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	var hz map[string]any
	if err := e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true}, &hz); err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "daemon:   %s:%d  version %s  pid %s\n", e.Host, e.Port, str(hz, "version"), str(hz, "pid"))
	fmt.Fprintf(e.Out, "package:  %s\n", e.Package)
	src := "saved (" + e.cfgPath + ")"
	if os.Getenv("TDBG_KEY") != "" {
		src = "$TDBG_KEY"
	}
	if e.Key == "" {
		fmt.Fprintln(e.Out, "key:      none — create one in the app (Customize → Connect → API keys) and run tdbg login <key>")
		return nil
	}
	fmt.Fprintf(e.Out, "key:      %s… from %s\n", e.Key[:min(len(e.Key), 9)], src)
	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := e.Client().Get(ctx, "/api/v1/keys", &keys); err != nil {
		return err
	}
	for _, k := range keys.Keys {
		if p := str(k, "prefix"); p != "" && strings.HasPrefix(e.Key, p) {
			fmt.Fprintf(e.Out, "          accepted: %q, created %s, last used %s\n", str(k, "name"), str(k, "createdAt"), str(k, "lastUsedAt"))
			return nil
		}
	}
	fmt.Fprintln(e.Out, "          accepted")
	return nil
}

const helpApp = `tdbg app status|start|restart|stop

  status   the install (version, debuggable), the process (pid, cpuset, oom band), the screen,
           the activity on top, and whether the daemon answers
  start    launch the app as the launcher does (am start -W -n com.turbollm/...MainActivity)
           and wait for its daemon; with the app running, it only comes to the front
  restart  am force-stop, then start: a fresh process, a fresh daemon (Node starts once per
           process), the model reloaded as the app reloads it at start
  stop     am force-stop`

func runApp(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("app", "app status|start|restart|stop")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long start/restart wait for the daemon")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	sub := "status"
	if len(pos) > 0 {
		sub = pos[0]
	}
	app := e.App()
	switch sub {
	case "status":
		return appStatus(ctx, e)
	case "stop":
		if err := app.ForceStop(ctx); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "stopped", app.Package)
		return nil
	case "restart":
		if err := app.ForceStop(ctx); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "stopped", app.Package)
		android.WaitFor(ctx, 5*time.Second, 200*time.Millisecond, func() bool { return app.Pid(ctx) == 0 })
		fallthrough
	case "start":
		out, err := app.Start(ctx)
		if err != nil {
			return err
		}
		if e.Verbose {
			fmt.Fprint(e.Err, out)
		}
		fmt.Fprintf(e.Out, "started %s, waiting for its daemon on %s:%d", app.Component(), e.Host, e.Port)
		t0 := time.Now()
		ok := android.WaitFor(ctx, *timeout, 500*time.Millisecond, func() bool {
			fmt.Fprint(e.Out, ".")
			var hz map[string]any
			return e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true, Timeout: 2 * time.Second}, &hz) == nil
		})
		fmt.Fprintln(e.Out)
		if !ok {
			return fmt.Errorf("the daemon did not answer within %s (tdbg logcat --all, or tdbg logs daemon on a debug build)", *timeout)
		}
		fmt.Fprintf(e.Out, "daemon up after %.1fs (pid %d)\n", time.Since(t0).Seconds(), app.Pid(ctx))
		return nil
	}
	return usagef("app: unknown subcommand %q", sub)
}

func appStatus(ctx context.Context, e *Env) error {
	app := e.App()
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	defer w.Flush()
	info, err := app.PackageInfo(ctx)
	if err != nil {
		fmt.Fprintf(w, "install:\t%v\n", err)
	} else if !info.Installed {
		fmt.Fprintf(w, "install:\t%s is not installed\n", app.Package)
	} else {
		dbg := "release (not debuggable: run-as, logs daemon/llama and engine-direct unavailable)"
		if info.Debuggable {
			dbg = "debuggable"
		}
		fmt.Fprintf(w, "install:\t%s %s (versionCode %s, targetSdk %s), %s\n", app.Package, info.VersionName, info.VersionCode, info.TargetSdk, dbg)
		fmt.Fprintf(w, "updated:\t%s\n", info.LastUpdateTime)
	}
	pid := app.Pid(ctx)
	if pid == 0 {
		fmt.Fprintf(w, "process:\tnot running (tdbg app start)\n")
	} else {
		fmt.Fprintf(w, "process:\tpid %d\n", pid)
		if snap, err := android.ReadProc(pid); err == nil {
			fmt.Fprintf(w, "scheduling:\tcpuset %s, oom_score_adj %s (%s), %d threads, RSS %.0f MiB\n",
				orDash(snap.Cpuset), snap.OomScoreAdj, android.OomLabel(snap.OomScoreAdj), snap.Threads, float64(snap.RSSKB)/1024)
		} else {
			fmt.Fprintf(w, "scheduling:\t%v\n", err)
		}
	}
	if awake, state, ok := android.ScreenAwake(ctx); ok {
		note := ""
		if !awake {
			note = " (the app is scheduled as with the screen off)"
		}
		fmt.Fprintf(w, "screen:\t%s%s\n", state, note)
	}
	if top := android.ResumedActivity(ctx); top != "" {
		fmt.Fprintf(w, "on top:\t%s\n", top)
	}
	if ts := android.ThermalStatus(ctx); ts >= 0 {
		fmt.Fprintf(w, "thermal:\t%d (%s)\n", ts, android.ThermalStatusName(ts))
	}
	var hz map[string]any
	if err := e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true, Timeout: 3 * time.Second}, &hz); err != nil {
		fmt.Fprintf(w, "daemon:\tnot answering on %s:%d\n", e.Host, e.Port)
	} else {
		fmt.Fprintf(w, "daemon:\t%s:%d version %s\n", e.Host, e.Port, str(hz, "version"))
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

const helpStatus = `tdbg status [--watch]

GET /api/v1/status: the engine (state, id, kind, pid, port), the loaded model, the live
generation (phase, pct, output tokens), the session's engine stats (average prompt and
generation t/s), auto-tune, downloads. --json for everything; --watch redraws every --interval.`

func runStatus(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("status", "status [--watch]")
	watch := fs.Bool("watch", false, "redraw every --interval")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	if !*watch {
		return printStatus(ctx, e)
	}
	for {
		if isTTY(e.Out) {
			fmt.Fprint(e.Out, "\x1b[H\x1b[2J")
		}
		if err := printStatus(ctx, e); err != nil {
			fmt.Fprintln(e.Err, explain(e, err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.Interval):
		}
	}
}

func printStatus(ctx context.Context, e *Env) error {
	var raw []byte
	if err := e.Client().Get(ctx, "/api/v1/status", &raw); err != nil {
		return err
	}
	if e.JSON {
		return e.printRaw(raw)
	}
	var st map[string]any
	json.Unmarshal(raw, &st)
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	defer w.Flush()
	eng := obj(st["engine"])
	fmt.Fprintf(w, "daemon:\t%s, up %ss\n", str(st, "version"), str(st, "uptimeSec"))
	fmt.Fprintf(w, "engine:\t%s (%s, kind %s) %s", str(eng, "name"), str(eng, "id"), str(eng, "kind"), strings.ToUpper(str(eng, "state")))
	if p := str(eng, "pid"); p != "" {
		fmt.Fprintf(w, " pid %s", p)
	}
	if p := str(eng, "port"); p != "" {
		fmt.Fprintf(w, " port %s", p)
	}
	if s := str(eng, "servingName"); s != "" {
		fmt.Fprintf(w, " serving %s (%s)", s, str(eng, "servingKind"))
	}
	fmt.Fprintln(w)
	if er := obj(eng["error"]); er != nil {
		fmt.Fprintf(w, "engine error:\t%s: %s\n", str(er, "code"), str(er, "message"))
		for _, l := range list(er["logTail"]) {
			fmt.Fprintf(w, "\t  %v\n", l)
		}
	}
	if m := obj(st["model"]); m != nil {
		fmt.Fprintf(w, "model:\t%s  %s  key %s  ctx %s", str(m, "name"), str(m, "quant"), str(m, "key"), str(m, "ctx"))
		if v, ok := num(m, "loadElapsedMs"); ok && v > 0 {
			fmt.Fprintf(w, "  loaded in %.0fms", v)
		}
		fmt.Fprintln(w)
	} else {
		fmt.Fprintf(w, "model:\tnone loaded (last: %s on %s)\n", orDash(str(st, "lastLoaded", "modelKey")), orDash(str(st, "lastLoaded", "engineId")))
	}
	if lg := obj(st["liveGeneration"]); lg != nil {
		fmt.Fprintf(w, "generating:\tphase %s, pct %s, output tokens %s\n", str(lg, "phase"), str(lg, "pct"), str(lg, "outputTokens"))
	}
	if es := obj(st["engineStats"]); es != nil {
		fmt.Fprintf(w, "session stats:\t%s requests, %s in / %s out tokens, avg prompt %s t/s, avg gen %s t/s, active %s\n",
			str(es, "requests"), str(es, "inputTokens"), str(es, "outputTokens"), fmtNum(es, "avgPromptTps"), fmtNum(es, "avgGenTps"), str(es, "activeRequests"))
	}
	if b := obj(st["bench"]); b != nil && (b["running"] == true || b["done"] == true) {
		fmt.Fprintf(w, "auto-tune:\t%s %s, best %s t/s\n", str(b, "modelKey"), str(b, "step"), fmtNum(b, "bestTps"))
	}
	if pm, ok := num(st, "poolModels"); ok && pm > 0 {
		fmt.Fprintf(w, "pool models:\t%.0f\n", pm)
	}
	if n, ok := num(st, "downloads", "active"); ok && n > 0 {
		fmt.Fprintf(w, "downloads:\t%.0f active\n", n)
	}
	return nil
}

// engineError renders status.engine.error ({code, message, logTail}).
func engineError(eng map[string]any) string {
	er := obj(eng["error"])
	if er == nil {
		return "no error reported"
	}
	msg := str(er, "code") + ": " + str(er, "message")
	if tail := list(er["logTail"]); len(tail) > 0 {
		var lines []string
		for _, l := range tail {
			lines = append(lines, fmt.Sprint(l))
		}
		msg += "\n  " + strings.Join(lines, "\n  ")
	}
	return msg
}

func fmtNum(m map[string]any, k string) string {
	if v, ok := num(m, k); ok {
		return fmt.Sprintf("%.1f", v)
	}
	return "-"
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

const helpModels = `tdbg models [--all]

GET /api/v1/models: the library as the app lists it. Columns: loaded (*), key, format, quant,
size, context, last/live/bench t/s, whether the active engine can load it. --json for every field.`

func runModels(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("models", "models [--all]")
	all := fs.Bool("all", false, "include hidden models")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	var raw []byte
	if err := e.Client().Get(ctx, "/api/v1/models", &raw); err != nil {
		return err
	}
	if e.JSON {
		return e.printRaw(raw)
	}
	var ml struct {
		Models []map[string]any `json:"models"`
	}
	json.Unmarshal(raw, &ml)
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, " \tKEY\tNAME\tFORMAT\tQUANT\tSIZE\tCTX\tLAST t/s\tBENCH t/s\tLOADABLE")
	for _, m := range ml.Models {
		if hidden, _ := m["hidden"].(bool); hidden && !*all {
			continue
		}
		loaded := " "
		if l, _ := m["loaded"].(bool); l {
			loaded = "*"
		}
		size := orDash(str(m, "sizeLabel"))
		loadable := "yes"
		if c, ok := m["compatibleWithActiveEngine"].(bool); ok && !c {
			loadable = "no: " + str(m, "incompatibleReason")
		}
		if d := obj(m["draft"]); d != nil {
			loadable = "draft model (" + str(d, "kind") + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", loaded, str(m, "key"), str(m, "name"), str(m, "format"), str(m, "quant"),
			size, orDash(firstOf(str(m, "configuredCtx"), str(m, "nativeCtx"))), orDash(firstOf(str(m, "liveTps"), str(m, "lastTps"))), orDash(str(m, "benchTps")), loadable)
	}
	return nil
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

const helpModel = `tdbg model <key> [--engine ID]

GET /api/v1/models/:key?engine=: the model's resolved load profile (what a load uses), the saved
settings (only the fields the user set), the automatic profile, and the memory fit. The engine is
the active one unless --engine.`

func activeEngineID(ctx context.Context, e *Env) (string, error) {
	var el struct {
		ActiveEngineID string `json:"activeEngineId"`
	}
	err := e.Client().Get(ctx, "/api/v1/engines", &el)
	return el.ActiveEngineID, err
}

func modelDetail(ctx context.Context, e *Env, key, engine string) (map[string]any, error) {
	path := "/api/v1/models/" + url.PathEscape(key)
	if engine != "" {
		path += "?engine=" + url.QueryEscape(engine)
	}
	return e.get(ctx, path)
}

func runModel(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("model", "model <key> [--engine ID]")
	engine := fs.String("engine", "", "engine id (default: the active engine)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: tdbg model <key>")
	}
	if err := e.needKey(); err != nil {
		return err
	}
	if *engine == "" {
		*engine, _ = activeEngineID(ctx, e)
	}
	d, err := modelDetail(ctx, e, pos[0], *engine)
	if err != nil {
		return err
	}
	if e.JSON {
		return e.printJSON(d)
	}
	fmt.Fprintf(e.Out, "%s (%s, %s %s) on engine %s\n", str(d, "name"), str(d, "key"), str(d, "format"), str(d, "quant"), *engine)
	for _, k := range []string{"path", "nativeCtx", "configuredCtx", "loaded", "lastTps", "benchTps", "vision", "reasoningEffort"} {
		if v := str(d, k); v != "" {
			fmt.Fprintf(e.Out, "  %-14s %s\n", k+":", v)
		}
	}
	section := func(title string, v any) {
		if v == nil {
			return
		}
		fmt.Fprintf(e.Out, "%s:\n", title)
		raw, _ := json.MarshalIndent(v, "  ", "  ")
		fmt.Fprintf(e.Out, "  %s\n", raw)
	}
	section("saved (the user's own settings; a load sends these)", d["saved"])
	section("profile (resolved: what a load uses)", d["profile"])
	section("fit", d["vramFit"])
	return nil
}

const helpLoad = `tdbg load <key> [k=v …] [--no-remember] [--dialog] [--timeout 15m]

Loads a model the way the app does, then follows the load live (engine state, elapsed time and
the engine log's new lines) until it runs or fails.

  tdbg load <key>                       the chat screen's model picker: POST /api/v1/engine/start
                                        {modelKey}, the saved settings apply
  tdbg load <key> threads=4 ctx=8192    the model dialog's Load: its draft starts from the saved
  tdbg load <key> inAppLlama.mode=gpu   settings, your k=v are applied on top, and with "Remember
                                        these settings" (on by default, as in the app) they are saved
                                        first (PUT /api/v1/models/:key/profile?engine=), then
                                        POST /api/v1/engine/start {modelKey, profileOverrides}
  --no-remember                         load with the settings without saving them
  --dialog                              the dialog's Load with no change (sends the saved settings)

Keys are the load profile's (tdbg model <key> shows them): ctx, threads, threadsBatch, batchSize,
uBatchSize, flashAttn, kvTypeK, kvTypeV, ngl, parallel, speculative, draftModelPath, draftMax,
extraArgs (extraArgs+=--flag appends), and the in-app llama.cpp group: inAppLlama.mode
(auto|cpu|hybrid|gpu), inAppLlama.gpuApi (auto|opencl|vulkan), inAppLlama.gpuLayers,
inAppLlama.kvMemory (default|grow|full), inAppLlama.kvTypeK/kvTypeV (f16|q8_0|q4_0),
inAppLlama.flashAttn (auto|on|off), inAppLlama.batchSize, inAppLlama.repack (true|false).`

func runLoad(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("load", "load <key> [k=v …]")
	noRemember := fs.Bool("no-remember", false, "do not save the settings first")
	dialog := fs.Bool("dialog", false, "the model dialog's Load even without k=v")
	timeout := fs.Duration("timeout", 15*time.Minute, "how long to follow the load")
	noFollow := fs.Bool("no-follow", false, "return once the daemon accepted the load")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return usagef("usage: tdbg load <key> [k=v …]")
	}
	if err := e.needKey(); err != nil {
		return err
	}
	key, assigns := pos[0], pos[1:]
	e.foreground(ctx)
	body := map[string]any{"modelKey": key}
	if len(assigns) > 0 || *dialog {
		engine, err := activeEngineID(ctx, e)
		if err != nil {
			return err
		}
		d, err := modelDetail(ctx, e, key, engine)
		if err != nil {
			return err
		}
		userSet := map[string]any{}
		for k, v := range obj(d["saved"]) {
			userSet[k] = v
		}
		if userSet, err = kv.Apply(userSet, obj(d["profile"]), assigns); err != nil {
			return usagef("%v", err)
		}
		delete(userSet, "userSetOnly")
		userSet["userSetOnly"] = true // userSetPayload
		if !*noRemember {
			slot := engine
			if slot == "" {
				slot = "*"
			}
			path := "/api/v1/models/" + url.PathEscape(key) + "/profile?engine=" + url.QueryEscape(slot)
			if err := e.Client().Send(ctx, http.MethodPut, path, userSet, nil); err != nil {
				// The dialog loads on either outcome (onSuccess: fireLoad, onError: fireLoad).
				fmt.Fprintln(e.Err, "warning: saving the settings failed:", explain(e, err))
			} else {
				fmt.Fprintf(e.Out, "saved settings for %s on engine %s: %s\n", key, slot, compact(mustJSON(userSet), 400))
			}
		}
		body["profileOverrides"] = userSet
	}
	var startedFrom map[string]any
	startedFrom, _ = e.get(ctx, "/api/v1/status")
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/start", body, nil); err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "load accepted: %s\n", compact(mustJSON(body), 400))
	if *noFollow {
		return nil
	}
	return followLoad(ctx, e, key, *timeout, startedFrom)
}

// followLoad follows a load until the model runs, the engine fails, or the timeout passes.
func followLoad(ctx context.Context, e *Env, key string, timeout time.Duration, before map[string]any) error {
	// The engine log's new lines, interleaved with the state lines: one writer at a time, and the follower is gone
	// before this returns.
	var mu sync.Mutex
	say := func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(e.Out, format, a...)
	}
	lctx, cancel := context.WithCancel(ctx)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		streamEngineLog(lctx, e, "", func(line string) { say("  log | %s\n", line) })
	}()
	defer func() { cancel(); <-logDone }()
	t0 := time.Now()
	sawStarting := false
	lastLine := ""
	for {
		st, err := e.get(ctx, "/api/v1/status")
		if err == nil {
			eng := obj(st["engine"])
			state := str(eng, "state")
			mk := str(st, "model", "key")
			line := fmt.Sprintf("%6.1fs engine %s, model %s", time.Since(t0).Seconds(), state, orDash(mk))
			if lg := obj(st["liveGeneration"]); lg != nil {
				line += fmt.Sprintf(", %s %s%%", str(lg, "phase"), str(lg, "pct"))
			}
			if line != lastLine {
				say("%s\n", line)
				lastLine = line
			}
			if state == "starting" {
				sawStarting = true
			}
			if state == "running" && mk == key {
				say("loaded %s in %.1fs on engine %s (%s)", key, time.Since(t0).Seconds(), str(eng, "name"), str(eng, "id"))
				if ms, ok := num(st, "model", "loadElapsedMs"); ok && ms > 0 {
					say(", %.0f ms by the daemon's count", ms)
				}
				say("\n")
				return nil
			}
			if state == "error" {
				return fmt.Errorf("the load failed: %s", engineError(eng))
			}
			if sawStarting && state == "stopped" {
				return fmt.Errorf("the engine stopped without loading %s: %s", key, engineError(eng))
			}
		}
		if time.Since(t0) > timeout {
			return fmt.Errorf("still not loaded after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.Interval):
		}
	}
}

func runUnload(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("unload", "unload [modelKey]")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	body := map[string]any{}
	if len(pos) > 0 {
		body["modelKey"] = pos[0]
	}
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/stop", body, nil); err != nil {
		return err
	}
	fmt.Fprintln(e.Out, "unload accepted")
	return nil
}

func runRestartEngine(ctx context.Context, e *Env, args []string) error {
	if err := e.needKey(); err != nil {
		return err
	}
	before, _ := e.get(ctx, "/api/v1/status")
	key := str(before, "model", "key")
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/restart", map[string]any{}, nil); err != nil {
		return err
	}
	fmt.Fprintln(e.Out, "restart accepted")
	if key == "" {
		return nil
	}
	// The restart stops the engine first: wait to see it leave "running" (briefly) before following the reload.
	android.WaitFor(ctx, 5*time.Second, 100*time.Millisecond, func() bool {
		st, err := e.get(ctx, "/api/v1/status")
		return err == nil && str(st, "engine", "state") != "running"
	})
	return followLoad(ctx, e, key, 15*time.Minute, before)
}

const helpProfile = `tdbg profile get|set|reset <key> [k=v …] [--engine ID]

  get    the saved settings (only what the user set), the resolved profile and the automatic one
  set    the model dialog's Save: the saved settings with your k=v on top, saved as the user's
         (PUT /api/v1/models/:key/profile?engine=, userSetOnly) — the next load uses them
  reset  POST /api/v1/models/:key/profile/reset?engine=: back to the automatic settings
Keys as in tdbg help load.`

func runProfile(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("profile", "profile get|set|reset <key> [k=v …]")
	engine := fs.String("engine", "", "engine slot (default: the active engine)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usagef("usage: tdbg profile get|set|reset <key> [k=v …]")
	}
	if err := e.needKey(); err != nil {
		return err
	}
	sub, key := pos[0], pos[1]
	if *engine == "" {
		*engine, _ = activeEngineID(ctx, e)
	}
	slot := *engine
	if slot == "" {
		slot = "*"
	}
	switch sub {
	case "get":
		d, err := modelDetail(ctx, e, key, *engine)
		if err != nil {
			return err
		}
		return e.printJSON(map[string]any{"engine": slot, "saved": d["saved"], "profile": d["profile"], "autoProfile": d["autoProfile"]})
	case "set":
		d, err := modelDetail(ctx, e, key, *engine)
		if err != nil {
			return err
		}
		userSet := map[string]any{}
		for k, v := range obj(d["saved"]) {
			userSet[k] = v
		}
		if userSet, err = kv.Apply(userSet, obj(d["profile"]), pos[2:]); err != nil {
			return usagef("%v", err)
		}
		userSet["userSetOnly"] = true
		var out json.RawMessage
		if err := e.Client().Send(ctx, http.MethodPut, "/api/v1/models/"+url.PathEscape(key)+"/profile?engine="+url.QueryEscape(slot), userSet, &out); err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "saved on engine %s:\n", slot)
		return e.printRaw(out)
	case "reset":
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/models/"+url.PathEscape(key)+"/profile/reset?engine="+url.QueryEscape(slot), map[string]any{}, nil); err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "reset %s on engine %s\n", key, slot)
		return nil
	}
	return usagef("profile: unknown subcommand %q", sub)
}

const helpSettings = `tdbg settings get [dotted.path] | set k=v …

  get                         GET /api/v1/settings (everything)
  get modelDefaults           one part of it
  set modelDefaults.maxTokens=512 requestLog.captureBodies=true
                              PATCH /api/v1/settings with those fields, as the Settings screen
                              saves only what changed`

func runSettings(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("settings", "settings get [path] | set k=v …")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	sub := "get"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "get":
		var v any
		if err := e.Client().Get(ctx, "/api/v1/settings", &v); err != nil {
			return err
		}
		if len(pos) > 1 {
			got, ok := kv.Get(v, pos[1])
			if !ok {
				return fmt.Errorf("no setting %q", pos[1])
			}
			v = got
		}
		return e.printJSON(v)
	case "set":
		if len(pos) < 2 {
			return usagef("usage: tdbg settings set k=v …")
		}
		patch, err := kv.Apply(nil, nil, pos[1:])
		if err != nil {
			return usagef("%v", err)
		}
		var out map[string]any
		if err := e.Client().Send(ctx, http.MethodPatch, "/api/v1/settings", patch, &out); err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "saved: %s\n", compact(mustJSON(patch), 400))
		if rb := obj(out["rebind"]); rb != nil {
			fmt.Fprintf(e.Out, "rebind: %s\n", compact(mustJSON(rb), 200))
		}
		return nil
	}
	return usagef("settings: unknown subcommand %q", sub)
}

const helpEngines = `tdbg engines [use <id> [--stop]]

  (none)     GET /api/v1/engines: every engine (the in-app SDK rows llama.cpp-cpu and litert-lm,
             the spawned llama-server-android builds), the active one marked *
  use <id>   POST /api/v1/engines/:id/activate: the engine the next load uses. The daemon refuses
             while a model runs; --stop ejects it first (POST /api/v1/engine/stop)`

func runEngines(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("engines", "engines [use <id>]")
	stop := fs.Bool("stop", false, "eject the running model first")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	if len(pos) >= 2 && pos[0] == "use" {
		if *stop {
			if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/stop", map[string]any{}, nil); err != nil {
				return err
			}
			android.WaitFor(ctx, 60*time.Second, 500*time.Millisecond, func() bool {
				st, err := e.get(ctx, "/api/v1/status")
				return err == nil && str(st, "engine", "state") == "stopped"
			})
		}
		if err := e.Client().JSON(ctx, client.Request{Method: http.MethodPost, Path: "/api/v1/engines/" + url.PathEscape(pos[1]) + "/activate"}, nil); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "active engine:", pos[1])
		return nil
	}
	var raw []byte
	if err := e.Client().Get(ctx, "/api/v1/engines", &raw); err != nil {
		return err
	}
	if e.JSON {
		return e.printRaw(raw)
	}
	var el struct {
		Engines        []map[string]any `json:"engines"`
		ActiveEngineID string           `json:"activeEngineId"`
	}
	json.Unmarshal(raw, &el)
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, " \tID\tNAME\tKIND\tVERSION\tFORMATS\tWHERE")
	for _, en := range el.Engines {
		mark := " "
		if str(en, "id") == el.ActiveEngineID {
			mark = "*"
		}
		where := str(en, "binPath")
		if b := str(en, "baseUrl"); b != "" {
			where = "in-app SDK " + b
		}
		var formats []string
		for _, f := range list(en["formats"]) {
			formats = append(formats, fmt.Sprint(f))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", mark, str(en, "id"), str(en, "name"), str(en, "kind"), str(en, "version"), strings.Join(formats, ","), where)
	}
	return nil
}

const helpConv = `tdbg conv list [--q TEXT] | show <id> | rm <id> | export <id> [--debug]

The app's conversations (the same list as its sidebar). export --debug is the app's debug export
(every message with its stats and timeline).`

func runConv(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("conv", "conv list|show|rm|export")
	q := fs.String("q", "", "search text (list)")
	debug := fs.Bool("debug", false, "the debug export (export)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	sub := "list"
	if len(pos) > 0 {
		sub = pos[0]
	}
	need := func() (string, error) {
		if len(pos) < 2 {
			return "", usagef("usage: tdbg conv %s <id>", sub)
		}
		return pos[1], nil
	}
	switch sub {
	case "list":
		path := "/api/v1/conversations"
		if *q != "" {
			path += "?q=" + url.QueryEscape(*q)
		}
		var raw []byte
		if err := e.Client().Get(ctx, path, &raw); err != nil {
			return err
		}
		if e.JSON {
			return e.printRaw(raw)
		}
		var page struct {
			Conversations []map[string]any `json:"conversations"`
		}
		json.Unmarshal(raw, &page)
		w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
		defer w.Flush()
		fmt.Fprintln(w, "ID\tUPDATED\tMODEL\tAGENT\tRUNNING\tTITLE")
		for _, c := range page.Conversations {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", str(c, "id"), firstOf(str(c, "updatedAt"), str(c, "createdAt")), str(c, "modelKey"), str(c, "chatAgentId"), str(c, "running"), str(c, "title"))
		}
		return nil
	case "show":
		id, err := need()
		if err != nil {
			return err
		}
		var raw []byte
		if err := e.Client().Get(ctx, "/api/v1/conversations/"+url.PathEscape(id), &raw); err != nil {
			return err
		}
		if e.JSON {
			return e.printRaw(raw)
		}
		var c map[string]any
		json.Unmarshal(raw, &c)
		fmt.Fprintf(e.Out, "%s  %q  model %s  agent %s  sampling %s\n", str(c, "id"), str(c, "title"), str(c, "modelKey"), str(c, "chatAgentId"), compact(mustJSON(c["sampling"]), 200))
		if sp := str(c, "systemPrompt"); sp != "" {
			fmt.Fprintf(e.Out, "system prompt: %s\n", compact(json.RawMessage(sp), 300))
		}
		for _, mm := range list(c["messages"]) {
			m := obj(mm)
			if a, ok := m["isActive"].(bool); ok && !a {
				continue
			}
			fmt.Fprintf(e.Out, "\n[%s %s]\n%s\n", str(m, "role"), str(m, "id"), str(m, "content"))
			if st := obj(m["stats"]); st != nil && st["genTokens"] != nil {
				fmt.Fprintf(e.Out, "  stats: gen %s t/s (%s tok), prompt %s t/s (%s tok, cached %s), ttft %sms, total %sms\n",
					fmtNum(st, "tps"), str(st, "genTokens"), fmtNum(st, "promptTps"), str(st, "promptTokens"), str(st, "cachedTokens"), str(st, "ttftMs"), str(st, "totalMs"))
			}
		}
		return nil
	case "rm":
		id, err := need()
		if err != nil {
			return err
		}
		if err := e.Client().JSON(ctx, client.Request{Method: http.MethodDelete, Path: "/api/v1/conversations/" + url.PathEscape(id)}, nil); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "deleted", id)
		return nil
	case "export":
		id, err := need()
		if err != nil {
			return err
		}
		format := "export"
		if *debug {
			format = "debug"
		}
		var raw []byte
		if err := e.Client().Get(ctx, "/api/v1/conversations/"+url.PathEscape(id)+"/export?format="+format, &raw); err != nil {
			return err
		}
		_, err = e.Out.Write(raw)
		return err
	}
	return usagef("conv: unknown subcommand %q", sub)
}

const helpDownloads = `tdbg downloads [list] | add <owner/repo> <file> | add --url URL | pause|resume|cancel|rm <id> [--watch]

  list               GET /api/v1/downloads
  add REPO FILE      POST /api/v1/downloads {repo, rfilename}, as the Discover screen queues a file
  add --url URL      POST /api/v1/downloads {url}
  pause|resume|cancel <id>, rm <id>
  --watch            follow the list every --interval`

func runDownloads(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("downloads", "downloads …")
	rawURL := fs.String("url", "", "a direct URL (add)")
	watch := fs.Bool("watch", false, "follow the list")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	sub := "list"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "list":
		for {
			var raw []byte
			if err := e.Client().Get(ctx, "/api/v1/downloads", &raw); err != nil {
				return err
			}
			if e.JSON {
				e.printRaw(raw)
			} else {
				var dl struct {
					Downloads []map[string]any `json:"downloads"`
				}
				json.Unmarshal(raw, &dl)
				if *watch && isTTY(e.Out) {
					fmt.Fprint(e.Out, "\x1b[H\x1b[2J")
				}
				w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "ID\tSTATUS\tPROGRESS\tSPEED\tNAME")
				for _, d := range dl.Downloads {
					rec, _ := num(d, "received")
					tot, _ := num(d, "total")
					bps, _ := num(d, "bytesPerSec")
					prog := fmt.Sprintf("%.0fM", rec/1e6)
					if tot > 0 {
						prog = fmt.Sprintf("%.0f/%.0fM %.1f%%", rec/1e6, tot/1e6, rec/tot*100)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%.1f MB/s\t%s\n", str(d, "id"), str(d, "status"), prog, bps/1e6, firstOf(str(d, "name"), str(d, "rfilename"), str(d, "url")))
				}
				w.Flush()
			}
			if !*watch {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(e.Interval):
			}
		}
	case "add":
		body := map[string]any{}
		switch {
		case *rawURL != "":
			body["url"] = *rawURL
		case len(pos) == 3:
			body["repo"], body["rfilename"] = pos[1], pos[2]
		default:
			return usagef("usage: tdbg downloads add <owner/repo> <file> | add --url URL")
		}
		var out json.RawMessage
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/downloads", body, &out); err != nil {
			return err
		}
		return e.printRaw(out)
	case "pause", "resume", "cancel", "rm":
		if len(pos) < 2 {
			return usagef("usage: tdbg downloads %s <id>", sub)
		}
		path := "/api/v1/downloads/" + url.PathEscape(pos[1])
		method := http.MethodPost
		var body any = map[string]any{}
		if sub == "rm" {
			method, body = http.MethodDelete, nil
		} else {
			path += "/" + sub
		}
		if err := e.Client().JSON(ctx, client.Request{Method: method, Path: path, JSON: body}, nil); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, sub, pos[1], "ok")
		return nil
	}
	return usagef("downloads: unknown subcommand %q", sub)
}

func runHW(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("hw", "hw [--watch]")
	watch := fs.Bool("watch", false, "poll every --interval")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	if !*watch {
		var sys, hw json.RawMessage
		if err := e.Client().Get(ctx, "/api/v1/sysinfo", &sys); err != nil {
			return err
		}
		if err := e.Client().Get(ctx, "/api/v1/hwstats", &hw); err != nil {
			return err
		}
		return e.printJSON(map[string]any{"sysinfo": sys, "hwstats": hw})
	}
	for {
		var hw map[string]any
		if err := e.Client().Get(ctx, "/api/v1/hwstats", &hw); err == nil {
			if e.JSON {
				json.NewEncoder(e.Out).Encode(hw)
			} else {
				fmt.Fprintf(e.Out, "%s cpu %s%%  ram %s/%s MB  gpus %s\n", time.Now().Format("15:04:05.0"), fmtNum(hw, "cpuPct"),
					str(hw, "ram", "usedMb"), str(hw, "ram", "totalMb"), compact(mustJSON(hw["gpus"]), 200))
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.Interval):
		}
	}
}

func runEvents(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("events", "events")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	return streamSSE(ctx, e, "/api/v1/events", "", func(m client.SSEMessage) {
		fmt.Fprintf(e.Out, "%s %s %s\n", time.Now().Format("15:04:05.000"), orDash(m.Event), m.Data)
	}, func(c string) {
		if e.Verbose {
			fmt.Fprintf(e.Out, "%s :%s\n", time.Now().Format("15:04:05.000"), c)
		}
	})
}

// streamSSE follows an SSE route with the web client's reconnect rules (sse.ts): Last-Event-ID, 3 s backoff doubling
// to 30 s, a 4xx other than 408/429 ends it.
func streamSSE(ctx context.Context, e *Env, path, lastID string, onMsg func(client.SSEMessage), onComment func(string)) error {
	delay := 3 * time.Second
	for {
		headers := map[string]string{"Accept": "text/event-stream"}
		if lastID != "" {
			headers["Last-Event-ID"] = lastID
		}
		resp, err := e.Client().Do(ctx, client.Request{Method: http.MethodGet, Path: path, Headers: headers, NoDefaultHeaders: true})
		if err == nil {
			if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				resp.Body.Close()
				return fmt.Errorf("%s did not answer with an event stream", path)
			}
			delay = 3 * time.Second
			r := client.NewSSEReader(resp.Body)
			r.OnComment = onComment
			for {
				m, rerr := r.Next()
				if rerr != nil {
					break
				}
				if m.HasID {
					lastID = m.ID
				}
				onMsg(m)
			}
			resp.Body.Close()
		} else {
			var ae *client.APIError
			if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != 408 && ae.Status != 429 {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			fmt.Fprintf(e.Err, "[%s: %v; retrying in %s]\n", path, err, delay)
		}
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		if delay < 30*time.Second {
			delay *= 2
		}
	}
}

const helpAPI = `tdbg api <METHOD> <PATH> [-d JSON|@file|-] [--header K:V]

Any daemon route, with the key: the whole API the app uses (turbollm/src/api, gateway /v1/*).
A text/event-stream answer is streamed as it arrives.

  tdbg api GET /api/v1/status
  tdbg api PATCH /api/v1/settings -d '{"modelDefaults":{"maxTokens":512}}'
  tdbg api POST /v1/chat/completions -d @body.json      (the OpenAI gateway, as other apps use it)
  tdbg api GET /api/v1/requests/stream`

func runAPI(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("api", "api <METHOD> <PATH> [-d body]")
	data := fs.String("d", "", "body: JSON, @file, or - for stdin")
	var hdrs multi
	fs.Var(&hdrs, "header", "extra header K:V (repeatable)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usagef("usage: tdbg api <METHOD> <PATH> [-d body]")
	}
	method, path := strings.ToUpper(pos[0]), pos[1]
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	req := client.Request{Method: method, Path: path, Headers: map[string]string{}}
	if *data != "" {
		var raw []byte
		switch {
		case *data == "-":
			raw, err = io.ReadAll(os.Stdin)
		case strings.HasPrefix(*data, "@"):
			raw, err = os.ReadFile((*data)[1:])
		default:
			raw = []byte(*data)
		}
		if err != nil {
			return err
		}
		req.Raw, req.ContentType = raw, "application/json"
	}
	for _, h := range hdrs {
		k, v, ok := strings.Cut(h, ":")
		if ok {
			req.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	resp, err := e.Client().Do(ctx, req)
	if err != nil {
		var ae *client.APIError
		if errors.As(err, &ae) {
			fmt.Fprintf(e.Err, "HTTP %d\n", ae.Status)
			e.printRaw([]byte(ae.Body))
			return errors.New("request failed")
		}
		return err
	}
	defer resp.Body.Close()
	if e.Verbose {
		keys := make([]string, 0, len(resp.Header))
		for k := range resp.Header {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(e.Err, "%s: %s\n", k, strings.Join(resp.Header[k], ","))
		}
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		start := time.Now()
		r := client.NewSSEReader(resp.Body)
		r.OnComment = func(c string) {
			if e.Verbose {
				fmt.Fprintf(e.Out, "%8.3fs :%s\n", time.Since(start).Seconds(), c)
			}
		}
		for {
			m, err := r.Next()
			if err != nil {
				return nil
			}
			if e.JSON {
				json.NewEncoder(e.Out).Encode(map[string]any{"t": time.Since(start).Seconds(), "event": m.Event, "id": m.ID, "data": json.RawMessage(validOr(m.Data))})
			} else {
				fmt.Fprintf(e.Out, "%8.3fs event=%s id=%s %s\n", time.Since(start).Seconds(), orDash(m.Event), orDash(m.ID), m.Data)
			}
		}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return e.printRaw(raw)
	}
	_, err = e.Out.Write(raw)
	return err
}

func validOr(s string) string {
	if json.Valid([]byte(s)) {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// readLines reads r line by line.
func readLines(r io.Reader, f func(string)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		f(sc.Text())
	}
	return sc.Err()
}
