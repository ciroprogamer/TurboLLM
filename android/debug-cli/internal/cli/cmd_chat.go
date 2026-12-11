package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/chat"
	"turbollm.dev/tdbg/internal/client"
	"turbollm.dev/tdbg/internal/meter"
)

const helpChat = `tdbg chat <prompt|-> [flags]

One chat turn through the app's own chat pipeline: POST /api/v1/conversations (a new chat, as the
app creates one on Android: the Blank agent, no system prompt, no tools, the loaded model), then
POST /api/v1/conversations/:id/messages, followed exactly as the app's UI follows it. The prompt is
the arguments, or stdin with "-". Nothing is read from stdin otherwise.

Records, in order:
  load, profile, engine_option   how the loaded model was loaded (before the turn)
  turn                           the turn started (conv, mode)
  sample                         every --interval (0.5 s): live t/s from every source, prefill,
                                 the app process (see the README for every field)
  tool_call, notice, compaction, reconnect, stop    as they happen
  frame                          every SSE frame, with --events
  reasoning, reply               the text, Go-quoted, once the turn ended
  result, timings, client, daemon, engine_slots, process    the report

Settings chosen in the app's UI (a default agent, thinking budget, reasoning effort) live in its
WebView and are not visible here: pass them as flags, or create the chat in the app and use --conv.

conversation:
  --conv ID              send into an existing chat (one made in the app included)
  --system TEXT          system prompt of the new chat (Thread settings → System prompt)
  --temp --top-p --top-k --min-p --repeat-penalty --presence-penalty --frequency-penalty N
                         the chat's sampling (Thread settings); with --conv the chat is updated first
  --no-preserve-thinking a new chat that does not resend past reasoning
turn:
  --think-budget N       thinking budget tokens (0 = thinking off; unset = the engine's default)
  --reasoning LEVEL      reasoning effort: off|low|medium|high|xhigh (models that have the control)
  --image FILE           attach an image (repeatable)
  --file FILE            attach a text file (repeatable), as the composer's paperclip does
  --prompt-file FILE     the prompt from a file
  --regenerate           regenerate the chat's last reply instead of sending (needs --conv)
  --stop-after D         stop the reply after D (POST /api/v1/chat/stop, the app's Stop button)
output:
  --no-meter             no sample records
  --no-text              no reasoning/reply records
  --events               a frame record for every SSE frame as it arrives
  --log FILE             also append the sample records to FILE (JSON lines)
measurement:
  --no-poll              do not poll /api/v1/status for the daemon's token count
  --engine-slots         also poll the in-app llama-server's /slots (debug builds; see engine-direct)
  --no-context           no load/profile/engine_option records
  --no-proc              do not sample /proc

SIGINT or SIGTERM stops the reply (as --stop-after does) and the report follows; a second one exits.`

const helpPerf = `tdbg perf [prompt] [-n N] [flags]

Runs the same turn N times through the app's chat pipeline and summarizes the speeds the engine
reported (prompt t/s, generation t/s, TTFT) and the ones measured live. Each run is a new chat
unless --same-conv; between runs it waits until the daemon is idle (a new chat's auto-title runs
on the model after its first reply).

The app's own benchmark (tdbg bench) refuses the in-app engine; this is the in-app path's.

  -n N            runs (default 5)
  --warmup N      runs before the measured ones, not counted (default 1)
  --same-conv     every run in one chat (measures the prompt cache too)
  --vary          start each prompt with its run number: a new chat with an identical prompt can still be
                  served from llama-server's prompt cache (the timings record's cached_tokens shows it)
  --keep          keep the chats (default: delete them afterwards)
  --cooldown D    pause between runs, after the daemon is idle (default 1s)
  --csv FILE      also write one row per run
  --runs-only     only the perf_run and perf_summary records (no per-turn records)
  plus chat's conversation, turn and measurement flags; the default prompt asks for ~300 tokens.

Every per-turn record (tdbg help chat) carries run=N (run=w1 for a warm-up). Then:
  perf_run run=… state=… conv=… ttft_ms=… prompt_tps=… gen_tps=… prompt_tokens=… cached_tokens=…
           gen_tokens=… client_tps=… daemon_tps=… cpu_pct_p50=… cores=… cpuset=… max_temp_c=…
  perf_summary metric=gen_tps|prompt_tps|ttft_ms|client_tps|daemon_tps n=… min=… p10=… p50=…
               p90=… max=… mean=…          over the runs that ended done`

type chatOpts struct {
	conv             string
	system           string
	sampling         map[string]any
	thinkBudget      int
	reasoning        string
	images           []string
	files            []string
	promptFile       string
	regenerate       bool
	stopAfter        time.Duration
	noMeter          bool
	noText           bool
	events           bool
	logPath          string
	noPoll           bool
	engineSlots      bool
	sdkURL, sdkToken string
	noContext        bool
	noProc           bool
	noPreserveThink  bool
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

type optFloat struct {
	set bool
	v   float64
}

func (o *optFloat) String() string { return fmt.Sprint(o.v) }
func (o *optFloat) Set(s string) error {
	_, err := fmt.Sscan(s, &o.v)
	o.set = err == nil
	return err
}

// chatFlags registers chat's flags and returns a function that fills the options once parsed.
func chatFlags(fsName string, e *Env, usageLine string) (*flag.FlagSet, *chatOpts, func()) {
	fs := e.flags(fsName, usageLine)
	o := &chatOpts{thinkBudget: -1}
	var images, files multi
	samp := map[string]*optFloat{}
	for flagName, key := range map[string]string{
		"temp": "temp", "top-p": "topP", "top-k": "topK", "min-p": "minP", "repeat-penalty": "repeatPenalty",
		"presence-penalty": "presencePenalty", "frequency-penalty": "frequencyPenalty",
	} {
		v := &optFloat{}
		samp[key] = v
		fs.Var(v, flagName, "sampling: "+key)
	}
	fs.StringVar(&o.conv, "conv", "", "send into this existing conversation")
	fs.StringVar(&o.system, "system", "", "system prompt for a new conversation")
	fs.IntVar(&o.thinkBudget, "think-budget", -1, "thinking budget tokens (0 = off; -1 = engine default)")
	fs.StringVar(&o.reasoning, "reasoning", "", "reasoning effort: off|low|medium|high|xhigh")
	fs.Var(&images, "image", "attach an image file (repeatable)")
	fs.Var(&files, "file", "attach a text file (repeatable)")
	fs.StringVar(&o.promptFile, "prompt-file", "", "read the prompt from this file")
	fs.BoolVar(&o.regenerate, "regenerate", false, "regenerate the last reply (with --conv)")
	fs.DurationVar(&o.stopAfter, "stop-after", 0, "stop the reply after this long (0 = never)")
	fs.BoolVar(&o.noMeter, "no-meter", false, "no sample records")
	fs.BoolVar(&o.noText, "no-text", false, "no reasoning/reply records")
	fs.BoolVar(&o.events, "events", false, "a frame record for every SSE frame")
	fs.StringVar(&o.logPath, "log", "", "append the sample records to this file (JSON lines)")
	fs.BoolVar(&o.noPoll, "no-poll", false, "do not poll /api/v1/status during the reply")
	fs.BoolVar(&o.engineSlots, "engine-slots", false, "poll the in-app llama-server's /slots too (debug builds)")
	fs.StringVar(&o.sdkURL, "sdk-url", os.Getenv("TDBG_SDK_URL"), "in-app SDK server URL (default: from logcat)")
	fs.StringVar(&o.sdkToken, "sdk-token", os.Getenv("TDBG_SDK_TOKEN"), "in-app SDK server token (default: from logcat)")
	fs.BoolVar(&o.noContext, "no-context", false, "no load/profile/engine_option records")
	fs.BoolVar(&o.noProc, "no-proc", false, "do not sample /proc")
	fs.BoolVar(&o.noPreserveThink, "no-preserve-thinking", false, "a new chat that does not resend past reasoning")
	finish := func() {
		o.images, o.files = images, files
		o.sampling = map[string]any{}
		for k, v := range samp {
			if v.set {
				o.sampling[k] = v.v
			}
		}
	}
	return fs, o, finish
}

// chatSession holds what a chat (or perf) run keeps across turns.
type chatSession struct {
	e        *Env
	o        *chatOpts
	convID   string
	modelKey string
	sdk      *android.SDKServer
	created  []string
	// enginePid is a spawned engine's process, sampled with the app's.
	enginePid  int
	procWarned bool
	// base fields every record of a turn starts with (perf's run=N).
	base []any
}

func (s *chatSession) rec(kind string, pairs ...any) {
	s.e.rec(kind, append(append([]any(nil), s.base...), pairs...)...)
}

// emitLoadContext writes how the loaded model was loaded: the load record, the resolved profile (flattened, the
// k=v syntax load/profile take), and the engine log's [turbollm] lines (the llama-server options the app passed).
func (e *Env) emitLoadContext(ctx context.Context) {
	st, err := e.get(ctx, "/api/v1/status")
	if err != nil {
		return
	}
	engineID := str(st, "engine", "id")
	modelKey := str(st, "model", "key")
	e.rec("load", "engine_id", engineID, "engine_name", str(st, "engine", "name"), "engine_kind", str(st, "engine", "kind"),
		"engine_pid", numOrNil(st, "engine", "pid"), "model_key", modelKey, "model_name", str(st, "model", "name"),
		"quant", str(st, "model", "quant"), "ctx", numOrNil(st, "model", "ctx"), "app_pid", nonZero(e.App().Pid(ctx)),
		"daemon_version", str(st, "version"))
	if modelKey != "" {
		if d, err := modelDetail(ctx, e, modelKey, engineID); err == nil {
			if p := obj(d["profile"]); p != nil {
				e.rec("profile", flatten("", p)...)
			}
		}
	}
	var logs struct {
		Lines []string `json:"lines"`
	}
	if err := e.Client().Get(ctx, "/api/v1/engine/logs?tail=1000", &logs); err == nil {
		for _, l := range engineOptionLines(logs.Lines) {
			e.rec("engine_option", "line", tail(l))
		}
	}
}

// engineOptionMarks pick the engine log's lines that say how the model was loaded: the app's own [turbollm] lines
// (the llama-server options it passed), and llama.cpp's report of what it applied (threads, devices, context, KV
// cache, batch, flash attention, offload).
var engineOptionMarks = []string{"[turbollm]", "system_info:", "device_info", "  - CPU", "  - GPU", "llama_context:", "llama_kv_cache",
	"load_tensors:", "new slot, n_ctx", "n_ctx_seq", "flash_attn", "n_batch", "n_ubatch", "offloaded", "repack", "using device"}

// engineOptionLines is the last load's option lines: from the last "[turbollm] starting engine" on, at most 40.
func engineOptionLines(lines []string) []string {
	from := 0
	for i, l := range lines {
		if strings.Contains(l, "[turbollm] starting engine") {
			from = i
		}
	}
	var out []string
	for _, l := range lines[from:] {
		for _, mk := range engineOptionMarks {
			if strings.Contains(l, mk) {
				out = append(out, strings.TrimSpace(l))
				break
			}
		}
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

func numOrNil(m map[string]any, keys ...string) any {
	if v, ok := num(m, keys...); ok {
		return v
	}
	return nil
}

func nonZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// readPrompt is the prompt: the arguments, stdin for "-", or --prompt-file.
func readPrompt(pos []string, o *chatOpts) (string, error) {
	switch {
	case o.promptFile != "":
		raw, err := os.ReadFile(o.promptFile)
		return strings.TrimRight(string(raw), "\n"), err
	case len(pos) == 1 && pos[0] == "-":
		raw, err := io.ReadAll(os.Stdin)
		return strings.TrimRight(string(raw), "\n"), err
	}
	return strings.Join(pos, " "), nil
}

func runChat(ctx context.Context, e *Env, args []string) error {
	fs, o, finish := chatFlags("chat", e, "chat <prompt|-> [flags]")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	finish()
	if err := e.needKey(); err != nil {
		return err
	}
	prompt, err := readPrompt(pos, o)
	if err != nil {
		return err
	}
	if o.regenerate && o.conv == "" {
		return usagef("--regenerate needs --conv")
	}
	if prompt == "" && !o.regenerate {
		return usagef("no prompt: pass it as arguments, \"-\" to read stdin, or --prompt-file")
	}
	s := &chatSession{e: e, o: o, convID: o.conv}
	if err := s.prepare(ctx); err != nil {
		return err
	}
	res := s.turn(ctx, prompt, true)
	if res.err != nil {
		return res.err
	}
	if res.errFrame != nil {
		return fmt.Errorf("the reply failed: %s: %s", res.errFrame.Code, res.errFrame.Message)
	}
	return nil
}

// prepare brings the app forward, finds the model, and writes the load context.
func (s *chatSession) prepare(ctx context.Context) error {
	e, o := s.e, s.o
	e.foreground(ctx)
	st, err := e.get(ctx, "/api/v1/status")
	if err != nil {
		return err
	}
	s.modelKey = str(st, "model", "key")
	if p, ok := num(st, "engine", "pid"); ok {
		s.enginePid = int(p)
	}
	if s.convID == "" && s.modelKey == "" {
		return errors.New("no model is loaded: load one first (tdbg models, then tdbg load <key>)")
	}
	if s.convID != "" && len(o.sampling) > 0 {
		if err := s.patchSampling(ctx, o.sampling); err != nil {
			return err
		}
	}
	if o.engineSlots {
		srv := android.SDKServer{URL: o.sdkURL, Token: o.sdkToken}
		if srv.URL == "" {
			found, err := e.App().FindSDKServer(ctx)
			if err != nil {
				return fmt.Errorf("--engine-slots: %w", err)
			}
			srv = found
		}
		s.sdk = &srv
	}
	if !o.noContext {
		e.emitLoadContext(ctx)
	}
	return nil
}

func (s *chatSession) patchSampling(ctx context.Context, add map[string]any) error {
	var conv map[string]any
	if err := s.e.Client().Get(ctx, "/api/v1/conversations/"+url.PathEscape(s.convID), &conv); err != nil {
		return err
	}
	merged := map[string]any{}
	for k, v := range obj(conv["sampling"]) {
		merged[k] = v
	}
	for k, v := range add {
		merged[k] = v
	}
	// Thread settings → updateConversation(id, { sampling }).
	return s.e.Client().Send(ctx, http.MethodPatch, "/api/v1/conversations/"+url.PathEscape(s.convID), map[string]any{"sampling": merged}, nil)
}

// ensureConv creates the conversation on the first message, as ChatScreen does.
func (s *chatSession) ensureConv(ctx context.Context) error {
	if s.convID != "" {
		return nil
	}
	body := chat.BlankCreateBody(s.modelKey, strings.TrimSpace(s.o.system), s.o.sampling, !s.o.noPreserveThink)
	var conv struct {
		ID string `json:"id"`
	}
	if err := s.e.Client().Send(ctx, http.MethodPost, "/api/v1/conversations", body, &conv); err != nil {
		return err
	}
	s.convID = conv.ID
	s.created = append(s.created, conv.ID)
	return nil
}

// sendBody builds the turn's body from the prompt and attachments, as ChatScreen.handleSend does.
func (s *chatSession) sendBody(prompt string) (chat.SendBody, error) {
	b := chat.SendBody{Content: prompt, ReasoningEffort: s.o.reasoning}
	if s.o.thinkBudget != -1 {
		tb := s.o.thinkBudget
		b.ThinkingBudget = &tb
	}
	for _, p := range s.o.images {
		raw, err := os.ReadFile(p)
		if err != nil {
			return b, err
		}
		typ := mime.TypeByExtension(strings.ToLower(filepath.Ext(p)))
		if typ == "" {
			typ = http.DetectContentType(raw)
		}
		b.Images = append(b.Images, "data:"+typ+";base64,"+base64.StdEncoding.EncodeToString(raw))
	}
	var docs []string
	for _, p := range s.o.files {
		raw, err := os.ReadFile(p)
		if err != nil {
			return b, err
		}
		name := filepath.Base(p)
		// readAsText → `[Attached: <name>]\n<text>`, joined by a blank line (ChatScreen docContext).
		docs = append(docs, "[Attached: "+name+"]\n"+string(raw))
		b.TextAttachments = append(b.TextAttachments, name)
	}
	b.DocContext = strings.Join(docs, "\n\n")
	return b, nil
}

// turnResult is one turn's outcome.
type turnResult struct {
	convID    string
	run       string
	stats     *chat.Stats
	report    meter.Report
	content   string
	reasoning string
	errFrame  *chat.ErrorFrame
	err       error
	stopped   bool
	wall      time.Duration
}

// turn sends one message (or a regenerate) and follows it, writing its records when show is set.
func (s *chatSession) turn(parent context.Context, prompt string, show bool) (res turnResult) {
	e, o := s.e, s.o
	// The turn runs in the daemon: a signal or --stop-after stops it there (chat/stop) and the turn is followed to its
	// `done`. A second signal quits at once.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	var run string
	var runMu sync.Mutex
	start := time.Now()
	since := func() float64 { return time.Since(start).Seconds() }

	if err := s.ensureConv(ctx); err != nil {
		res.err = err
		return
	}
	res.convID = s.convID
	mode := "send"
	var open chat.Opener
	if o.regenerate {
		mode = "regenerate"
		body := chat.ContinueBody{ReasoningEffort: o.reasoning}
		if o.thinkBudget != -1 {
			tb := o.thinkBudget
			body.ThinkingBudget = &tb
		}
		lastID, err := s.lastAssistantID(ctx)
		if err != nil {
			res.err = err
			return
		}
		body.Regenerate, body.MessageID = lastID != "", lastID
		open = func(ctx context.Context) (*http.Response, error) {
			return chat.Continue(ctx, e.Client(), s.convID, body)
		}
	} else {
		body, err := s.sendBody(prompt)
		if err != nil {
			res.err = err
			return
		}
		open = func(ctx context.Context) (*http.Response, error) { return chat.Send(ctx, e.Client(), s.convID, body) }
	}
	if show {
		s.rec("turn", "conv", s.convID, "mode", mode, "model", s.modelKey, "prompt_chars", len([]rune(prompt)), "interval_s", e.Interval)
	}

	var logF *os.File
	if o.logPath != "" {
		f, err := os.OpenFile(o.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			res.err = err
			return
		}
		defer f.Close()
		logF = f
	}

	// Stopping: a signal or --stop-after, once.
	var stopped atomic.Bool
	stopReply := func(reason string) {
		if !stopped.CompareAndSwap(false, true) {
			return
		}
		runMu.Lock()
		r := run
		runMu.Unlock()
		if show {
			s.rec("stop", "t", since(), "reason", reason, "run", r)
		}
		sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, err := chat.Stop(sctx, e.Client(), s.convID, r); err != nil {
			e.warn("stop failed", "error", err.Error())
		}
	}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer func() {
		signal.Stop(sig)
		close(sig) // ends the goroutine below (no send can follow Stop)
	}()
	go func() {
		n := 0
		for range sig {
			if n++; n > 1 {
				cancel()
				return
			}
			go stopReply("signal")
		}
	}()
	if o.stopAfter > 0 {
		t := time.AfterFunc(o.stopAfter, func() { stopReply("stop-after") })
		defer t.Stop()
	}

	m := meter.New()
	pollCtx, stopPolls := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if !o.noPoll {
		wg.Add(1)
		go func() { defer wg.Done(); e.pollDaemon(pollCtx, m) }()
	}
	if s.sdk != nil {
		wg.Add(1)
		go func() { defer wg.Done(); pollSlots(pollCtx, *s.sdk, e.Interval, m) }()
	}
	var ps *procSampler
	if !o.noProc {
		ps = newProcSampler(ctx, e.App())
		ps.EnginePid = s.enginePid
		ps.Sample(ctx) // baseline
		if ps.Err != nil && !s.procWarned {
			s.procWarned = true
			e.warn("no process samples", "error", ps.Err.Error())
		}
	}
	emitSample := func(smp meter.Sample) {
		pairs := append(append([]any(nil), s.base...), meter.Pairs(smp)...)
		if logF != nil {
			io.WriteString(logF, formatRec(true, "sample", pairs))
		}
		if show && !o.noMeter {
			e.rec("sample", pairs...)
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(e.Interval)
		defer t.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-t.C:
				if ps != nil {
					if info, _, _ := ps.Sample(ctx); info.OK {
						m.Proc(info)
					}
				}
				emitSample(m.Tick())
			}
		}
	}()

	var content, reasoning strings.Builder
	ev := chat.FollowEvents{
		OnReconnect: func(attempt int, r string, from int, cause error) {
			m.Reconnect()
			if show {
				s.rec("reconnect", "t", since(), "attempt", attempt, "max", chat.ResumeAttempts, "run", r, "from_seq", from, "cause", cause.Error())
			}
		},
	}
	if o.events && show {
		ev.OnComment = func(c string) { s.rec("comment", "t", since(), "text", c) }
	}
	runID, ferr := chat.Follow(ctx, e.Client(), s.convID, open, ev, func(f chat.Frame) error {
		if f.Event != "reset" {
			m.Frame(f.Event, f.At)
		}
		t := f.At.Sub(start).Seconds()
		if o.events && show {
			var seq any
			if f.HasSeq {
				seq = f.Seq
			}
			s.rec("frame", "t", t, "event", f.Event, "seq", seq, "data", tail(f.Data))
		}
		switch f.Event {
		case "meta":
			var mt chat.Meta
			json.Unmarshal(f.Data, &mt)
			runMu.Lock()
			run = mt.AssistantMessageID
			runMu.Unlock()
		case "reset":
			m.Reset()
			content.Reset()
			reasoning.Reset()
			if show && !o.events {
				s.rec("reset", "t", t)
			}
		case "progress":
			var p chat.Progress
			json.Unmarshal(f.Data, &p)
			m.Progress(p.Processed, p.Total, p.Pct, p.Tps, f.At)
		case "reasoning":
			var d chat.Delta
			json.Unmarshal(f.Data, &d)
			reasoning.WriteString(d.Delta)
		case "delta":
			var d chat.Delta
			json.Unmarshal(f.Data, &d)
			content.WriteString(d.Delta)
		case "tool_call":
			if show && !o.events {
				var tc chat.ToolCall
				json.Unmarshal(f.Data, &tc)
				s.rec("tool_call", "t", t, "id", tc.ID, "name", tc.Name, "status", tc.Status, "args", tail(tc.Args))
			}
		case "notice":
			if show && !o.events {
				var n struct {
					Message string `json:"message"`
				}
				json.Unmarshal(f.Data, &n)
				s.rec("notice", "t", t, "message", n.Message)
			}
		case "compaction":
			if show && !o.events {
				s.rec("compaction", "t", t, "data", tail(f.Data))
			}
		case "done":
			var d chat.Done
			json.Unmarshal(f.Data, &d)
			if d.Message != nil {
				res.stats = d.Message.Stats
			}
		case "error":
			var ef chat.ErrorFrame
			json.Unmarshal(f.Data, &ef)
			res.errFrame = &ef
		}
		return nil
	})
	res.wall = time.Since(start)
	stopPolls()
	wg.Wait()
	// The last, partial interval.
	if ps != nil {
		if info, _, _ := ps.Sample(ctx); info.OK {
			m.Proc(info)
		}
	}
	emitSample(m.Tick())
	res.run = runID
	res.stopped = stopped.Load()
	res.content = content.String()
	res.reasoning = reasoning.String()
	res.report = m.Report()
	res.err = ferr
	if show {
		if !o.noText {
			if res.reasoning != "" {
				s.rec("reasoning", "chars", len([]rune(res.reasoning)), "text", res.reasoning)
			}
			s.rec("reply", "chars", len([]rune(res.content)), "text", str0(res.content))
		}
		s.report(res)
	}
	return res
}

func (s *chatSession) lastAssistantID(ctx context.Context) (string, error) {
	var conv struct {
		Messages []struct {
			ID       string `json:"id"`
			Role     string `json:"role"`
			IsActive *bool  `json:"isActive"`
		} `json:"messages"`
	}
	if err := s.e.Client().Get(ctx, "/api/v1/conversations/"+url.PathEscape(s.convID), &conv); err != nil {
		return "", err
	}
	for i := len(conv.Messages) - 1; i >= 0; i-- {
		m := conv.Messages[i]
		if m.Role == "assistant" && (m.IsActive == nil || *m.IsActive) {
			return m.ID, nil
		}
	}
	return "", errors.New("the conversation has no reply to regenerate")
}

// state is the turn's end: done, stopped, error (an error frame) or failed (the turn could not be followed).
func (r turnResult) state() string {
	switch {
	case r.err != nil:
		return "failed"
	case r.errFrame != nil:
		return "error"
	case r.stopped || (r.stats != nil && r.stats.Aborted):
		return "stopped"
	}
	return "done"
}

// report writes the turn's report records.
func (s *chatSession) report(r turnResult) {
	var errCode, errMsg string
	if r.errFrame != nil {
		errCode, errMsg = r.errFrame.Code, r.errFrame.Message
	} else if r.err != nil {
		errMsg = r.err.Error()
	}
	s.rec("result", "conv", r.convID, "run", r.run, "state", r.state(), "error_code", errCode, "error_message", errMsg, "wall_s", r.wall)
	if st := r.stats; st != nil {
		s.rec("timings", "source", "engine", "prompt_tokens", st.PromptTokens, "cached_tokens", st.CachedTokens, "prompt_ms", st.PromptMs,
			"prompt_tps", st.PromptTps, "gen_tokens", st.GenTokens, "gen_ms", st.GenMs, "gen_tps", st.Tps, "ttft_ms", st.TtftMs,
			"total_ms", st.TotalMs, "think_ms", st.ThinkMs, "ctx_used", st.CtxUsed, "ctx_max", st.CtxMax,
			"draft_tokens", st.DraftTokens, "draft_accepted", st.DraftAccepted, "model", st.Model)
	}
	rep := r.report
	pairs := []any{"tokens", rep.ClientTokens, "reasoning_tokens", rep.ReasoningTokens, "first_frame_s", rep.FirstFrameS}
	if rep.TTFTS > 0 {
		pairs = append(pairs, "ttft_s", rep.TTFTS, "span_s", rep.GenSpanS, "avg_tps", rep.ClientAvg)
	}
	pairs = append(pairs, rep.ClientInst.Pairs("inst_tps")...)
	pairs = append(pairs, "stalls", rep.Stalls, "reconnects", rep.Reconnects)
	s.rec("client", pairs...)
	if rep.DaemonInst.N > 0 || rep.DaemonAvg > 0 {
		s.rec("daemon", append([]any{"avg_tps", rep.DaemonAvg}, rep.DaemonInst.Pairs("inst_tps")...)...)
	}
	if rep.EngineInst.N > 0 {
		s.rec("engine_slots", rep.EngineInst.Pairs("inst_tps")...)
	}
	if rep.CPU.N > 0 {
		pp := append(rep.CPU.Pairs("cpu_pct"), "cores", strings.Join(rep.Cores, " "), "cpusets", strings.Join(rep.Cpusets, " "))
		if rep.MaxTempC > 0 {
			pp = append(pp, "max_temp_c", rep.MaxTempC)
		}
		s.rec("process", pp...)
	}
}

// waitIdle waits until the daemon runs nothing (GET /api/v1/activity: no items, the engine not generating).
func (e *Env) waitIdle(ctx context.Context, max time.Duration) bool {
	return android.WaitFor(ctx, max, 500*time.Millisecond, func() bool {
		var a struct {
			Items            []any `json:"items"`
			EngineGenerating bool  `json:"engineGenerating"`
		}
		if err := e.Client().Get(ctx, "/api/v1/activity", &a); err != nil {
			return false
		}
		return len(a.Items) == 0 && !a.EngineGenerating
	})
}

func runPerf(ctx context.Context, e *Env, args []string) error {
	fs, o, finish := chatFlags("perf", e, "perf [prompt] [-n N] [flags]")
	n := fs.Int("n", 5, "measured runs")
	warmup := fs.Int("warmup", 1, "unmeasured runs first")
	sameConv := fs.Bool("same-conv", false, "every run in one chat")
	keep := fs.Bool("keep", false, "keep the chats")
	cooldown := fs.Duration("cooldown", time.Second, "pause between runs once the daemon is idle")
	csvPath := fs.String("csv", "", "write one row per run to this file")
	runsOnly := fs.Bool("runs-only", false, "only perf_run and perf_summary records")
	vary := fs.Bool("vary", false, "start each run's prompt with its run number, so llama-server's prompt cache cannot reuse the last run's")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	finish()
	if err := e.needKey(); err != nil {
		return err
	}
	prompt, err := readPrompt(pos, o)
	if err != nil {
		return err
	}
	if prompt == "" {
		prompt = "Write a detailed, roughly 300-word explanation of how a CPU cache hierarchy works, from L1 to main memory."
	}
	if *runsOnly {
		o.noContext = true
	}
	o.noText = true
	s := &chatSession{e: e, o: o, convID: o.conv}
	if err := s.prepare(ctx); err != nil {
		return err
	}
	defer func() {
		if *keep || o.conv != "" {
			return
		}
		dctx, c := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer c()
		for _, id := range s.created {
			e.Client().JSON(dctx, client.Request{Method: http.MethodDelete, Path: "/api/v1/conversations/" + url.PathEscape(id)}, nil)
		}
	}()
	type row struct {
		i                    int
		ttft, pp, tg         float64
		promptTok, cachedTok float64
		genTok               float64
		clientAvg, daemonAvg float64
		cpuP50               float64
		cores, cpuset        string
		temp                 float64
		state                string
		conv                 string
	}
	var rows []row
	total := *warmup + *n
	for i := 0; i < total; i++ {
		if ctx.Err() != nil {
			break
		}
		label := fmt.Sprint(i - *warmup + 1)
		if i < *warmup {
			label = fmt.Sprintf("w%d", i+1)
		}
		if !e.waitIdle(ctx, 2*time.Minute) {
			e.warn("the daemon still has work running; starting anyway", "run", label)
		}
		if i > 0 && *cooldown > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(*cooldown):
			}
		}
		if !*sameConv && o.conv == "" {
			s.convID = "" // a new chat per run (llama-server's own prompt cache may still reuse an identical prompt: --vary)
		}
		runPrompt := prompt
		if *vary {
			runPrompt = fmt.Sprintf("(run %d) %s", i+1, prompt)
		}
		s.base = []any{"run", label}
		res := s.turn(ctx, runPrompt, !*runsOnly)
		if res.err != nil {
			return res.err
		}
		if i < *warmup {
			continue
		}
		r := row{i: i - *warmup + 1, state: res.state(), conv: res.convID}
		if res.errFrame != nil {
			r.state = "error:" + res.errFrame.Code
		}
		r.ttft, r.pp, r.tg, r.promptTok, r.cachedTok, r.genTok = math.NaN(), math.NaN(), math.NaN(), math.NaN(), math.NaN(), math.NaN()
		if st := res.stats; st != nil {
			r.ttft = opt(st.TtftMs)
			r.pp, r.tg = opt(st.PromptTps), opt(st.Tps)
			r.promptTok, r.cachedTok, r.genTok = opt(st.PromptTokens), opt(st.CachedTokens), opt(st.GenTokens)
		}
		r.clientAvg, r.daemonAvg = nonZeroF(res.report.ClientAvg), nonZeroF(res.report.DaemonAvg)
		r.cpuP50 = nonZeroF(res.report.CPU.P50)
		r.cores, r.cpuset = strings.Join(res.report.Cores, " "), strings.Join(res.report.Cpusets, " ")
		r.temp = nonZeroF(res.report.MaxTempC)
		rows = append(rows, r)
	}
	s.base = nil
	if len(rows) == 0 {
		return errors.New("no run finished")
	}
	// A value a run did not report (NaN) is left out of its perf_run record and of the summaries.
	var ttft, pp, tg, here, daemon []float64
	add := func(xs []float64, x float64) []float64 {
		if math.IsNaN(x) {
			return xs
		}
		return append(xs, x)
	}
	for _, r := range rows {
		e.rec("perf_run", "run", r.i, "state", r.state, "conv", r.conv, "ttft_ms", r.ttft, "prompt_tps", r.pp, "gen_tps", r.tg,
			"prompt_tokens", r.promptTok, "cached_tokens", r.cachedTok, "gen_tokens", r.genTok, "client_tps", r.clientAvg,
			"daemon_tps", r.daemonAvg, "cpu_pct_p50", r.cpuP50, "cores", r.cores, "cpuset", r.cpuset, "max_temp_c", r.temp)
		if r.state == "done" {
			ttft, pp, tg, here, daemon = add(ttft, r.ttft), add(pp, r.pp), add(tg, r.tg), add(here, r.clientAvg), add(daemon, r.daemonAvg)
		}
	}
	for _, m := range []struct {
		name string
		xs   []float64
	}{{"gen_tps", tg}, {"prompt_tps", pp}, {"ttft_ms", ttft}, {"client_tps", here}, {"daemon_tps", daemon}} {
		d := meter.Summarize(m.xs)
		e.rec("perf_summary", append([]any{"metric", m.name}, d.Pairs("")...)...)
	}
	if *csvPath != "" {
		f, err := os.Create(*csvPath)
		if err != nil {
			return err
		}
		defer f.Close()
		fmt.Fprintln(f, "run,state,ttft_ms,prompt_tps,gen_tps,prompt_tokens,cached_tokens,gen_tokens,client_tps,daemon_tps,cpu_pct_p50,cores,cpuset,max_temp_c")
		c := func(x float64, prec int) string { // an empty cell for a value the run did not report
			if math.IsNaN(x) {
				return ""
			}
			return strconv.FormatFloat(x, 'f', prec, 64)
		}
		for _, r := range rows {
			fmt.Fprintf(f, "%d,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%q,%q,%s\n", r.i, r.state, c(r.ttft, 0), c(r.pp, 2), c(r.tg, 3),
				c(r.promptTok, 0), c(r.cachedTok, 0), c(r.genTok, 0), c(r.clientAvg, 2), c(r.daemonAvg, 2), c(r.cpuP50, 0), r.cores, r.cpuset, c(r.temp, 1))
		}
	}
	return nil
}

// opt is a reported value, NaN when it was not reported.
func opt(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

// nonZeroF is x, NaN when it is 0 (not measured).
func nonZeroF(x float64) float64 {
	if x == 0 {
		return math.NaN()
	}
	return x
}
