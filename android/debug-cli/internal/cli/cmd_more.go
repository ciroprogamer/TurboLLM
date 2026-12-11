package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/client"
	"turbollm.dev/tdbg/internal/kv"
)

const helpBench = `tdbg bench <key> [k=v …] | bench --cancel | bench --save

The app's auto-tune (POST /api/v1/bench {modelKey, base}), as the model dialog's Auto-tune button
starts it: base is the dialog's draft (the saved settings, your k=v on top). It sweeps load
settings and reports each candidate's t/s; progress is followed live from status.bench.
--save keeps the winner (POST /api/v1/bench/save), --cancel stops a run.
The daemon runs it only on a spawned llama-server engine (llama-server-android), not on the in-app
llama.cpp engine: use tdbg perf for that one.`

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
		fmt.Fprintln(e.Out, "auto-tune cancelled")
		return nil
	case *save:
		if err := e.Client().Send(ctx, http.MethodPost, "/api/v1/bench/save", map[string]any{}, nil); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "auto-tune result saved")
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
	fmt.Fprintln(e.Out, "auto-tune started")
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
			if line := fmt.Sprintf("%6.1fs %s  best %s t/s", time.Since(t0).Seconds(), str(b, "step"), fmtNum(b, "bestTps")); str(b, "step") != "" && line[7:] != last {
				fmt.Fprintln(e.Out, line)
				last = line[7:]
			}
			cands := list(b["candidates"])
			for ; seen < len(cands); seen++ {
				c := obj(cands[seen])
				fmt.Fprintf(e.Out, "  candidate %-28s %s t/s  %s\n", str(c, "label"), fmtNum(c, "tps"), compact(mustJSON(c["params"]), 300))
			}
			if done, _ := b["done"].(bool); done || (b != nil && b["running"] == false && time.Since(t0) > 3*time.Second) {
				if er := str(b, "error"); er != "" {
					return fmt.Errorf("auto-tune failed: %s", er)
				}
				if r := obj(b["result"]); r != nil {
					fmt.Fprintf(e.Out, "winner: %s t/s (prefill %s t/s, ttft %sms): %s\n", fmtNum(r, "tps"), fmtNum(r, "prefillTps"), str(r, "ttftMs"), compact(mustJSON(r["params"]), 400))
					fmt.Fprintln(e.Out, "tdbg bench --save keeps it, --cancel discards it")
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(e.Err, "still running in the app: tdbg bench --cancel stops it")
			return ctx.Err()
		case <-time.After(e.Interval):
		}
	}
}

const helpWatch = `tdbg watch [--threads N] [--no-proc]

A dashboard redrawn every --interval (0.5 s by default): the engine and model, the live generation
(phase, pct, the daemon's output-token count and its rate), the session's engine averages, the
activity, and the app process: CPU, busy threads and the cores they ran on, cpuset and oom band,
core clocks and the hottest thermal zone. It only reads, so leave it running in one shell while
you use the app (or tdbg chat) in another. --json prints one sample per tick.`

func runWatch(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("watch", "watch")
	nThreads := fs.Int("threads", 8, "threads to list")
	noProc := fs.Bool("no-proc", false, "skip /proc (Termux cannot read the app's)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := e.needKey(); err != nil {
		return err
	}
	ps := newProcSampler(ctx, e.App())
	tty := isTTY(e.Out)
	var prevTokens int
	var prevAt time.Time
	tick := time.NewTicker(e.Interval)
	defer tick.Stop()
	if tty {
		fmt.Fprint(e.Out, "\x1b[?25l")
		defer fmt.Fprint(e.Out, "\x1b[?25h\n")
	}
	for {
		now := time.Now()
		st, stErr := e.get(ctx, "/api/v1/status")
		act, _ := e.get(ctx, "/api/v1/activity")
		var info any
		var d android.ProcDelta
		var snap *android.ProcSnapshot
		if !*noProc {
			if p, ok := num(st, "engine", "pid"); ok {
				ps.EnginePid = int(p)
			}
			info, d, snap = ps.Sample(ctx)
		}
		lg := obj(st["liveGeneration"])
		tokens := -1
		rate := 0.0
		if lg != nil {
			if n, ok := num(lg, "outputTokens"); ok {
				tokens = int(n)
				if !prevAt.IsZero() && tokens >= prevTokens {
					rate = float64(tokens-prevTokens) / now.Sub(prevAt).Seconds()
				}
				prevTokens, prevAt = tokens, now
			}
		} else {
			prevAt = time.Time{}
		}
		if e.JSON {
			json.NewEncoder(e.Out).Encode(map[string]any{
				"t": now.Format(time.RFC3339Nano), "engine": st["engine"], "model": st["model"], "liveGeneration": lg,
				"daemonTps": rate, "engineStats": st["engineStats"], "activity": act, "proc": info,
			})
		} else {
			var b strings.Builder
			if tty {
				b.WriteString("\x1b[H\x1b[2J")
			}
			fmt.Fprintf(&b, "tdbg watch  %s  every %s  (Ctrl-C to quit)\n\n", now.Format("15:04:05.0"), e.Interval)
			if stErr != nil {
				fmt.Fprintf(&b, "status: %s\n", explain(e, stErr))
			} else {
				eng := obj(st["engine"])
				fmt.Fprintf(&b, "engine   %s (%s) %s\n", str(eng, "name"), str(eng, "id"), strings.ToUpper(str(eng, "state")))
				if m := obj(st["model"]); m != nil {
					fmt.Fprintf(&b, "model    %s %s  ctx %s\n", str(m, "name"), str(m, "quant"), str(m, "ctx"))
				} else {
					b.WriteString("model    none\n")
				}
				if lg != nil {
					fmt.Fprintf(&b, "LIVE     %s %s%%  output %d tok  daemon rate %.1f t/s\n", str(lg, "phase"), str(lg, "pct"), tokens, rate)
				} else {
					b.WriteString("live     idle\n")
				}
				if es := obj(st["engineStats"]); es != nil {
					fmt.Fprintf(&b, "session  %s req  avg prompt %s t/s  avg gen %s t/s\n", str(es, "requests"), fmtNum(es, "avgPromptTps"), fmtNum(es, "avgGenTps"))
				}
			}
			if act != nil {
				fmt.Fprintf(&b, "activity %s\n", compact(mustJSON(act), 160))
			}
			if !*noProc {
				b.WriteString("\n")
				writeProc(&b, ps, d, snap, *nThreads)
			}
			io.WriteString(e.Out, b.String())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// writeProc renders one /proc sample: the process, its busiest threads, the clocks and thermal.
func writeProc(b *strings.Builder, ps *procSampler, d android.ProcDelta, snap *android.ProcSnapshot, n int) {
	if ps.Err != nil {
		fmt.Fprintf(b, "process  %v\n", ps.Err)
		return
	}
	if snap == nil {
		b.WriteString("process  (first sample)\n")
		return
	}
	fmt.Fprintf(b, "process  pid %d  CPU %.0f%%  RSS %.0f MiB  threads %d  cpuset %s  oom %s (%s)\n",
		snap.Pid, d.CPUPct, float64(snap.RSSKB)/1024, snap.Threads, orDash(snap.Cpuset), snap.OomScoreAdj, android.OomLabel(snap.OomScoreAdj))
	busy := d.Busy(1)
	if len(busy) > 0 {
		fmt.Fprintf(b, "%8s  %-16s %6s %4s %5s %s\n", "TID", "THREAD", "CPU%", "CORE", "NICE", "POLICY")
		for i, t := range busy {
			if i >= n {
				fmt.Fprintf(b, "          … %d more\n", len(busy)-n)
				break
			}
			fmt.Fprintf(b, "%8d  %-16s %6.1f %4d %5d %s\n", t.Tid, t.Name, t.CPUPct, t.Processor, t.Nice, android.PolicyName(t.Policy))
		}
	}
	freqs := android.ReadCPUFreqs()
	known := false
	for _, f := range freqs {
		known = known || f.CurKHz > 0
	}
	if known {
		b.WriteString("clocks   ")
		for _, f := range freqs {
			if !f.Online {
				fmt.Fprintf(b, "%d:off ", f.CPU)
				continue
			}
			fmt.Fprintf(b, "%d:%d/%d ", f.CPU, f.CurKHz/1000, f.MaxKHz/1000)
		}
		b.WriteString("MHz\n")
	}
	if z := android.ReadThermal(); len(z) > 0 {
		b.WriteString("thermal  ")
		for i, t := range z {
			if i >= 4 {
				break
			}
			fmt.Fprintf(b, "%s %.1f°C  ", firstOf(t.Type, t.Name), float64(t.MilliC)/1000)
		}
		b.WriteString("\n")
	}
}

const helpLogs = `tdbg logs engine|requests|daemon|llama [-f] [--tail N] [--model KEY]

  engine     the engine log, as the app's Monitor shows it (GET /api/v1/engine/logs, -f follows
             /engine/logs/stream). It holds the [turbollm] lines with the exact llama-server
             options the app loaded the model with
  requests   the request log: every generation with its ttft, duration, prompt and generation
             t/s (GET /api/v1/requests, -f follows /requests/stream)
  daemon     the daemon's own log (files/daemon.log), via run-as: debug builds only
  llama      llama.cpp's native log of the in-app engine (cache/turbollm/llama-engine.log), via
             run-as: debug builds only (tdbg logcat shows the same lines live on any build)`

func runLogs(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("logs", "logs engine|requests|daemon|llama")
	follow := fs.Bool("f", false, "follow")
	tail := fs.Int("tail", 200, "lines to show first")
	model := fs.String("model", "", "the engine log of this loaded model (multi-model)")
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
		q := url.Values{"tail": {strconv.Itoa(*tail)}}
		if *model != "" {
			q.Set("model", *model)
		}
		var logs struct {
			Lines []string `json:"lines"`
			Slots []string `json:"slots"`
		}
		if err := e.Client().Get(ctx, "/api/v1/engine/logs?"+q.Encode(), &logs); err != nil {
			return err
		}
		for _, l := range logs.Lines {
			fmt.Fprintln(e.Out, l)
		}
		if !*follow {
			return nil
		}
		return streamEngineLog(ctx, e, *model, func(l string) { fmt.Fprintln(e.Out, l) })
	case "requests":
		if err := e.needKey(); err != nil {
			return err
		}
		var rl struct {
			Entries []map[string]any `json:"entries"`
		}
		if err := e.Client().Get(ctx, "/api/v1/requests?limit="+strconv.Itoa(*tail), &rl); err != nil {
			return err
		}
		for _, en := range rl.Entries { // oldest first; limit keeps the newest
			printRequest(e, en)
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
				printRequest(e, en)
			}
		}, nil)
	case "daemon", "llama":
		path := "files/daemon.log"
		if which == "llama" {
			path = "cache/turbollm/llama-engine.log"
		}
		app := e.App()
		if !*follow {
			out, err := app.RunAs(ctx, "tail", "-n", strconv.Itoa(*tail), path)
			if err != nil {
				return err
			}
			_, err = io.WriteString(e.Out, out)
			return err
		}
		cmd := exec.CommandContext(ctx, "run-as", app.Package, "tail", "-n", strconv.Itoa(*tail), "-f", path)
		cmd.Stdout, cmd.Stderr = e.Out, e.Err
		if err := cmd.Run(); err != nil && ctx.Err() == nil {
			return fmt.Errorf("run-as %s tail -f %s: %w (release builds refuse run-as)", app.Package, path, err)
		}
		return nil
	}
	return usagef("logs: unknown log %q (engine, requests, daemon, llama)", which)
}

func printRequest(e *Env, en map[string]any) {
	if e.JSON {
		json.NewEncoder(e.Out).Encode(en)
		return
	}
	ts := ""
	if t, ok := num(en, "ts"); ok {
		ts = time.UnixMilli(int64(t)).Format("15:04:05.000")
	}
	status := orDash(str(en, "status"))
	if er := obj(en["error"]); er != nil {
		status += " " + str(er, "code")
	}
	fmt.Fprintf(e.Out, "%s %-9s %-6s %-28s ttft %6sms  dur %7sms  prompt %5s tok %6s t/s  gen %5s tok %6s t/s  %s\n",
		ts, str(en, "source"), status, orDash(str(en, "modelKey")),
		orDash(str(en, "timings", "ttftMs")), orDash(str(en, "timings", "durationMs")),
		str(en, "tokens", "prompt"), fmtNum(obj(en["tokens"]), "promptTps"), str(en, "tokens", "completion"), fmtNum(obj(en["tokens"]), "genTps"),
		str(en, "finishReason"))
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

The app process's logcat (logcat --pid=<app pid>), by default only the app's own tags:
TurboLLM (the app), TurboLLMSdk (the in-app SDK server and engines), turbollm-llama (llama.cpp
and ggml's native output from the in-app engine: model load, backends, KV cache, timings).
--all shows every tag of the process, --dump prints the buffer and exits.`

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
	cmd.Stdout, cmd.Stderr = e.Out, e.Err
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("logcat: %w", err)
	}
	return nil
}

const helpProc = `tdbg proc [--watch] [--threads N]

The app process as the kernel schedules it, from /proc and /sys (read-only): CPU use, every busy
thread with the core it last ran on, its nice and policy, the process's cpuset (top-app when on
screen) and oom band, every core's clock against its max, and the thermal zones. --watch redraws
every --interval; the CPU figures are over the last interval (100% = one full core).`

func runProc(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("proc", "proc [--watch]")
	watch := fs.Bool("watch", false, "redraw every --interval")
	nThreads := fs.Int("threads", 24, "threads to list")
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
	tty := isTTY(e.Out)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.Interval):
		}
		info, d, snap := ps.Sample(ctx)
		if e.JSON {
			json.NewEncoder(e.Out).Encode(map[string]any{"t": time.Now().Format(time.RFC3339Nano), "summary": info, "threads": d.Threads,
				"cpuset": snapField(snap, func(s *android.ProcSnapshot) any { return s.Cpuset }), "freqs": android.ReadCPUFreqs(), "thermal": android.ReadThermal()})
		} else {
			var b strings.Builder
			if *watch && tty {
				b.WriteString("\x1b[H\x1b[2J")
			}
			writeProc(&b, ps, d, snap, *nThreads)
			if snap != nil && len(snap.Cgroups) > 0 {
				fmt.Fprintf(&b, "cgroups  %s\n", strings.Join(snap.Cgroups, "  "))
			}
			io.WriteString(e.Out, b.String())
		}
		if !*watch {
			return nil
		}
	}
}

func snapField(s *android.ProcSnapshot, f func(*android.ProcSnapshot) any) any {
	if s == nil {
		return nil
	}
	return f(s)
}

const helpEngineDirect = `tdbg engine-direct props|slots|metrics|health|get <path> [--sdk-url U --sdk-token T]

Read-only GETs to the in-app SDK server, i.e. llama-server's engine inside the app process, to
see what the daemon cannot show: /props (the loaded model's settings as the engine applied them:
n_ctx, threads, batch, samplers), /slots (each slot's n_decoded, n_ctx, sampling params, live),
/metrics (Prometheus counters, when the model was loaded with extraArgs+=--metrics).
It never sends anything that generates or changes state: those go through the daemon.

The server's address and token are read from the "sdk-server <url> <token>" line a debug build
logs once per process (logcat -s TurboLLMSdk); a release build does not log them. --watch repeats
every --interval (slots: n_decoded per tick).`

func runEngineDirect(ctx context.Context, e *Env, args []string) error {
	fs := e.flags("engine-direct", "engine-direct props|slots|metrics|health|get <path>")
	sdkURL := fs.String("sdk-url", "", "the SDK server's URL (default: from logcat)")
	sdkToken := fs.String("sdk-token", "", "its token (default: from logcat)")
	watch := fs.Bool("watch", false, "repeat every --interval")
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
	if e.Verbose {
		fmt.Fprintf(e.Err, "sdk server %s\n", srv.URL)
	}
	for {
		code, raw, ctype, err := sdkGet(ctx, srv, path, 10*time.Second)
		if err != nil {
			return fmt.Errorf("GET %s%s: %w (the app restarted? the address changes per process: tdbg logcat --dump --tags TurboLLMSdk)", srv.URL, path, err)
		}
		if code >= 400 {
			fmt.Fprintf(e.Err, "HTTP %d\n", code)
		}
		if *watch && pos[0] == "slots" && !e.JSON {
			n, ok := slotsDecoded(raw)
			fmt.Fprintf(e.Out, "%s n_decoded %d (processing %v)\n", time.Now().Format("15:04:05.000"), n, ok)
		} else if strings.Contains(ctype, "json") {
			e.printRaw(raw)
		} else {
			e.Out.Write(raw)
		}
		if !*watch {
			if code >= 400 {
				return fmt.Errorf("HTTP %d", code)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.Interval):
		}
	}
}
