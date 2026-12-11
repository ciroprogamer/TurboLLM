package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/client"
	"turbollm.dev/tdbg/internal/kv"
)

const helpBench = `tdbg bench <key> [k=v …] [--no-follow] | bench --cancel | bench --save

The app's auto-tune (POST /api/v1/bench {modelKey, base}), as the model dialog's Auto-tune button
starts it: base is the dialog's draft (the saved settings, the k=v on top). It sweeps load
settings and measures each candidate; progress is followed from status.bench.
--save keeps the winner (POST /api/v1/bench/save), --cancel stops a run.
The daemon runs it only on a spawned llama-server engine (llama-server-android), not on the in-app
llama.cpp engine: tdbg perf measures that one.

records:
  ok action=bench_start model=… base=…
  bench t=… step=… best_tps=…                                       on every change
  bench_candidate label=… outcome=… tps=… ttft_ms=… vram_mb=… params=…   one per finished candidate
  bench_result tps=… prefill_tps=… ttft_ms=… vram_mb=… params=…
  ok action=bench_cancel | ok action=bench_save`

func runBench(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("bench", "bench <key> [k=v …] | --cancel | --save")
	cancel := fs.Bool("cancel", false, "cancel the running auto-tune")
	save := fs.Bool("save", false, "save the finished auto-tune's winner")
	noFollow := fs.Bool("no-follow", false, "return once started")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	switch {
	case *cancel:
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/bench/cancel", map[string]any{}, nil); err != nil {
			return err
		}
		e.ok("bench_cancel")
		return nil
	case *save:
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/bench/save", map[string]any{}, nil); err != nil {
			return err
		}
		e.ok("bench_save")
		return nil
	}
	if len(pos) < 1 {
		return usagef("usage: tdbg bench <key> [k=v …]")
	}
	key := pos[0]
	body := map[string]any{"modelKey": key}
	if len(pos) > 1 {
		engine, _ := activeEngineID(ctx, e)
		d, err := modelDetail(ctx, e, key, engine)
		if err != nil {
			return err
		}
		base := map[string]any{}
		for k, v := range obj(d["saved"]) {
			base[k] = v
		}
		if base, err = kv.Apply(base, obj(d["profile"]), pos[1:]); err != nil {
			return usagef("%v", err)
		}
		base["userSetOnly"] = true
		body["base"] = base
	}
	e.foreground(ctx)
	if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/bench", body, nil); err != nil {
		return err
	}
	var base any
	if b := body["base"]; b != nil {
		base = tail(mustJSON(b))
	}
	e.ok("bench_start", "model", key, "base", base)
	if *noFollow {
		return nil
	}
	t0 := time.Now()
	seen := 0
	last := ""
	for {
		st, err := e.get(ctx, "/api/v1/status")
		if err == nil {
			b := obj(st["bench"])
			if sig := str(b, "step") + "|" + str(b, "bestTps"); str(b, "step") != "" && sig != last {
				e.rec("bench", "t", time.Since(t0), "step", str(b, "step"), "best_tps", numOrNil(b, "bestTps"))
				last = sig
			}
			cands := list(b["candidates"])
			for ; seen < len(cands); seen++ {
				c := obj(cands[seen])
				e.rec("bench_candidate", "label", str(c, "label"), "outcome", str(c, "outcome"), "tps", numOrNil(c, "tps"), "ttft_ms", numOrNil(c, "ttftMs"),
					"vram_mb", numOrNil(c, "vramMb"), "params", tail(mustJSON(c["params"])))
			}
			if done, _ := b["done"].(bool); done || (b != nil && b["running"] == false && time.Since(t0) > 3*time.Second) {
				if er := str(b, "error"); er != "" {
					return fmt.Errorf("auto-tune failed: %s", er)
				}
				if r := obj(b["result"]); r != nil {
					e.rec("bench_result", "tps", numOrNil(r, "tps"), "prefill_tps", numOrNil(r, "prefillTps"), "ttft_ms", numOrNil(r, "ttftMs"),
						"vram_mb", numOrNil(r, "vramMb"), "params", tail(mustJSON(r["params"])))
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			e.warn("the auto-tune is still running in the app: tdbg bench --cancel stops it")
			return ctx.Err()
		case <-time.After(e.Interval):
		}
	}
}

const helpWatch = `tdbg watch [--count N] [--threads N] [--no-proc]

Samples every --interval (0.5 s by default) what the daemon and the kernel say, and writes the
records below each time. It only reads, so it can run while the app is used, or while tdbg chat
runs in another shell. --count stops after N samples.

  watch t=… <the status fields: engine_state model_key gen_phase gen_pct gen_tok requests
            avg_prompt_tps avg_gen_tps …> daemon_now_tps=… activity_items=… engine_generating=…
  process t=… pid=… cpu_pct=… rss_mb=… threads=… cpuset=… oom_score_adj=… oom_band=…
  thread t=… tid=… name=… cpu_pct=… core=… nice=… policy=…       the busiest (--threads)
  clocks t=… cur_mhz=… max_mhz=…                                  per core, comma-separated by core
                                                                  number (off = offline)
  thermal t=… zone=… type=… temp_c=…                              the 4 hottest zones

cpu_pct is over the last interval, 100 per busy core. A spawned engine (llama-server-android)
is counted with the app: its threads are named engine:<name>.`

func runWatch(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("watch", "watch")
	count := fs.Int("count", 0, "stop after N samples (0 = until interrupted)")
	nThreads := fs.Int("threads", 8, "threads per sample")
	noProc := fs.Bool("no-proc", false, "skip /proc (Termux cannot read the app's)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	ps := newProcSampler(ctx, e.App())
	var prevTokens int
	var prevAt time.Time
	if !*noProc {
		if st, err := e.get(ctx, "/api/v1/status"); err == nil {
			if p, ok := num(st, "engine", "pid"); ok {
				ps.EnginePid = int(p)
			}
		}
		ps.Sample(ctx) // baseline: the first sample's CPU figures are over a full interval
	}
	tick := time.NewTicker(e.Interval)
	defer tick.Stop()
	for n := 0; *count == 0 || n < *count; n++ {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		now := time.Now()
		t := clock(now)
		st, stErr := e.get(ctx, "/api/v1/status")
		if stErr != nil {
			e.warn("status failed", append([]any{"t", t}, errorPairs(e, stErr)...)...)
		} else {
			var rate any
			if lg := obj(st["liveGeneration"]); lg != nil {
				if v, ok := num(lg, "outputTokens"); ok {
					tokens := int(v)
					if !prevAt.IsZero() && tokens >= prevTokens {
						rate = float64(tokens-prevTokens) / now.Sub(prevAt).Seconds()
					}
					prevTokens, prevAt = tokens, now
				}
			} else {
				prevAt = time.Time{}
			}
			pairs := append([]any{"t", t}, statusPairs(st)...)
			pairs = append(pairs, "daemon_now_tps", rate)
			if act, err := e.get(ctx, "/api/v1/activity"); err == nil {
				gen, _ := act["engineGenerating"].(bool)
				pairs = append(pairs, "activity_items", len(list(act["items"])), "engine_generating", gen)
			}
			e.rec("watch", pairs...)
			if p, ok := num(st, "engine", "pid"); ok {
				ps.EnginePid = int(p)
			}
		}
		if !*noProc {
			_, d, snap := ps.Sample(ctx)
			emitProc(e, t, ps, d, snap, *nThreads, false)
		}
	}
	return nil
}

// emitProc writes one /proc sample: the process, its busiest threads, the clocks and thermal.
func emitProc(e *Env, t string, ps *procSampler, d android.ProcDelta, snap *android.ProcSnapshot, nThreads int, cgroups bool) {
	if ps.Err != nil {
		e.warn("no process sample", "t", t, "error", ps.Err.Error())
		return
	}
	if snap == nil {
		return
	}
	// No interval behind this snapshot (the first one, or the engine process changed): no CPU figures.
	var cpu any
	if d.Seconds > 0 {
		cpu = d.CPUPct
	}
	pairs := []any{"t", t, "pid", snap.Pid, "cpu_pct", cpu, "rss_mb", float64(snap.RSSKB) / 1024, "threads", snap.Threads,
		"cpuset", snap.Cpuset, "oom_score_adj", snap.OomScoreAdj, "oom_band", android.OomLabel(snap.OomScoreAdj)}
	if ps.EnginePid > 0 && ps.EnginePid != snap.Pid {
		pairs = append(pairs, "engine_pid", ps.EnginePid)
	}
	if cgroups {
		pairs = append(pairs, "cgroups", snap.Cgroups)
	}
	e.rec("process", pairs...)
	for i, th := range d.Busy(1) {
		if i >= nThreads {
			break
		}
		e.rec("thread", "t", t, "tid", th.Tid, "name", th.Name, "cpu_pct", th.CPUPct, "core", th.Processor, "nice", th.Nice,
			"policy", android.PolicyName(th.Policy), "state", th.State)
	}
	freqs := android.ReadCPUFreqs()
	known := false
	var cur, max []string
	for _, f := range freqs {
		known = known || f.CurKHz > 0
		if !f.Online {
			cur, max = append(cur, "off"), append(max, "off")
			continue
		}
		cur, max = append(cur, strconv.FormatInt(f.CurKHz/1000, 10)), append(max, strconv.FormatInt(f.MaxKHz/1000, 10))
	}
	if known {
		e.rec("clocks", "t", t, "cur_mhz", cur, "max_mhz", max)
	}
	for i, z := range android.ReadThermal() {
		if i >= 4 {
			break
		}
		e.rec("thermal", "t", t, "zone", z.Name, "type", z.Type, "temp_c", float64(z.MilliC)/1000)
	}
}

const helpLogs = `tdbg logs engine|requests|daemon|llama [-f] [--tail N] [--model KEY] [--bodies]

  engine     the engine log, as the app's Monitor shows it (GET /api/v1/engine/logs; -f follows
             /engine/logs/stream). It holds the [turbollm] lines with the exact llama-server
             options the app loaded the model with.     engine_log line=…
  requests   the request log: every generation with its ttft, duration, prompt and generation
             t/s (GET /api/v1/requests; -f follows /requests/stream), oldest first:
             request id=… ts=… source=… harness=… model=… status=… error_code=… error_message=…
                     ttft_ms=… duration_ms=… prompt_tokens=… completion_tokens=… prompt_tps=…
                     gen_tps=… finish=… stream=… messages=… tools=… params=…
             --bodies: request_body id=… which=request|response data=…, when the app captured
             them (settings set requestLog.captureBodies=true)
  daemon     the daemon's own log (files/daemon.log), via run-as: debug builds only.
             daemon_log line=…
  llama      llama.cpp's native log of the in-app engine (cache/turbollm/llama-engine.log), via
             run-as: debug builds only (tdbg logcat has the same lines on any build).
             llama_log line=…`

func runLogs(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("logs", "logs engine|requests|daemon|llama")
	follow := fs.Bool("f", false, "follow")
	tailN := fs.Int("tail", 200, "lines (or requests) to show first")
	model := fs.String("model", "", "the engine log of this loaded model (multi-model)")
	bodies := fs.Bool("bodies", false, "the captured request and response bodies (requests)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	which := "engine"
	if len(pos) > 0 {
		which = pos[0]
	}
	switch which {
	case "engine":
		if err := e.needKey(); err != nil {
			return err
		}
		q := url.Values{"tail": {strconv.Itoa(*tailN)}}
		if *model != "" {
			q.Set("model", *model)
		}
		var logs struct {
			Lines []string `json:"lines"`
		}
		if err := e.Client().Get(ctx, "/api/v1/engine/logs?"+q.Encode(), &logs); err != nil {
			return err
		}
		for _, l := range logs.Lines {
			e.rec("engine_log", "line", tail(l))
		}
		if !*follow {
			return nil
		}
		return streamEngineLog(ctx, e, *model, func(l string) { e.rec("engine_log", "line", tail(l)) })
	case "requests":
		if err := e.needKey(); err != nil {
			return err
		}
		var rl struct {
			Entries []map[string]any `json:"entries"`
		}
		if err := e.Client().Get(ctx, "/api/v1/requests?limit="+strconv.Itoa(*tailN), &rl); err != nil {
			return err
		}
		for _, en := range rl.Entries { // oldest first; limit keeps the newest
			emitRequest(e, en, *bodies)
		}
		if !*follow {
			return nil
		}
		return streamSSE(ctx, e, "/api/v1/requests/stream", "", func(m client.SSEMessage) {
			if m.Event != "entry" {
				return
			}
			var en map[string]any
			if json.Unmarshal([]byte(m.Data), &en) == nil {
				emitRequest(e, en, *bodies)
			}
		}, nil)
	case "daemon", "llama":
		path := "files/daemon.log"
		if which == "llama" {
			path = "cache/turbollm/llama-engine.log"
		}
		kind := which + "_log"
		app := e.App()
		targs := []string{app.Package, "tail", "-n", strconv.Itoa(*tailN)}
		if *follow {
			targs = append(targs, "-f")
		}
		targs = append(targs, path)
		cmd := exec.CommandContext(ctx, "run-as", targs...)
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		var errb strings.Builder
		cmd.Stderr = &errb
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("run-as: %w (run-as exists on Android only)", err)
		}
		readLines(out, func(l string) { e.rec(kind, "line", tail(l)) })
		if err := cmd.Wait(); err != nil && ctx.Err() == nil {
			return fmt.Errorf("run-as %s tail %s: %v: %s (release builds refuse run-as)", app.Package, path, err, strings.TrimSpace(errb.String()))
		}
		return nil
	}
	return usagef("logs: unknown log %q (engine, requests, daemon, llama)", which)
}

// emitRequest writes one request log entry (RequestLogEntry, observability/request-log.ts).
func emitRequest(e *Env, en map[string]any, bodies bool) {
	var ts any
	if t, ok := num(en, "ts"); ok {
		ts = clock(time.UnixMilli(int64(t)))
	}
	var params any
	if p := obj(en["params"]); len(p) > 0 {
		params = p
	}
	stream, _ := en["stream"].(bool)
	e.rec("request", "id", str(en, "id"), "ts", ts, "source", str(en, "source"), "harness", str(en, "harness"), "model", str(en, "modelKey"),
		"remote", str(en, "remote"), "status", numOrNil(en, "status"), "error_code", str(en, "error", "code"), "error_message", str(en, "error", "message"),
		"ttft_ms", numOrNil(en, "timings", "ttftMs"), "duration_ms", numOrNil(en, "timings", "durationMs"),
		"prompt_tokens", numOrNil(en, "tokens", "prompt"), "completion_tokens", numOrNil(en, "tokens", "completion"),
		"prompt_tps", numOrNil(en, "tokens", "promptTps"), "gen_tps", numOrNil(en, "tokens", "genTps"), "finish", str(en, "finishReason"),
		"stream", stream, "messages", numOrNil(en, "counts", "messages"), "tools", numOrNil(en, "counts", "tools"), "params", params)
	if b := obj(en["bodies"]); bodies && b != nil {
		for _, which := range []string{"request", "response"} {
			if s, ok := b[which].(string); ok && s != "" {
				e.rec("request_body", "id", str(en, "id"), "which", which, "data", payload([]byte(s)))
			}
		}
	}
}

// streamEngineLog follows /api/v1/engine/logs/stream, as the app's Monitor does (each line event is {line}).
func streamEngineLog(ctx context.Context, e *Env, model string, f func(string)) error {
	path := "/api/v1/engine/logs/stream"
	if model != "" {
		path += "?model=" + url.QueryEscape(model)
	}
	return streamSSE(ctx, e, path, "", func(m client.SSEMessage) {
		if m.Event != "line" {
			return
		}
		var l struct {
			Line string `json:"line"`
		}
		if json.Unmarshal([]byte(m.Data), &l) == nil {
			f(l.Line)
		}
	}, nil)
}

const helpLogcat = `tdbg logcat [--all] [--dump] [--tags T1,T2]

The app process's logcat (logcat -v threadtime --pid=<app pid>), by default only the app's own
tags: TurboLLM (the app), TurboLLMSdk (the in-app SDK server and engines), turbollm-llama
(llama.cpp and ggml's native output from the in-app engine: model load, backends, KV cache,
timings). --all: every tag of the process. --dump: the buffer, then exit; otherwise it follows.

  logcat date=… time=… pid=… tid=… level=V|D|I|W|E|F tag=… msg=…
  logcat line=…        a line that is not a log entry (buffer markers)`

var reLogcat = regexp.MustCompile(`^(\d\d-\d\d)\s+(\d\d:\d\d:\d\d\.\d+)\s+(\d+)\s+(\d+)\s+([VDIWEFS])\s+(.*?)\s*: (.*)$`)

func runLogcat(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("logcat", "logcat [--all] [--dump]")
	all := fs.Bool("all", false, "every tag of the app process")
	dump := fs.Bool("dump", false, "print the buffer and exit")
	tags := fs.String("tags", "TurboLLM,TurboLLMSdk,turbollm-llama", "tags to show")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	pid := e.App().Pid(ctx)
	if pid == 0 {
		return fmt.Errorf("%s is not running (tdbg app start)", e.Package)
	}
	largs := []string{"-v", "threadtime", "--pid=" + strconv.Itoa(pid)}
	if *dump {
		largs = append(largs, "-d")
	}
	if !*all {
		largs = append(largs, "-s")
		for _, t := range strings.Split(*tags, ",") {
			if t = strings.TrimSpace(t); t != "" {
				largs = append(largs, t+":V")
			}
		}
	}
	cmd := exec.CommandContext(ctx, "logcat", largs...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("logcat: %w", err)
	}
	readLines(out, func(l string) {
		if m := reLogcat.FindStringSubmatch(l); m != nil {
			pid, _ := strconv.Atoi(m[3])
			tid, _ := strconv.Atoi(m[4])
			e.rec("logcat", "date", m[1], "time", m[2], "pid", pid, "tid", tid, "level", m[5], "tag", m[6], "msg", str0(m[7]))
			return
		}
		if strings.TrimSpace(l) != "" {
			e.rec("logcat", "line", tail(l))
		}
	})
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("logcat: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

const helpProc = `tdbg proc [--watch] [--count N] [--threads N]

The app process as the kernel schedules it, from /proc and /sys (read-only), over one interval:
the same process, thread, clocks and thermal records as tdbg watch (the process record adds
cgroups=…), without the daemon's. --watch repeats every --interval; --count stops after N.`

func runProc(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("proc", "proc [--watch]")
	watch := fs.Bool("watch", false, "repeat every --interval")
	count := fs.Int("count", 0, "stop after N samples (--watch)")
	nThreads := fs.Int("threads", 24, "threads per sample")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ps := newProcSampler(ctx, e.App())
	if e.Key != "" { // the spawned engine's process too, when the daemon says there is one
		if st, err := e.get(ctx, "/api/v1/status"); err == nil {
			if p, ok := num(st, "engine", "pid"); ok {
				ps.EnginePid = int(p)
			}
		}
	}
	if _, _, snap := ps.Sample(ctx); snap == nil && ps.Err != nil {
		return ps.Err
	}
	n := 1
	if *watch {
		n = *count
	}
	for i := 0; n == 0 || i < n; i++ {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.Interval):
		}
		_, d, snap := ps.Sample(ctx)
		emitProc(e, clock(time.Now()), ps, d, snap, *nThreads, true)
	}
	return nil
}

const helpEngineDirect = `tdbg engine-direct props|slots|metrics|health|get <path> [--watch] [--count N] [--sdk-url U --sdk-token T]

Read-only GETs to the in-app SDK server, i.e. llama-server's engine inside the app process, to
see what the daemon cannot show: /props (the loaded model's settings as the engine applied them:
n_ctx, threads, batch, samplers), /slots (each slot's n_decoded, n_ctx, sampling params, live),
/metrics (Prometheus counters, when the model was loaded with extraArgs+=--metrics).
It never sends anything that generates or changes state: those go through the daemon.

  engine_response path=… status=… content_type=… ms=… body=<JSON, or the text quoted>
  metric name=… labels=… value=…            metrics: one per sample line (after a body-less
                                            engine_response)
  slots t=… n_decoded=… processing=…        slots --watch: one per interval
The exit status is 1 when the status is 400 or more.

The server's address and token are read from the "sdk-server <url> <token>" line a debug build
logs once per process (logcat -s TurboLLMSdk); a release build does not log them.`

var reMetric = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(\S+)`)

func runEngineDirect(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("engine-direct", "engine-direct props|slots|metrics|health|get <path>")
	sdkURL := fs.String("sdk-url", "", "the SDK server's URL (default: from logcat)")
	sdkToken := fs.String("sdk-token", "", "its token (default: from logcat)")
	watch := fs.Bool("watch", false, "repeat every --interval")
	count := fs.Int("count", 0, "stop after N requests (--watch)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return usagef("usage: tdbg engine-direct props|slots|metrics|health|get <path>")
	}
	path := ""
	switch pos[0] {
	case "props", "slots", "metrics", "health":
		path = "/" + pos[0]
	case "get":
		if len(pos) < 2 {
			return usagef("usage: tdbg engine-direct get <path>")
		}
		path = pos[1]
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	default:
		return usagef("engine-direct: unknown %q", pos[0])
	}
	srv := android.SDKServer{URL: *sdkURL, Token: *sdkToken}
	if srv.URL == "" {
		if srv, err = e.App().FindSDKServer(ctx); err != nil {
			return err
		}
	}
	n := 1
	if *watch {
		n = *count
	}
	failed := false
	for i := 0; n == 0 || i < n; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(e.Interval):
			}
		}
		start := time.Now()
		code, raw, ctype, err := sdkGet(ctx, srv, path, 10*time.Second)
		if err != nil {
			return fmt.Errorf("GET %s%s: %w (the app restarted? the address changes per process: tdbg logcat --dump --tags TurboLLMSdk)", srv.URL, path, err)
		}
		failed = failed || code >= 400
		switch {
		case *watch && pos[0] == "slots" && code < 400:
			nd, ok := slotsDecoded(raw)
			var v any
			if ok {
				v = nd
			}
			e.rec("slots", "t", clock(time.Now()), "n_decoded", v, "processing", ok)
		case pos[0] == "metrics" && code < 400:
			var t any
			if *watch {
				t = clock(time.Now())
			}
			e.rec("engine_response", "t", t, "path", path, "status", code, "content_type", ctype, "ms", time.Since(start).Milliseconds())
			for _, l := range strings.Split(string(raw), "\n") {
				if m := reMetric.FindStringSubmatch(l); m != nil && !strings.HasPrefix(l, "#") {
					var val any = m[3]
					if f, err := strconv.ParseFloat(m[3], 64); err == nil {
						val = f
					}
					e.rec("metric", "t", t, "name", m[1], "labels", m[2], "value", val)
				}
			}
		default:
			var t any
			if *watch {
				t = clock(time.Now())
			}
			e.rec("engine_response", "t", t, "path", path, "status", code, "content_type", ctype, "ms", time.Since(start).Milliseconds(), "body", payload(raw))
		}
	}
	if failed {
		return exitError(1)
	}
	return nil
}
