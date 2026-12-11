package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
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
$TDBG_KEY or --key override it for one run. Revoking the key in the app ends its access.

records: ok action=login verified=true|false key_name=… path=…`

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
		e.warn("TurboLLM keys start with tllm-")
	}
	e.Key = key
	e.client = nil
	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	verified := false
	name := ""
	verr := e.Client().Get(ctx, "/api/v1/keys", &keys)
	switch {
	case verr == nil:
		verified = true
		for _, k := range keys.Keys {
			if p := str(k, "prefix"); p != "" && strings.HasPrefix(key, p) {
				name = str(k, "name")
			}
		}
	case client.Unreachable(verr):
		e.warn("could not check the key: nothing answers (the app is not running?); saving it anyway", "host", e.Host, "port", e.Port)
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
	e.ok("login", "verified", verified, "key_name", name, "path", p)
	return nil
}

func runLogout(ctx context.Context, e *Env, args []string) error {
	cfg := e.cfg
	cfg.Key = ""
	p, err := config.Save(cfg)
	if err != nil {
		return err
	}
	e.ok("logout", "path", p)
	return nil
}

const helpWhoami = `tdbg whoami

records:
  daemon host=… port=… version=… pid=… package=…      (GET /healthz)
  key prefix=… source=saved|env|flag|none config=… accepted=true name=… created_at=… last_used_at=…`

func runWhoami(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("whoami", "whoami")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	var hz map[string]any
	if err := e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true}, &hz); err != nil {
		return err
	}
	e.rec("daemon", "host", e.Host, "port", e.Port, "version", str(hz, "version"), "pid", numOrNil(hz, "pid"), "package", e.Package)
	if e.Key == "" {
		e.rec("key", "source", "none", "hint", "create one in the app (Customize → Connect → API keys) and run tdbg login <key>")
		return nil
	}
	src := e.keySource
	if e.Key != e.loadedKey {
		src = "flag"
	}
	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := e.Client().Get(ctx, "/api/v1/keys", &keys); err != nil {
		return err
	}
	pairs := []any{"prefix", e.Key[:min(len(e.Key), 9)], "source", src, "config", e.cfgPath, "accepted", true}
	for _, k := range keys.Keys {
		if p := str(k, "prefix"); p != "" && strings.HasPrefix(e.Key, p) {
			pairs = append(pairs, "name", str(k, "name"), "created_at", str(k, "createdAt"), "last_used_at", str(k, "lastUsedAt"))
			break
		}
	}
	e.rec("key", pairs...)
	return nil
}

const helpApp = `tdbg app status|start|restart|stop

  status   the install (version, debuggable), the process (pid, cpuset, oom band), the screen,
           the activity on top, and whether the daemon answers
  start    launch the app as the launcher does (am start -W -n com.turbollm/...MainActivity)
           and wait for its daemon; with the app running, it only comes to the front
  restart  am force-stop, then start: a fresh process, a fresh daemon (Node starts once per
           process), the model reloaded as the app reloads it at start
  stop     am force-stop

records (status):
  install package=… installed=true version_name=… version_code=… target_sdk=… debuggable=… updated=…
  process running=true pid=… cpuset=… oom_score_adj=… oom_band=… threads=… rss_mb=… cgroups=…
  screen state=… awake=…
  top activity=… app_on_top=…
  thermal status=… name=…
  daemon host=… port=… up=… version=… pid=…
records (start, restart, stop): ok action=stop|start …, then daemon up=true after_s=… pid=…`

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
		e.ok("stop", "package", app.Package)
		return nil
	case "restart":
		if err := app.ForceStop(ctx); err != nil {
			return err
		}
		e.ok("stop", "package", app.Package)
		android.WaitFor(ctx, 5*time.Second, 200*time.Millisecond, func() bool { return app.Pid(ctx) == 0 })
		fallthrough
	case "start":
		out, err := app.Start(ctx)
		if err != nil {
			return err
		}
		e.ok("start", "component", app.Component(), "am", strings.TrimSpace(out))
		t0 := time.Now()
		ok := android.WaitFor(ctx, *timeout, 500*time.Millisecond, func() bool {
			var hz map[string]any
			return e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true, Timeout: 2 * time.Second}, &hz) == nil
		})
		if !ok {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the daemon did not answer within %s (tdbg logcat --all, or tdbg logs daemon on a debug build)", *timeout)
		}
		e.rec("daemon", "up", true, "after_s", time.Since(t0), "pid", nonZero(app.Pid(ctx)), "host", e.Host, "port", e.Port)
		return nil
	}
	return usagef("app: unknown subcommand %q", sub)
}

func appStatus(ctx context.Context, e *Env) error {
	app := e.App()
	info, err := app.PackageInfo(ctx)
	switch {
	case err != nil:
		e.rec("install", "package", app.Package, "error", err.Error())
	case !info.Installed:
		e.rec("install", "package", app.Package, "installed", false)
	default:
		e.rec("install", "package", app.Package, "installed", true, "version_name", info.VersionName, "version_code", info.VersionCode,
			"target_sdk", info.TargetSdk, "debuggable", info.Debuggable, "updated", info.LastUpdateTime, "first_install", info.FirstInstall)
	}
	pid := app.Pid(ctx)
	if pid == 0 {
		e.rec("process", "running", false)
	} else if snap, err := android.ReadProc(pid); err == nil {
		e.rec("process", "running", true, "pid", pid, "cpuset", snap.Cpuset, "oom_score_adj", snap.OomScoreAdj, "oom_band", android.OomLabel(snap.OomScoreAdj),
			"threads", snap.Threads, "rss_mb", float64(snap.RSSKB)/1024, "cgroups", snap.Cgroups)
	} else {
		e.rec("process", "running", true, "pid", pid, "error", err.Error())
	}
	if awake, state, ok := android.ScreenAwake(ctx); ok {
		e.rec("screen", "state", state, "awake", awake)
	}
	if top := android.ResumedActivity(ctx); top != "" {
		e.rec("top", "activity", top, "app_on_top", strings.HasPrefix(top, e.Package+"/"))
	}
	if ts := android.ThermalStatus(ctx); ts >= 0 {
		e.rec("thermal", "status", ts, "name", android.ThermalStatusName(ts))
	}
	var hz map[string]any
	if err := e.Client().JSON(ctx, client.Request{Method: http.MethodGet, Path: "/healthz", NoKey: true, Timeout: 3 * time.Second}, &hz); err != nil {
		e.rec("daemon", "host", e.Host, "port", e.Port, "up", false, "error", err.Error())
	} else {
		e.rec("daemon", "host", e.Host, "port", e.Port, "up", true, "version", str(hz, "version"), "pid", numOrNil(hz, "pid"))
	}
	return nil
}

const helpStatus = `tdbg status

GET /api/v1/status as one record (tdbg watch samples it every interval):

  status version uptime_s engine_id engine_name engine_kind engine_state engine_pid engine_port
         serving_name serving_kind model_key model_name quant ctx load_ms last_model last_engine
         gen_phase gen_pct gen_tok requests in_tokens out_tokens avg_prompt_tps avg_gen_tps
         active_requests bench_model bench_step bench_best_tps pool_models downloads_active
  engine_error code=… message=…       when the engine failed, then one engine_error_log line=… per line`

func runStatus(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("status", "status")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	st, err := e.get(ctx, "/api/v1/status")
	if err != nil {
		return err
	}
	e.rec("status", statusPairs(st)...)
	emitEngineError(e, obj(st["engine"]))
	return nil
}

// statusPairs is GET /api/v1/status as record fields.
func statusPairs(st map[string]any) []any {
	eng := obj(st["engine"])
	p := []any{"version", str(st, "version"), "uptime_s", numOrNil(st, "uptimeSec"),
		"engine_id", str(eng, "id"), "engine_name", str(eng, "name"), "engine_kind", str(eng, "kind"), "engine_state", str(eng, "state"),
		"engine_pid", numOrNil(eng, "pid"), "engine_port", numOrNil(eng, "port"), "serving_name", str(eng, "servingName"), "serving_kind", str(eng, "servingKind")}
	if m := obj(st["model"]); m != nil {
		p = append(p, "model_key", str(m, "key"), "model_name", str(m, "name"), "quant", str(m, "quant"), "ctx", numOrNil(m, "ctx"))
		if v, ok := num(m, "loadElapsedMs"); ok && v > 0 {
			p = append(p, "load_ms", v)
		}
	} else {
		p = append(p, "last_model", str(st, "lastLoaded", "modelKey"), "last_engine", str(st, "lastLoaded", "engineId"))
	}
	if lg := obj(st["liveGeneration"]); lg != nil {
		p = append(p, "gen_phase", str(lg, "phase"), "gen_pct", numOrNil(lg, "pct"), "gen_tok", numOrNil(lg, "outputTokens"))
	}
	if es := obj(st["engineStats"]); es != nil {
		p = append(p, "requests", numOrNil(es, "requests"), "in_tokens", numOrNil(es, "inputTokens"), "out_tokens", numOrNil(es, "outputTokens"),
			"avg_prompt_tps", numOrNil(es, "avgPromptTps"), "avg_gen_tps", numOrNil(es, "avgGenTps"), "active_requests", numOrNil(es, "activeRequests"))
	}
	if b := obj(st["bench"]); b != nil && (b["running"] == true || b["done"] == true) {
		p = append(p, "bench_model", str(b, "modelKey"), "bench_step", str(b, "step"), "bench_best_tps", numOrNil(b, "bestTps"))
	}
	p = append(p, "pool_models", numOrNil(st, "poolModels"), "downloads_active", numOrNil(st, "downloads", "active"))
	return p
}

// emitEngineError writes status.engine.error ({code, message, logTail}) as records.
func emitEngineError(e *Env, eng map[string]any) {
	er := obj(eng["error"])
	if er == nil {
		return
	}
	e.rec("engine_error", "code", str(er, "code"), "message", str(er, "message"))
	for _, l := range list(er["logTail"]) {
		e.rec("engine_error_log", "line", tail(fmt.Sprint(l)))
	}
}

// engineError renders status.engine.error ({code, message, logTail}) for an error message.
func engineError(eng map[string]any) string {
	er := obj(eng["error"])
	if er == nil {
		return "no error reported"
	}
	msg := str(er, "code") + ": " + str(er, "message")
	if lt := list(er["logTail"]); len(lt) > 0 {
		msg += " (last log line: " + fmt.Sprint(lt[len(lt)-1]) + ")"
	}
	return msg
}

const helpModels = `tdbg models [--all]

GET /api/v1/models: the library as the app lists it, one record per model:

  model key=… name=… format=… quant=… size_bytes=… size=… native_ctx=… configured_ctx=… loaded=…
        last_tps=… live_tps=… bench_tps=… loadable=… reason=… draft=… hidden=…

--all includes the models the app hides.`

func runModels(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("models", "models [--all]")
	all := fs.Bool("all", false, "include hidden models")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	var ml struct {
		Models []map[string]any `json:"models"`
	}
	if err := e.Client().Get(ctx, "/api/v1/models", &ml); err != nil {
		return err
	}
	for _, m := range ml.Models {
		hidden, _ := m["hidden"].(bool)
		if hidden && !*all {
			continue
		}
		loadable := true
		if c, ok := m["compatibleWithActiveEngine"].(bool); ok && !c {
			loadable = false
		}
		draft := ""
		if d := obj(m["draft"]); d != nil {
			draft = str(d, "kind")
		}
		loaded, _ := m["loaded"].(bool)
		e.rec("model", "key", str(m, "key"), "name", str(m, "name"), "format", str(m, "format"), "quant", str(m, "quant"),
			"size_bytes", numOrNil(m, "sizeBytes"), "size", str(m, "sizeLabel"), "native_ctx", numOrNil(m, "nativeCtx"),
			"configured_ctx", numOrNil(m, "configuredCtx"), "loaded", loaded, "last_tps", numOrNil(m, "lastTps"), "live_tps", numOrNil(m, "liveTps"),
			"bench_tps", numOrNil(m, "benchTps"), "loadable", loadable, "reason", str(m, "incompatibleReason"), "draft", draft, "hidden", hidden)
	}
	return nil
}

const helpModel = `tdbg model <key> [--engine ID]

GET /api/v1/models/:key?engine=: the model and its load settings on an engine (the active one
unless --engine). Load-profile fields use the k=v keys tdbg load and tdbg profile take.

  model key=… engine=… <every other field, dotted>
  profile source=saved engine=… <fields>      the user's own settings (a load sends these)
  profile source=resolved engine=… <fields>   what a load uses
  profile source=auto engine=… <fields>       the automatic settings
  fit <fields>                                the memory fit`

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

// emitProfiles writes a model detail's saved, resolved and automatic profiles.
func emitProfiles(e *Env, d map[string]any, engine string) {
	for _, s := range []struct{ source, field string }{{"saved", "saved"}, {"resolved", "profile"}, {"auto", "autoProfile"}} {
		p := obj(d[s.field])
		if p == nil {
			continue
		}
		e.rec("profile", append([]any{"source", s.source, "engine", engine}, flatten("", p)...)...)
	}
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
	rest := map[string]any{}
	for k, v := range d {
		switch k {
		case "key", "saved", "profile", "autoProfile", "vramFit":
		default:
			rest[k] = v
		}
	}
	e.rec("model", append([]any{"key", str(d, "key"), "engine", *engine}, flatten("", rest)...)...)
	emitProfiles(e, d, *engine)
	if f := obj(d["vramFit"]); f != nil {
		e.rec("fit", flatten("", f)...)
	}
	return nil
}

const helpLoad = `tdbg load <key> [k=v …] [--no-remember] [--dialog] [--timeout 15m] [--no-follow]

Loads a model the way the app does, then follows the load until it runs or fails.

  tdbg load <key>                       the chat screen's model picker: POST /api/v1/engine/start
                                        {modelKey}, the saved settings apply
  tdbg load <key> threads=4 ctx=8192    the model dialog's Load: its draft starts from the saved
  tdbg load <key> inAppLlama.mode=gpu   settings, the k=v are applied on top, and with "Remember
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
inAppLlama.flashAttn (auto|on|off), inAppLlama.batchSize, inAppLlama.repack (true|false).

records:
  ok action=profile_save model=… engine=… <the saved fields>     (dialog path, unless --no-remember)
  ok action=load model=… body=<the request body>
  load_state t=… state=… model=… phase=… pct=…                    on every change
  engine_log line=…                                                the engine log's new lines
  loaded model=… t_s=… load_ms=… engine_id=… engine_name=… engine_pid=…`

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
				e.warn("saving the settings failed; loading anyway, as the app does", errorPairs(e, err)...)
			} else {
				e.ok("profile_save", append([]any{"model", key, "engine", slot}, flatten("", userSet)...)...)
			}
		}
		body["profileOverrides"] = userSet
	}
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/start", body, nil); err != nil {
		return err
	}
	e.ok("load", "model", key, "body", tail(mustJSON(body)))
	if *noFollow {
		return nil
	}
	return followLoad(ctx, e, key, *timeout)
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// followLoad follows a load until the model runs, the engine fails, or the timeout passes.
func followLoad(ctx context.Context, e *Env, key string, timeout time.Duration) error {
	// The engine log's new lines, interleaved with the state records; the follower is gone before this returns.
	lctx, cancel := context.WithCancel(ctx)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		streamEngineLog(lctx, e, "", func(line string) { e.rec("engine_log", "line", tail(line)) })
	}()
	defer func() { cancel(); <-logDone }()
	t0 := time.Now()
	sawStarting := false
	last := ""
	for {
		st, err := e.get(ctx, "/api/v1/status")
		if err == nil {
			eng := obj(st["engine"])
			state := str(eng, "state")
			mk := str(st, "model", "key")
			lg := obj(st["liveGeneration"])
			if sig := state + "|" + mk + "|" + str(lg, "phase") + "|" + str(lg, "pct"); sig != last {
				e.rec("load_state", "t", time.Since(t0), "state", state, "model", mk, "phase", str(lg, "phase"), "pct", numOrNil(lg, "pct"))
				last = sig
			}
			if state == "starting" {
				sawStarting = true
			}
			if state == "running" && mk == key {
				var loadMs any
				if ms, _ := num(st, "model", "loadElapsedMs"); ms > 0 {
					loadMs = ms
				}
				e.rec("loaded", "model", key, "t_s", time.Since(t0), "load_ms", loadMs, "engine_id", str(eng, "id"), "engine_name", str(eng, "name"),
					"engine_pid", numOrNil(eng, "pid"))
				return nil
			}
			if state == "error" {
				emitEngineError(e, eng)
				return fmt.Errorf("the load failed: %s", engineError(eng))
			}
			if sawStarting && state == "stopped" {
				emitEngineError(e, eng)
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
	e.ok("unload", "model", str(body, "modelKey"))
	return nil
}

func runRestartEngine(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("restart-engine", "restart-engine")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	before, _ := e.get(ctx, "/api/v1/status")
	key := str(before, "model", "key")
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/engine/restart", map[string]any{}, nil); err != nil {
		return err
	}
	e.ok("restart_engine", "model", key)
	if key == "" {
		return nil
	}
	// The restart stops the engine first: wait to see it leave "running" (briefly) before following the reload.
	android.WaitFor(ctx, 5*time.Second, 100*time.Millisecond, func() bool {
		st, err := e.get(ctx, "/api/v1/status")
		return err == nil && str(st, "engine", "state") != "running"
	})
	return followLoad(ctx, e, key, 15*time.Minute)
}

const helpProfile = `tdbg profile get|set|reset <key> [k=v …] [--engine ID]

  get    profile source=saved|resolved|auto engine=… <fields>  (the saved settings are only what
         the user set; resolved is what a load uses)
  set    the model dialog's Save: the saved settings with the k=v on top, saved as the user's
         (PUT /api/v1/models/:key/profile?engine=, userSetOnly); the next load uses them.
         ok action=profile_save model=… engine=… <the saved fields>
  reset  POST /api/v1/models/:key/profile/reset?engine=: back to the automatic settings.
         ok action=profile_reset model=… engine=…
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
		emitProfiles(e, d, slot)
		return nil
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
		if err := e.Client().Send(ctx, http.MethodPut, "/api/v1/models/"+url.PathEscape(key)+"/profile?engine="+url.QueryEscape(slot), userSet, nil); err != nil {
			return err
		}
		e.ok("profile_save", append([]any{"model", key, "engine", slot}, flatten("", userSet)...)...)
		return nil
	case "reset":
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/models/"+url.PathEscape(key)+"/profile/reset?engine="+url.QueryEscape(slot), map[string]any{}, nil); err != nil {
			return err
		}
		e.ok("profile_reset", "model", key, "engine", slot)
		return nil
	}
	return usagef("profile: unknown subcommand %q", sub)
}

const helpSettings = `tdbg settings get [dotted.path] | set k=v …

  get                         GET /api/v1/settings, one record per value:
                              setting path=modelDefaults.maxTokens value=512
  get modelDefaults           the values under one path
  set modelDefaults.maxTokens=512 requestLog.captureBodies=true
                              PATCH /api/v1/settings with those fields, as the Settings screen
                              saves only what changed:
                              ok action=settings_set, then setting path=… value=… per field,
                              and rebind … when the daemon rebinds (host or port changed)`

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
		prefix := ""
		if len(pos) > 1 {
			got, ok := kv.Get(v, pos[1])
			if !ok {
				return fmt.Errorf("no setting %q", pos[1])
			}
			v, prefix = got, pos[1]
		}
		emitSettings(e, prefix, v)
		return nil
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
		e.ok("settings_set")
		emitSettings(e, "", patch)
		if rb := obj(out["rebind"]); rb != nil {
			e.rec("rebind", flatten("", rb)...)
		}
		return nil
	}
	return usagef("settings: unknown subcommand %q", sub)
}

// emitSettings writes one setting record per leaf value under prefix.
func emitSettings(e *Env, prefix string, v any) {
	m, isObj := v.(map[string]any)
	if !isObj {
		e.rec("setting", "path", prefix, "value", leaf(v))
		return
	}
	pairs := flatten(prefix, m)
	for i := 0; i+1 < len(pairs); i += 2 {
		e.rec("setting", "path", pairs[i], "value", pairs[i+1])
	}
}

// leaf is a scalar as a field value that is never left out.
func leaf(v any) any {
	switch t := v.(type) {
	case nil:
		return jsonNull{}
	case string:
		return str0(t)
	}
	return v
}

const helpEngines = `tdbg engines [use <id> [--stop]]

  (none)     GET /api/v1/engines: every engine (the in-app SDK rows llama.cpp-cpu and litert-lm,
             the spawned llama-server-android builds):
             engine id=… name=… kind=… version=… formats=… bin_path=… sdk_url=… active=…
  use <id>   POST /api/v1/engines/:id/activate: the engine the next load uses. The daemon refuses
             while a model runs; --stop ejects it first (POST /api/v1/engine/stop).
             ok action=engine_use id=…`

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
			e.ok("unload")
			android.WaitFor(ctx, 60*time.Second, 500*time.Millisecond, func() bool {
				st, err := e.get(ctx, "/api/v1/status")
				return err == nil && str(st, "engine", "state") == "stopped"
			})
		}
		if err := e.Client().JSON(ctx, client.Request{Method: http.MethodPost, Path: "/api/v1/engines/" + url.PathEscape(pos[1]) + "/activate"}, nil); err != nil {
			return err
		}
		e.ok("engine_use", "id", pos[1])
		return nil
	}
	if len(pos) > 0 {
		return usagef("usage: tdbg engines [use <id> [--stop]]")
	}
	var el struct {
		Engines        []map[string]any `json:"engines"`
		ActiveEngineID string           `json:"activeEngineId"`
	}
	if err := e.Client().Get(ctx, "/api/v1/engines", &el); err != nil {
		return err
	}
	for _, en := range el.Engines {
		var formats []string
		for _, f := range list(en["formats"]) {
			formats = append(formats, fmt.Sprint(f))
		}
		e.rec("engine", "id", str(en, "id"), "name", str(en, "name"), "kind", str(en, "kind"), "version", str(en, "version"),
			"formats", formats, "bin_path", str(en, "binPath"), "sdk_url", str(en, "baseUrl"), "active", str(en, "id") == el.ActiveEngineID)
	}
	return nil
}

const helpConv = `tdbg conv list [--q TEXT] [--limit N] [--cursor C] | show <id> [--active] | rm <id> | export <id> [--debug]

The app's conversations (the same list as its sidebar).

  list    conversation id=… updated=… model=… agent=… running=… title=…, then page count=… next_cursor=…
  show    conversation id=… title=… model=… agent=… created=… updated=… preserve_thinking=… sampling=… system_prompt=…
          message id=… role=… active=… parent=… created=… gen_tps=… prompt_tps=… gen_tokens=…
                  prompt_tokens=… cached_tokens=… ttft_ms=… total_ms=… reasoning_chars=… content=…
          (--active: only the messages on the shown branch, as the app shows them)
  rm      ok action=conv_rm id=…
  export  export id=… format=export|debug data=<the export JSON>   (--debug: the app's debug
          export, every message with its stats and timeline)`

func runConv(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("conv", "conv list|show|rm|export")
	q := fs.String("q", "", "search text (list)")
	limit := fs.Int("limit", 0, "page size (list)")
	cursor := fs.String("cursor", "", "the next_cursor of the previous page (list)")
	debug := fs.Bool("debug", false, "the debug export (export)")
	active := fs.Bool("active", false, "only the shown branch's messages (show)")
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
		qv := url.Values{}
		if *q != "" {
			qv.Set("q", *q)
		}
		if *limit > 0 {
			qv.Set("limit", strconv.Itoa(*limit))
		}
		if *cursor != "" {
			qv.Set("cursor", *cursor)
		}
		path := "/api/v1/conversations"
		if len(qv) > 0 {
			path += "?" + qv.Encode()
		}
		var page struct {
			Conversations []map[string]any `json:"conversations"`
			NextCursor    string           `json:"nextCursor"`
		}
		if err := e.Client().Get(ctx, path, &page); err != nil {
			return err
		}
		for _, c := range page.Conversations {
			running, _ := c["running"].(bool)
			e.rec("conversation", "id", str(c, "id"), "updated", firstOf(str(c, "updatedAt"), str(c, "createdAt")), "model", str(c, "modelKey"),
				"agent", str(c, "chatAgentId"), "running", running, "title", str(c, "title"))
		}
		e.rec("page", "count", len(page.Conversations), "next_cursor", page.NextCursor)
		return nil
	case "show":
		id, err := need()
		if err != nil {
			return err
		}
		var c map[string]any
		if err := e.Client().Get(ctx, "/api/v1/conversations/"+url.PathEscape(id), &c); err != nil {
			return err
		}
		var sampling any
		if s := obj(c["sampling"]); s != nil {
			sampling = s
		}
		e.rec("conversation", "id", str(c, "id"), "title", str(c, "title"), "model", str(c, "modelKey"), "agent", str(c, "chatAgentId"),
			"created", str(c, "createdAt"), "updated", str(c, "updatedAt"), "preserve_thinking", c["preserveThinking"], "sampling", sampling,
			"system_prompt", str(c, "systemPrompt"))
		for _, mm := range list(c["messages"]) {
			m := obj(mm)
			isActive := true
			if a, ok := m["isActive"].(bool); ok {
				isActive = a
			}
			if *active && !isActive {
				continue
			}
			pairs := []any{"id", str(m, "id"), "role", str(m, "role"), "active", isActive, "parent", str(m, "parentId"), "created", str(m, "createdAt")}
			if st := obj(m["stats"]); st != nil {
				pairs = append(pairs, "gen_tps", numOrNil(st, "tps"), "prompt_tps", numOrNil(st, "promptTps"), "gen_tokens", numOrNil(st, "genTokens"),
					"prompt_tokens", numOrNil(st, "promptTokens"), "cached_tokens", numOrNil(st, "cachedTokens"), "ttft_ms", numOrNil(st, "ttftMs"),
					"total_ms", numOrNil(st, "totalMs"))
			}
			if r := str(m, "reasoning"); r != "" {
				pairs = append(pairs, "reasoning_chars", len([]rune(r)))
			}
			pairs = append(pairs, "content", str0(str(m, "content")))
			e.rec("message", pairs...)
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
		e.ok("conv_rm", "id", id)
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
		e.rec("export", "id", id, "format", format, "data", payload(raw))
		return nil
	}
	return usagef("conv: unknown subcommand %q", sub)
}

// payload is a body as a record's last field: compact JSON, or the text quoted.
func payload(raw []byte) any {
	var b bytes.Buffer
	if json.Valid(raw) && json.Compact(&b, raw) == nil {
		return tail(b.String())
	}
	return str0(string(raw))
}

const helpDownloads = `tdbg downloads [list] [--watch] | add <owner/repo> <file> | add --url URL | pause|resume|cancel|rm <id>

  list               GET /api/v1/downloads, one record per download:
                     download id=… status=… received=… total=… pct=… bps=… name=… repo=… url=… error=…
  --watch            the download records (each with t=) every --interval, until none is queued or
                     downloading
  add REPO FILE      POST /api/v1/downloads {repo, rfilename}, as the Discover screen queues a file
  add --url URL      POST /api/v1/downloads {url}
                     ok action=download_add data=<the daemon's answer>
  pause|resume|cancel|rm <id>    ok action=download_<verb> id=…`

func runDownloads(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("downloads", "downloads …")
	rawURL := fs.String("url", "", "a direct URL (add)")
	watch := fs.Bool("watch", false, "follow the list until nothing is queued or downloading")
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
			var dl struct {
				Downloads []map[string]any `json:"downloads"`
			}
			if err := e.Client().Get(ctx, "/api/v1/downloads", &dl); err != nil {
				return err
			}
			var t any
			if *watch {
				t = clock(time.Now())
			}
			busy := false
			for _, d := range dl.Downloads {
				rec, _ := num(d, "received")
				tot, _ := num(d, "total")
				var pct any
				if tot > 0 {
					pct = rec / tot * 100
				}
				status := str(d, "status")
				busy = busy || status == "queued" || status == "downloading"
				e.rec("download", "t", t, "id", str(d, "id"), "status", status, "received", rec, "total", numOrNil(d, "total"), "pct", pct,
					"bps", numOrNil(d, "bytesPerSec"), "name", firstOf(str(d, "name"), str(d, "rfilename")), "repo", str(d, "repo"), "url", str(d, "url"),
					"error", str(d, "error"))
			}
			if !*watch || !busy {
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
		e.ok("download_add", "data", payload(out))
		return nil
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
		e.ok("download_"+sub, "id", pos[1])
		return nil
	}
	return usagef("downloads: unknown subcommand %q", sub)
}

const helpHW = `tdbg hw [--watch] [--count N]

The daemon's hardware view: sysinfo <fields> (GET /api/v1/sysinfo) and hwstats <fields>
(GET /api/v1/hwstats). --watch: an hwstats record (with t=) every --interval; --count stops
after N.`

func runHW(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("hw", "hw [--watch]")
	watch := fs.Bool("watch", false, "poll every --interval")
	count := fs.Int("count", 0, "stop after N records (--watch)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	if !*watch {
		sys, err := e.get(ctx, "/api/v1/sysinfo")
		if err != nil {
			return err
		}
		hw, err := e.get(ctx, "/api/v1/hwstats")
		if err != nil {
			return err
		}
		e.rec("sysinfo", flatten("", sys)...)
		e.rec("hwstats", flatten("", hw)...)
		return nil
	}
	for n := 0; *count == 0 || n < *count; n++ {
		if n > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(e.Interval):
			}
		}
		hw, err := e.get(ctx, "/api/v1/hwstats")
		if err != nil {
			e.warn("hwstats failed", errorPairs(e, err)...)
			continue
		}
		e.rec("hwstats", append([]any{"t", clock(time.Now())}, flatten("", hw)...)...)
	}
	return nil
}

const helpEvents = `tdbg events

GET /api/v1/events, the daemon's invalidation stream (what makes the app's screens refresh):
event t=… event=… id=… data=<payload>, until interrupted. -v adds comment records (keep-alives).`

func runEvents(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("events", "events")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	return streamSSE(ctx, e, "/api/v1/events", "", func(m client.SSEMessage) {
		e.rec("event", "t", clock(time.Now()), "event", m.Event, "id", m.ID, "data", payload([]byte(m.Data)))
	}, func(c string) {
		if e.Verbose {
			e.rec("comment", "t", clock(time.Now()), "text", c)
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
			e.warn("stream failed; retrying", "path", path, "error", err.Error(), "retry_s", delay)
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

  response method=… path=… status=… content_type=… ms=… body=<JSON, or the text quoted>
  header name=… value=…                       with -v, one per response header
  sse t=… event=… id=… data=<payload>         a text/event-stream answer: one per event as it
                                              arrives, after a response record without body
The exit status is 1 when the status is 400 or more.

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
	start := time.Now()
	resp, err := e.Client().Do(ctx, req)
	if err != nil {
		var ae *client.APIError
		if errors.As(err, &ae) {
			e.rec("response", "method", method, "path", path, "status", ae.Status, "ms", time.Since(start).Milliseconds(), "body", payload([]byte(ae.Body)))
			return exitError(1)
		}
		return err
	}
	defer resp.Body.Close()
	ctype := resp.Header.Get("Content-Type")
	sse := strings.HasPrefix(ctype, "text/event-stream")
	var raw []byte
	if !sse {
		if raw, err = io.ReadAll(resp.Body); err != nil {
			return err
		}
	}
	pairs := []any{"method", method, "path", path, "status", resp.StatusCode, "content_type", ctype, "ms", time.Since(start).Milliseconds()}
	if !sse {
		pairs = append(pairs, "body", payload(raw))
	}
	e.rec("response", pairs...)
	if e.Verbose {
		keys := make([]string, 0, len(resp.Header))
		for k := range resp.Header {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e.rec("header", "name", k, "value", strings.Join(resp.Header[k], ","))
		}
	}
	if !sse {
		return nil
	}
	r := client.NewSSEReader(resp.Body)
	r.OnComment = func(c string) {
		if e.Verbose {
			e.rec("comment", "t", time.Since(start), "text", c)
		}
	}
	for {
		m, err := r.Next()
		if err != nil {
			return nil
		}
		e.rec("sse", "t", time.Since(start), "event", m.Event, "id", m.ID, "data", payload([]byte(m.Data)))
	}
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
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
