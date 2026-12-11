package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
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

const helpChat = `tdbg chat [prompt] [flags]

Sends a message through the app's own chat pipeline (POST /api/v1/conversations, then
POST /api/v1/conversations/:id/messages, followed exactly as the app's UI follows it) and shows
a live meter every --interval (0.5 s) while the reply streams, then the final report.

With no prompt and a terminal on stdin: an interactive chat (/help inside). With no prompt and
piped stdin: the whole input is the prompt.

What it sends is what the app sends for a new chat on Android: the Blank agent (the app's default
on Android), no system prompt, no tools, the loaded model. Settings you changed in the app's UI that
live in the WebView (a default agent, a default thinking budget or reasoning effort) are not visible
here: set them with the flags, or create the chat in the app and use --conv.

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
  --regenerate           regenerate the chat's last reply instead of sending (needs --conv)
display:
  --meter MODE           auto|bar|line|json|off   (bar: a status line pinned under the text)
  --no-text              meter only, no reply text
  --hide-reasoning       do not print reasoning text
  --events               print every SSE frame (raw) instead of the text
  --log FILE             write every meter sample as JSON lines (for later comparison)
measurement:
  --no-poll              do not poll /api/v1/status for the daemon's token count
  --engine-slots         also poll the in-app llama-server's /slots (debug builds; see engine-direct)
  --no-context           skip reading the load profile and llama-server options for the report
  --no-proc              do not sample /proc

Ctrl-C stops the reply (POST /api/v1/chat/stop, like the app's Stop); a second Ctrl-C quits.`

const helpPerf = `tdbg perf [prompt] [-n N] [flags]

Runs the same turn N times through the app's chat pipeline and summarizes the speeds the engine
reported (prompt t/s, generation t/s, TTFT) and the ones measured live, run by run. Each run is a
new chat (no prompt cache carried over) unless --same-conv; between runs it waits until the
daemon is idle (a new chat's auto-title runs on the model after its first reply).

The app's own benchmark (tdbg bench) refuses the in-app engine; this is the in-app path's.

  -n N            runs (default 5)
  --warmup N      runs before the measured ones, not counted (default 1)
  --same-conv     every run in one chat (measures the prompt cache too)
  --vary          start each prompt with its run number: a new chat with an identical prompt can still be
                  served from llama-server's prompt cache (the report's "cached" count shows it)
  --keep          keep the chats (default: delete them afterwards)
  --cooldown D    pause between runs, after the daemon is idle (default 1s)
  --csv FILE      write one row per run
  plus chat's conversation, turn and measurement flags; the default prompt asks for ~300 tokens.`

type chatOpts struct {
	conv             string
	system           string
	sampling         map[string]any
	thinkBudget      int
	reasoning        string
	images           []string
	files            []string
	regenerate       bool
	meterMode        string
	noText           bool
	hideReasoning    bool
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
	fs.BoolVar(&o.regenerate, "regenerate", false, "regenerate the last reply (with --conv)")
	fs.StringVar(&o.meterMode, "meter", "auto", "auto|bar|line|json|off")
	fs.BoolVar(&o.noText, "no-text", false, "do not print the reply text")
	fs.BoolVar(&o.hideReasoning, "hide-reasoning", false, "do not print reasoning text")
	fs.BoolVar(&o.events, "events", false, "print every SSE frame")
	fs.StringVar(&o.logPath, "log", "", "write meter samples as JSON lines to this file")
	fs.BoolVar(&o.noPoll, "no-poll", false, "do not poll /api/v1/status during the reply")
	fs.BoolVar(&o.engineSlots, "engine-slots", false, "poll the in-app llama-server's /slots too (debug builds)")
	fs.StringVar(&o.sdkURL, "sdk-url", os.Getenv("TDBG_SDK_URL"), "in-app SDK server URL (default: from logcat)")
	fs.StringVar(&o.sdkToken, "sdk-token", os.Getenv("TDBG_SDK_TOKEN"), "in-app SDK server token (default: from logcat)")
	fs.BoolVar(&o.noContext, "no-context", false, "do not read the load profile / llama-server options")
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
	ctxInfo  *loadContext
	created  []string
	// enginePid is a spawned engine's process, sampled with the app's.
	enginePid int
}

// loadContext is what the report says about how the model was loaded.
type loadContext struct {
	EngineID   string
	EngineName string
	EngineKind string
	ModelKey   string
	ModelName  string
	Quant      string
	Ctx        float64
	Profile    map[string]any
	Options    []string
	PID        int
	Version    string
}

func (e *Env) readLoadContext(ctx context.Context) *loadContext {
	lc := &loadContext{}
	st, err := e.get(ctx, "/api/v1/status")
	if err != nil {
		return nil
	}
	lc.EngineID = str(st, "engine", "id")
	lc.EngineName = str(st, "engine", "name")
	lc.EngineKind = str(st, "engine", "kind")
	lc.ModelKey = str(st, "model", "key")
	lc.ModelName = str(st, "model", "name")
	lc.Quant = str(st, "model", "quant")
	lc.Ctx, _ = num(st, "model", "ctx")
	lc.Version = str(st, "version")
	if lc.ModelKey != "" {
		path := "/api/v1/models/" + url.PathEscape(lc.ModelKey)
		if lc.EngineID != "" {
			path += "?engine=" + url.QueryEscape(lc.EngineID)
		}
		if d, err := e.get(ctx, path); err == nil {
			lc.Profile = obj(d["profile"])
		}
	}
	var logs struct {
		Lines []string `json:"lines"`
	}
	if err := e.Client().Get(ctx, "/api/v1/engine/logs?tail=400", &logs); err == nil {
		for _, l := range logs.Lines {
			if strings.Contains(l, "[turbollm]") {
				lc.Options = append(lc.Options, l)
			}
		}
		if len(lc.Options) > 12 {
			lc.Options = lc.Options[len(lc.Options)-12:]
		}
	}
	lc.PID = e.App().Pid(ctx)
	return lc
}

func (lc *loadContext) print(w io.Writer) {
	if lc == nil {
		return
	}
	fmt.Fprintf(w, "load: engine %s (%s, %s), model %s", lc.EngineName, lc.EngineID, lc.EngineKind, lc.ModelName)
	if lc.Quant != "" {
		fmt.Fprintf(w, " %s", lc.Quant)
	}
	if lc.Ctx > 0 {
		fmt.Fprintf(w, ", ctx %.0f", lc.Ctx)
	}
	fmt.Fprintf(w, ", app pid %d, daemon %s\n", lc.PID, lc.Version)
	if p := lc.Profile; p != nil {
		keys := []string{"ctx", "threads", "threadsBatch", "batchSize", "uBatchSize", "parallel", "flashAttn", "kvTypeK", "kvTypeV",
			"ngl", "speculative", "draftModelPath", "draftMax", "noMmap", "extraArgs", "loadMode"}
		var parts []string
		for _, k := range keys {
			if v, ok := p[k]; ok && v != nil {
				raw, _ := json.Marshal(v)
				parts = append(parts, k+"="+string(raw))
			}
		}
		fmt.Fprintf(w, "  profile: %s\n", strings.Join(parts, " "))
		if g, ok := p["inAppLlama"]; ok && g != nil {
			raw, _ := json.Marshal(g)
			fmt.Fprintf(w, "  inAppLlama: %s\n", raw)
		}
	}
	for _, l := range lc.Options {
		fmt.Fprintf(w, "  %s\n", strings.TrimSpace(l))
	}
}

func runChat(ctx context.Context, e *Env, args []string) error {
	fs, o, finish := chatFlags("chat", e, "chat [prompt] [flags]")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	finish()
	if err := e.needKey(); err != nil {
		return err
	}
	prompt := strings.Join(pos, " ")
	interactive := prompt == "" && !o.regenerate && isTTY(os.Stdin)
	if prompt == "" && !o.regenerate && !interactive {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = strings.TrimRight(string(raw), "\n")
		if prompt == "" {
			return usagef("no prompt (pass one, pipe one in, or run on a terminal for an interactive chat)")
		}
	}
	if o.regenerate && o.conv == "" {
		return usagef("--regenerate needs --conv")
	}
	s := &chatSession{e: e, o: o, convID: o.conv}
	if err := s.prepare(ctx); err != nil {
		return err
	}
	if !interactive {
		res := s.turn(ctx, prompt)
		if res.err != nil {
			return res.err
		}
		if res.errFrame != nil {
			return fmt.Errorf("the reply failed: %s: %s", res.errFrame.Code, res.errFrame.Message)
		}
		return nil
	}
	return s.repl(ctx)
}

// prepare checks the daemon, brings the app forward, finds the model, and reads the load context.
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
	if !o.noContext && o.meterMode != "json" && !e.JSON {
		s.ctxInfo = e.readLoadContext(ctx)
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
	convID   string
	run      string
	stats    *chat.Stats
	report   meter.Report
	samples  []meter.Sample
	content  string
	errFrame *chat.ErrorFrame
	err      error
	stopped  bool
	wall     time.Duration
}

// turn sends one message (or a regenerate) and follows it with the live meter.
func (s *chatSession) turn(ctx context.Context, prompt string) turnResult {
	return s.turnWith(ctx, prompt, true)
}

func (s *chatSession) turnWith(parent context.Context, prompt string, show bool) (res turnResult) {
	e, o := s.e, s.o
	// The turn runs in the daemon; Ctrl-C stops it there (chat/stop) and we keep following until its `done`. A second
	// Ctrl-C quits at once.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	var run string
	var runMu sync.Mutex
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer func() {
		signal.Stop(sig)
		close(sig) // ends the stop goroutine below (no send can follow Stop)
	}()
	var stopped atomic.Bool

	if err := s.ensureConv(ctx); err != nil {
		res.err = err
		return
	}
	res.convID = s.convID
	var open chat.Opener
	if o.regenerate {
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

	mode := o.meterMode
	if e.JSON {
		mode = "json"
	}
	if mode == "auto" {
		if isTTY(e.Out) {
			mode = "bar"
		} else {
			mode = "line"
		}
	}
	if !show {
		mode = "off"
	}
	var bar *statusBar
	if mode == "bar" {
		bar = newStatusBar(e.Out)
		if !bar.active {
			mode = "line"
		}
	}
	jsonOut := json.NewEncoder(e.Out)
	var logW *json.Encoder
	if o.logPath != "" {
		f, err := os.OpenFile(o.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			res.err = err
			return
		}
		defer f.Close()
		logW = json.NewEncoder(f)
	}
	// outMu orders the text (Follow's goroutine) and the meter lines (the ticker's). In line mode a meter line that would
	// land mid-sentence (stdout and stderr on one terminal or pipe, as under `adb shell` without -t) starts on its own
	// line instead.
	var outMu sync.Mutex
	midLine := false
	splitLines := !isRegularFile(e.Err)
	write := func(t string) {
		if !show || o.noText || mode == "json" || t == "" {
			return
		}
		outMu.Lock()
		defer outMu.Unlock()
		if bar != nil && bar.active {
			bar.Text(t)
		} else {
			io.WriteString(e.Out, t)
			midLine = !strings.HasSuffix(t, "\n")
		}
	}
	ttyText := isTTY(e.Out)

	m := meter.New()
	start := time.Now()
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
	}
	render := func(smp meter.Sample) {
		if logW != nil {
			logW.Encode(smp)
		}
		switch mode {
		case "bar":
			bar.Status(meter.Line(smp, 0))
		case "line":
			outMu.Lock()
			if o.noText && isTTY(e.Err) {
				_, cols := sizeOf(e.Err)
				fmt.Fprintf(e.Err, "\r\x1b[2K%s", meter.Line(smp, cols-1))
			} else {
				if midLine && splitLines {
					io.WriteString(e.Err, "\n")
					midLine = false
				}
				fmt.Fprintln(e.Err, meter.Line(smp, 0))
			}
			outMu.Unlock()
		case "json":
			jsonOut.Encode(map[string]any{"type": "sample", "sample": smp})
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
				render(m.Tick())
			}
		}
	}()
	go func() {
		stops := 0
		for range sig {
			stops++
			if stops > 1 {
				cancel()
				return
			}
			runMu.Lock()
			r := run
			runMu.Unlock()
			if show {
				fmt.Fprintln(e.Err, "\n[stopping the reply: POST /api/v1/chat/stop; Ctrl-C again to quit]")
			}
			sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
			if _, err := chat.Stop(sctx, e.Client(), s.convID, r); err != nil && show {
				fmt.Fprintln(e.Err, "stop failed:", err)
			}
			c()
			stopped.Store(true)
		}
	}()

	var content strings.Builder
	inReasoning, sawAnswer := false, false
	ev := chat.FollowEvents{
		OnReconnect: func(attempt int, r string, from int, cause error) {
			m.Reconnect()
			if show && mode != "json" {
				fmt.Fprintf(e.Err, "\n[reconnecting (%d/%d) to reply %s from seq %d: %v]\n", attempt, chat.ResumeAttempts, r, from, cause)
			}
		},
	}
	if o.events && show {
		ev.OnComment = func(c string) { fmt.Fprintf(e.Out, ":%s\n", c) }
	}
	runID, ferr := chat.Follow(ctx, e.Client(), s.convID, open, ev, func(f chat.Frame) error {
		if f.Event != "reset" {
			m.Frame(f.Event, f.At)
		}
		if mode == "json" {
			jsonOut.Encode(map[string]any{"type": "frame", "event": f.Event, "seq": seqOf(f), "t": f.At.Sub(start).Seconds(), "data": f.Data})
		} else if o.events && show {
			fmt.Fprintf(e.Out, "%7.3fs %-10s seq=%-5s %s\n", f.At.Sub(start).Seconds(), f.Event, seqOf(f), f.Data)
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
			if content.Len() > 0 && !o.events {
				write("\n[the daemon replayed the reply from its start]\n")
			}
			content.Reset()
		case "progress":
			var p chat.Progress
			json.Unmarshal(f.Data, &p)
			m.Progress(p.Processed, p.Total, p.Pct, p.Tps, f.At)
		case "reasoning":
			var d chat.Delta
			json.Unmarshal(f.Data, &d)
			if !o.events && !o.hideReasoning {
				if !inReasoning {
					inReasoning = true
					write(dim("[reasoning]\n", ttyText))
				}
				write(dim(d.Delta, ttyText))
			}
		case "delta":
			var d chat.Delta
			json.Unmarshal(f.Data, &d)
			content.WriteString(d.Delta)
			if !o.events {
				if inReasoning && !sawAnswer {
					write(dim("\n[answer]\n", ttyText))
				}
				sawAnswer = true
				write(d.Delta)
			}
		case "tool_call":
			var t chat.ToolCall
			json.Unmarshal(f.Data, &t)
			if !o.events {
				write(fmt.Sprintf("\n[tool %s %s %s]\n", t.Name, t.Status, compact(t.Args, 160)))
			}
		case "notice":
			var n struct {
				Message string `json:"message"`
			}
			json.Unmarshal(f.Data, &n)
			if !o.events {
				write("\n[notice] " + n.Message + "\n")
			}
		case "compaction":
			if !o.events {
				write("\n[compaction " + compact(f.Data, 60) + "]\n")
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
	// The last partial interval.
	if ps != nil {
		if info, _, _ := ps.Sample(ctx); info.OK {
			m.Proc(info)
		}
	}
	last := m.Tick()
	if logW != nil {
		logW.Encode(last)
	}
	if bar != nil {
		bar.Close()
	}
	if mode == "line" && o.noText && isTTY(e.Err) {
		fmt.Fprintln(e.Err)
	}
	res.run = runID
	res.stopped = stopped.Load()
	res.content = content.String()
	res.report = m.Report()
	res.samples = m.Samples()
	if ferr != nil && !errors.Is(ferr, context.Canceled) {
		res.err = ferr
	} else if ferr != nil {
		res.err = ferr
	}
	if show {
		if mode == "json" {
			jsonOut.Encode(map[string]any{"type": "result", "conversationId": s.convID, "run": runID, "stats": res.stats,
				"report": res.report, "error": res.errFrame, "wallS": res.wall.Seconds()})
		} else {
			if !o.noText || o.events {
				fmt.Fprintln(e.Out)
			}
			s.printReport(e.Out, res)
		}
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

func seqOf(f chat.Frame) string {
	if f.HasSeq {
		return fmt.Sprint(f.Seq)
	}
	return "-"
}

func dim(s string, tty bool) string {
	if !tty {
		return s
	}
	return "\x1b[2m" + s + "\x1b[0m"
}

func compact(raw json.RawMessage, n int) string {
	s := strings.Join(strings.Fields(string(raw)), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func f1(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *p)
}

func f0(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f", *p)
}

func secs(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.2fs", *p/1000)
}

func (s *chatSession) printReport(w io.Writer, r turnResult) {
	rule := strings.Repeat("─", 64)
	fmt.Fprintln(w, rule)
	state := "done"
	switch {
	case r.errFrame != nil:
		state = "error " + r.errFrame.Code + ": " + r.errFrame.Message
	case r.err != nil:
		state = "failed: " + r.err.Error()
	case r.stats != nil && r.stats.Aborted:
		state = "stopped"
	}
	fmt.Fprintf(w, "reply %s in conversation %s: %s (wall %.2fs)\n", r.run, r.convID, state, r.wall.Seconds())
	if st := r.stats; st != nil {
		fmt.Fprintf(w, "engine (llama.cpp timings, as the app shows them):\n")
		fmt.Fprintf(w, "  prompt    %s tok (cached %s) in %s ms = %s t/s\n", f0(st.PromptTokens), f0(st.CachedTokens), f0(st.PromptMs), f1(st.PromptTps))
		fmt.Fprintf(w, "  generate  %s tok in %s ms = %s t/s\n", f0(st.GenTokens), f0(st.GenMs), f1(st.Tps))
		fmt.Fprintf(w, "  ttft %s  total %s  think %s  ctx %s/%s", secs(st.TtftMs), secs(st.TotalMs), secs(st.ThinkMs), f0(st.CtxUsed), f0(st.CtxMax))
		if st.DraftTokens != nil && *st.DraftTokens > 0 && st.DraftAccepted != nil {
			fmt.Fprintf(w, "  draft %.0f/%.0f accepted (%.1f%%)", *st.DraftAccepted, *st.DraftTokens, 100**st.DraftAccepted / *st.DraftTokens)
		}
		fmt.Fprintln(w)
	}
	rep := r.report
	fmt.Fprintf(w, "measured here (one token per delta/reasoning frame, as the app's live counter):\n")
	fmt.Fprintf(w, "  %d tokens (%d reasoning), first frame %.3fs, first token %.3fs, avg %.1f t/s over %.2fs\n",
		rep.ClientTokens, rep.ReasoningTokens, rep.FirstFrameS, rep.TTFTS, rep.ClientAvg, rep.GenSpanS)
	fmt.Fprintf(w, "  per %s: %s\n", s.e.Interval, rep.ClientInst)
	fmt.Fprintf(w, "  stalls (intervals with no token): %d, reconnects: %d\n", rep.Stalls, rep.Reconnects)
	if rep.DaemonInst.N > 0 || rep.DaemonAvg > 0 {
		fmt.Fprintf(w, "daemon (liveGeneration.outputTokens): avg %.1f t/s; per %s: %s\n", rep.DaemonAvg, s.e.Interval, rep.DaemonInst)
	}
	if rep.EngineInst.N > 0 {
		fmt.Fprintf(w, "engine /slots n_decoded: per %s: %s\n", s.e.Interval, rep.EngineInst)
	}
	if rep.CPU.N > 0 {
		fmt.Fprintf(w, "app process: cpu%% %s\n  busy cores %s, cpuset %s", rep.CPU, orDash(strings.Join(rep.Cores, " ")), orDash(strings.Join(rep.Cpusets, " ")))
		if rep.MaxTempC > 0 {
			fmt.Fprintf(w, ", hottest %.0f°C", rep.MaxTempC)
		}
		fmt.Fprintln(w)
	}
	s.ctxInfo.print(w)
}

func (s *chatSession) repl(ctx context.Context) error {
	e := s.e
	// Ctrl-C belongs to the REPL, not to Main's context: during a turn it stops the reply (turnWith), at the prompt it
	// quits. The requests run on a context no signal cancels, so the chat goes on after a stopped reply.
	ctx = context.WithoutCancel(ctx)
	var inTurn atomic.Bool
	psig := make(chan os.Signal, 1)
	signal.Notify(psig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(psig)
	go func() {
		for range psig {
			if !inTurn.Load() {
				fmt.Fprintln(e.Out)
				os.Exit(130)
			}
		}
	}()
	turn := func(prompt string) turnResult {
		inTurn.Store(true)
		defer inTurn.Store(false)
		return s.turn(ctx, prompt)
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 4<<20)
	fmt.Fprintln(e.Out, "interactive chat through the app's pipeline. /help for commands, Ctrl-C stops a reply; Ctrl-C at the prompt or Ctrl-D quits.")
	var lastRes *turnResult
	for {
		if s.convID != "" {
			fmt.Fprintf(e.Out, "\n[%s] > ", short(s.convID))
		} else {
			fmt.Fprint(e.Out, "\n[new chat] > ")
		}
		if !in.Scan() {
			fmt.Fprintln(e.Out)
			return in.Err()
		}
		line := in.Text()
		for strings.HasSuffix(line, "\\") && in.Scan() {
			line = strings.TrimSuffix(line, "\\") + "\n" + in.Text()
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "/") {
			f := strings.Fields(trimmed)
			switch f[0] {
			case "/quit", "/exit", "/q":
				return nil
			case "/help":
				fmt.Fprintln(e.Out, `/new               start a new chat on the next message
/conv ID           continue another conversation
/set k=v …         the chat's sampling (temp topP topK minP repeatPenalty presencePenalty frequencyPenalty)
/system TEXT       system prompt for the next new chat
/think N           thinking budget for the next turns (-1 = default, 0 = off)
/reasoning LEVEL   reasoning effort for the next turns ("" to stop sending it)
/regen             regenerate the last reply
/stats             the last turn's report again
/status            the daemon's status
/quit              leave (the chat stays in the app)
a line ending in \ continues on the next line`)
			case "/new":
				s.convID = ""
			case "/conv":
				if len(f) > 1 {
					s.convID = f[1]
				}
			case "/set":
				add := map[string]any{}
				for _, a := range f[1:] {
					k, v, ok := strings.Cut(a, "=")
					if !ok {
						continue
					}
					var n float64
					if _, err := fmt.Sscan(v, &n); err == nil {
						add[k] = n
						s.o.sampling[k] = n
					}
				}
				if s.convID != "" {
					if err := s.patchSampling(ctx, add); err != nil {
						fmt.Fprintln(e.Err, "error:", explain(e, err))
					}
				}
			case "/system":
				s.o.system = strings.TrimSpace(strings.TrimPrefix(trimmed, "/system"))
			case "/think":
				if len(f) > 1 {
					fmt.Sscan(f[1], &s.o.thinkBudget)
				}
			case "/reasoning":
				s.o.reasoning = ""
				if len(f) > 1 {
					s.o.reasoning = f[1]
				}
			case "/regen":
				if s.convID == "" {
					fmt.Fprintln(e.Err, "nothing to regenerate yet")
					continue
				}
				s.o.regenerate = true
				r := turn("")
				s.o.regenerate = false
				lastRes = &r
				if r.err != nil {
					fmt.Fprintln(e.Err, "error:", explain(e, r.err))
				}
			case "/stats":
				if lastRes != nil {
					s.printReport(e.Out, *lastRes)
				}
			case "/status":
				printStatus(ctx, e)
			default:
				fmt.Fprintln(e.Err, "unknown command; /help")
			}
			continue
		}
		if s.convID == "" {
			// The model may have changed since the last chat.
			if st, err := e.get(ctx, "/api/v1/status"); err == nil {
				s.modelKey = str(st, "model", "key")
			}
		}
		r := turn(line)
		lastRes = &r
		if r.err != nil {
			fmt.Fprintln(e.Err, "error:", explain(e, r.err))
		}
	}
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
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
	quiet := fs.Bool("quiet", false, "no live meter, only the summary")
	vary := fs.Bool("vary", false, "start each run's prompt with its run number, so llama-server's prompt cache cannot reuse the last run's")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	finish()
	if err := e.needKey(); err != nil {
		return err
	}
	prompt := strings.Join(pos, " ")
	if prompt == "" {
		prompt = "Write a detailed, roughly 300-word explanation of how a CPU cache hierarchy works, from L1 to main memory."
	}
	if *quiet || o.meterMode == "auto" {
		if *quiet {
			o.meterMode = "off"
		} else {
			o.meterMode = "line"
		}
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
		promptTok, genTok    float64
		clientAvg, daemonAvg float64
		cpuP50               float64
		cores, cpuset        string
		temp                 float64
		state                string
	}
	var rows []row
	total := *warmup + *n
	for i := 0; i < total; i++ {
		if ctx.Err() != nil {
			break
		}
		label := fmt.Sprintf("run %d/%d", i-*warmup+1, *n)
		if i < *warmup {
			label = fmt.Sprintf("warm-up %d/%d", i+1, *warmup)
		}
		if !e.waitIdle(ctx, 2*time.Minute) {
			fmt.Fprintln(e.Err, "warning: the daemon still has work running; starting anyway")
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
		fmt.Fprintf(e.Err, "── %s ──\n", label)
		runPrompt := prompt
		if *vary {
			runPrompt = fmt.Sprintf("(run %d) %s", i+1, prompt)
		}
		res := s.turnWith(ctx, runPrompt, !*quiet)
		if res.err != nil {
			return res.err
		}
		if i < *warmup {
			continue
		}
		r := row{i: i - *warmup + 1, state: "ok"}
		if res.errFrame != nil {
			r.state = res.errFrame.Code
		}
		if st := res.stats; st != nil {
			r.ttft = val(st.TtftMs) / 1000
			r.pp, r.tg = val(st.PromptTps), val(st.Tps)
			r.promptTok, r.genTok = val(st.PromptTokens), val(st.GenTokens)
			if st.Aborted {
				r.state = "stopped"
			}
		}
		r.clientAvg, r.daemonAvg = res.report.ClientAvg, res.report.DaemonAvg
		r.cpuP50 = res.report.CPU.P50
		r.cores, r.cpuset = strings.Join(res.report.Cores, " "), strings.Join(res.report.Cpusets, " ")
		r.temp = res.report.MaxTempC
		rows = append(rows, r)
		if *quiet {
			fmt.Fprintf(e.Err, "  tg %.2f t/s  pp %.1f t/s  ttft %.2fs\n", r.tg, r.pp, r.ttft)
		}
	}
	if len(rows) == 0 {
		return errors.New("no run finished")
	}
	fmt.Fprintln(e.Out)
	fmt.Fprintf(e.Out, "%-4s %8s %9s %9s %7s %7s %9s %9s %7s %-10s %-12s %5s %s\n",
		"run", "ttft s", "pp t/s", "tg t/s", "p tok", "g tok", "here t/s", "daemon", "cpu%", "cores", "cpuset", "temp", "state")
	var ttft, pp, tg, here []float64
	for _, r := range rows {
		fmt.Fprintf(e.Out, "%-4d %8.2f %9.1f %9.2f %7.0f %7.0f %9.1f %9.1f %7.0f %-10s %-12s %5.0f %s\n",
			r.i, r.ttft, r.pp, r.tg, r.promptTok, r.genTok, r.clientAvg, r.daemonAvg, r.cpuP50, r.cores, r.cpuset, r.temp, r.state)
		if r.state == "ok" {
			ttft, pp, tg, here = append(ttft, r.ttft), append(pp, r.pp), append(tg, r.tg), append(here, r.clientAvg)
		}
	}
	fmt.Fprintln(e.Out)
	fmt.Fprintf(e.Out, "generation t/s (engine): %s\n", meter.Summarize(tg))
	fmt.Fprintf(e.Out, "prompt t/s (engine):     %s\n", meter.Summarize(pp))
	fmt.Fprintf(e.Out, "ttft s:                  %s\n", meter.Summarize(ttft))
	fmt.Fprintf(e.Out, "generation t/s (here):   %s\n", meter.Summarize(here))
	s.ctxInfo.print(e.Out)
	if *csvPath != "" {
		f, err := os.Create(*csvPath)
		if err != nil {
			return err
		}
		defer f.Close()
		fmt.Fprintln(f, "run,ttft_s,prompt_tps,gen_tps,prompt_tokens,gen_tokens,client_tps,daemon_tps,cpu_p50,cores,cpuset,max_temp_c,state")
		for _, r := range rows {
			fmt.Fprintf(f, "%d,%.3f,%.2f,%.3f,%.0f,%.0f,%.2f,%.2f,%.0f,%q,%q,%.1f,%s\n",
				r.i, r.ttft, r.pp, r.tg, r.promptTok, r.genTok, r.clientAvg, r.daemonAvg, r.cpuP50, r.cores, r.cpuset, r.temp, r.state)
		}
	}
	return nil
}

func val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// sortedKeys is the keys of m in order.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
