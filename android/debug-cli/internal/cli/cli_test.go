package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type call struct {
	Method, Path, Query, Body string
	Header                    http.Header
}

// fakeDaemon answers like the app's daemon for one loaded model and records every request.
type fakeDaemon struct {
	mu    sync.Mutex
	calls []call
}

const modelKey = "m 1|Q4_K_M|123"

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.Method, r.URL.Path, r.URL.RawQuery, string(body), r.Header.Clone()})
	f.mu.Unlock()
	if r.Header.Get("X-TurboLLM-Auth") != "tllm-test" && r.URL.Path != "/healthz" {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"code":"api_key_required","message":"key"}}`)
		return
	}
	j := func(s string) { w.Header().Set("Content-Type", "application/json"); io.WriteString(w, s) }
	switch {
	case r.URL.Path == "/api/v1/status":
		j(`{"version":"1.16.2","uptimeSec":5,"engine":{"id":"llama.cpp-cpu","name":"In-app llama.cpp","kind":"sdk","state":"running"},
			"model":{"key":"` + modelKey + `","name":"M","quant":"Q4_K_M","ctx":4096},"bench":{"running":false},"downloads":{"active":0}}`)
	case r.URL.Path == "/api/v1/engines":
		j(`{"engines":[{"id":"llama.cpp-cpu","name":"In-app llama.cpp","kind":"sdk","formats":["gguf"],"baseUrl":"http://127.0.0.1:41234"}],"activeEngineId":"llama.cpp-cpu"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models/"+modelKey:
		j(`{"key":"` + modelKey + `","name":"M","saved":{"ctx":4096,"inAppLlama":{"mode":"cpu"}},
			"profile":{"ctx":4096,"threads":4,"extraArgs":["--metrics"],"inAppLlama":{"mode":"cpu","kvTypeK":"f16"}}}`)
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/profile"):
		j(`{"ok":true}`)
	case r.URL.Path == "/api/v1/engine/start":
		j(`{"ok":true}`)
	case r.URL.Path == "/api/v1/engine/logs":
		j(`{"lines":["noise","[turbollm] llama-server options: -t 4 -c 4096"],"slots":[]}`)
	case r.URL.Path == "/api/v1/engine/logs/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: line\ndata: {\"line\":\"loading\"}\n\n")
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/conversations":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		io.WriteString(w, `{"id":"c1"}`)
	case r.URL.Path == "/api/v1/conversations/c1/messages":
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "event: meta\nid: 0\ndata: {\"userMessageId\":\"u1\",\"assistantMessageId\":\"a1\"}\n\n")
		io.WriteString(w, "event: progress\nid: 1\ndata: {\"phase\":\"prompt\",\"processed\":10,\"total\":10,\"pct\":100,\"tps\":250}\n\n")
		fl.Flush()
		for i, tok := range []string{"Hel", "lo", " there"} {
			time.Sleep(20 * time.Millisecond)
			io.WriteString(w, "event: delta\nid: "+strconv.Itoa(i+2)+"\ndata: {\"delta\":\""+tok+"\"}\n\n")
			fl.Flush()
		}
		io.WriteString(w, `event: done
id: 5
data: {"message":{"id":"a1","role":"assistant","content":"Hello there","stats":{"promptTokens":10,"promptMs":40,"promptTps":250,"cachedTokens":0,"genTokens":3,"genMs":60,"tps":50,"ttftMs":45,"totalMs":110,"ctxUsed":13,"ctxMax":4096}}}

`)
	case r.URL.Path == "/api/v1/chat/stop":
		j(`{"stopped":true}`)
	case r.URL.Path == "/api/v1/settings" && r.Method == http.MethodPatch:
		j(`{"ok":true}`)
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"code":"not_found","message":"`+r.Method+" "+r.URL.Path+`"}}`)
	}
}

func (f *fakeDaemon) find(method, path string) *call {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.calls {
		if f.calls[i].Method == method && f.calls[i].Path == path {
			return &f.calls[i]
		}
	}
	return nil
}

func run(t *testing.T, f *fakeDaemon, args ...string) (string, error) {
	t.Helper()
	return runWith(t, f, false, args...)
}

func runWith(t *testing.T, f *fakeDaemon, asJSON bool, args ...string) (string, error) {
	t.Helper()
	t.Setenv("TDBG_HOME", t.TempDir())
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	var out, errb bytes.Buffer
	e := &Env{Package: "com.turbollm.none", Host: "127.0.0.1", Port: port, Key: "tllm-test", Interval: 50 * time.Millisecond,
		NoForeground: true, JSON: asJSON, Out: &out, Err: &errb}
	cmd := commands()[args[0]]
	err := cmd.run(context.Background(), e, args[1:])
	return out.String() + errb.String(), err
}

func TestChatSendsWhatTheAppSends(t *testing.T) {
	f := &fakeDaemon{}
	out, err := run(t, f, "chat", "Say hi", "--temp", "0.5", "--think-budget", "0", "--no-proc", "--no-poll")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	create := f.find("POST", "/api/v1/conversations")
	if create == nil || create.Body != `{"modelKey":"`+modelKey+`","chatAgentId":"blank","skillIds":[],"allowedTools":[],"sampling":{"temp":0.5},"preserveThinking":true}` {
		t.Errorf("create body: %+v", create)
	}
	send := f.find("POST", "/api/v1/conversations/c1/messages")
	if send == nil || send.Body != `{"content":"Say hi","thinkingBudget":0}` {
		t.Fatalf("send body: %+v", send)
	}
	if send.Header.Get("Accept") != "" || send.Header.Get("Origin") != "" || send.Header.Get("Content-Type") != "application/json" {
		t.Errorf("send headers: %v", send.Header)
	}
	for _, want := range []string{
		`load engine_id=llama.cpp-cpu engine_name="In-app llama.cpp" engine_kind=sdk model_key="m 1|Q4_K_M|123"`,
		`profile ctx=4096 extraArgs="[\"--metrics\"]" inAppLlama.kvTypeK=f16 inAppLlama.mode=cpu threads=4`,
		`engine_option line=[turbollm] llama-server options: -t 4 -c 4096`,
		`turn conv=c1 mode=send model="m 1|Q4_K_M|123" prompt_chars=6`,
		`sample t=`,
		`reply chars=11 text="Hello there"`,
		`result conv=c1 run=a1 state=done wall_s=`,
		`timings source=engine prompt_tokens=10 cached_tokens=0 prompt_ms=40 prompt_tps=250 gen_tokens=3 gen_ms=60 gen_tps=50 ttft_ms=45 total_ms=110 ctx_used=13 ctx_max=4096`,
		`client tokens=3 reasoning_tokens=0 first_frame_s=`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// Every line is a record: a kind, then key=value fields.
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		kind, rest, _ := strings.Cut(l, " ")
		if kind == "" || strings.ContainsAny(kind, "=\"") || (rest != "" && !strings.Contains(rest, "=")) {
			t.Errorf("not a record: %q", l)
		}
		if strings.Contains(l, "\x1b") {
			t.Errorf("terminal escape in %q", l)
		}
	}
}

func TestChatJSONRecords(t *testing.T) {
	f := &fakeDaemon{}
	out, err := runWith(t, f, true, "chat", "Say hi", "--no-proc", "--no-poll")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	kinds := map[string]int{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("not JSON: %q: %v", l, err)
		}
		kinds[rec["kind"].(string)]++
		if rec["kind"] == "reply" && rec["text"] != "Hello there" {
			t.Errorf("reply: %v", rec)
		}
		if rec["kind"] == "timings" && rec["gen_tps"] != 50.0 {
			t.Errorf("timings: %v", rec)
		}
		if rec["kind"] == "profile" {
			if m, ok := rec["extraArgs"].([]any); !ok || len(m) != 1 {
				t.Errorf("profile: %v", rec)
			}
		}
	}
	for _, k := range []string{"load", "profile", "engine_option", "turn", "sample", "reply", "result", "timings", "client"} {
		if kinds[k] == 0 {
			t.Errorf("no %s record in:\n%s", k, out)
		}
	}
}

func TestChatStopAfterIsTheStopButton(t *testing.T) {
	f := &fakeDaemon{}
	out, err := run(t, f, "chat", "Say hi", "--no-proc", "--no-poll", "--no-context", "--stop-after", "30ms")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	stop := f.find("POST", "/api/v1/chat/stop")
	if stop == nil || stop.Body != `{"conversationId":"c1","messageId":"a1"}` {
		t.Fatalf("stop: %+v\n%s", stop, out)
	}
	if !strings.Contains(out, "stop t=") || !strings.Contains(out, "reason=stop-after run=a1") || !strings.Contains(out, "state=stopped") {
		t.Errorf("output:\n%s", out)
	}
}

func TestLoadWithSettingsIsTheModelDialogsLoad(t *testing.T) {
	f := &fakeDaemon{}
	out, err := run(t, f, "load", modelKey, "threads=6", "inAppLlama.kvTypeK=q8_0", "extraArgs+=--no-warmup")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	put := f.find("PUT", "/api/v1/models/"+modelKey+"/profile")
	want := `{"ctx":4096,"extraArgs":["--metrics","--no-warmup"],"inAppLlama":{"kvTypeK":"q8_0","mode":"cpu"},"threads":6,"userSetOnly":true}`
	if put == nil || put.Query != "engine=llama.cpp-cpu" || put.Body != want {
		t.Errorf("profile PUT: %+v", put)
	}
	start := f.find("POST", "/api/v1/engine/start")
	if start == nil || start.Body != `{"modelKey":"`+modelKey+`","profileOverrides":`+want+`}` {
		t.Errorf("start: %+v", start)
	}
	if !strings.Contains(out, `loaded model="`+modelKey+`" t_s=`) || !strings.Contains(out, `ok action=profile_save model="`+modelKey+`" engine=llama.cpp-cpu ctx=4096`) {
		t.Errorf("output:\n%s", out)
	}
}

func TestLoadPlainIsThePickersLoad(t *testing.T) {
	f := &fakeDaemon{}
	if out, err := run(t, f, "load", modelKey, "--no-follow"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if f.find("PUT", "/api/v1/models/"+modelKey+"/profile") != nil {
		t.Error("the picker's load saved a profile")
	}
	if start := f.find("POST", "/api/v1/engine/start"); start == nil || start.Body != `{"modelKey":"`+modelKey+`"}` {
		t.Errorf("start: %+v", start)
	}
}

func TestSettingsSet(t *testing.T) {
	f := &fakeDaemon{}
	out, err := run(t, f, "settings", "set", "modelDefaults.maxTokens=512", "requestLog.captureBodies=true")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "ok action=settings_set\nsetting path=modelDefaults.maxTokens value=512\nsetting path=requestLog.captureBodies value=true\n"; out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
	p := f.find("PATCH", "/api/v1/settings")
	if p == nil || p.Body != `{"modelDefaults":{"maxTokens":512},"requestLog":{"captureBodies":true}}` {
		t.Errorf("patch: %+v", p)
	}
}

func TestRefusedKeyExplains(t *testing.T) {
	f := &fakeDaemon{}
	t.Setenv("TDBG_HOME", t.TempDir())
	srv := httptest.NewServer(f)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	e := &Env{Host: "127.0.0.1", Port: port, Key: "tllm-wrong", Out: io.Discard, Err: io.Discard}
	err := runStatus(context.Background(), e, nil)
	if err == nil {
		t.Fatal("no error")
	}
	var errb bytes.Buffer
	e.Err = &errb
	if code := e.fail(err); code != 1 {
		t.Errorf("exit code %d", code)
	}
	if got := errb.String(); !strings.HasPrefix(got, "error type=api status=401 code=api_key_required message=key hint=") || !strings.Contains(got, "tdbg login") {
		t.Errorf("error record: %q", got)
	}
	errb.Reset()
	if code := e.fail(usagef("usage: tdbg x")); code != 2 || errb.String() != "error type=usage message=\"usage: tdbg x\"\n" {
		t.Errorf("usage error: %d %q", code, errb.String())
	}
}

func TestFormatRec(t *testing.T) {
	var nilF *float64
	pairs := []any{"a", "plain", "b", "two words", "c", "", "d", str0(""), "e", 1.23456, "f", nilF, "g", 3, "h", true,
		"i", time.Duration(1500) * time.Millisecond, "j", []string{"x", "y"}, "k", jsonNull{}, "l", "q\"uote=\n", "data", tail(`{"x": 1}`)}
	if got, want := formatRec(false, "k1", pairs), `k1 a=plain b="two words" d="" e=1.235 g=3 h=true i=1.5 j=x,y k=null l="q\"uote=\n" data={"x": 1}`+"\n"; got != want {
		t.Errorf("logfmt:\n got %s\nwant %s", got, want)
	}
	if got, want := formatRec(true, "k1", pairs), `{"kind":"k1","a":"plain","b":"two words","d":"","e":1.235,"g":3,"h":true,"i":1.5,"j":"x,y","k":null,"l":"q\"uote=\n","data":{"x":1}}`+"\n"; got != want {
		t.Errorf("json:\n got %s\nwant %s", got, want)
	}
	if got := formatRec(true, "x", []any{"line", tail("not json <b>")}); got != `{"kind":"x","line":"not json <b>"}`+"\n" {
		t.Errorf("json tail: %s", got)
	}
	if got := formatRec(false, "x", []any{"line", tail("a\nb")}); got != "x line=a\\nb\n" {
		t.Errorf("tail newline: %q", got)
	}
}

func TestParseInterspersedFlags(t *testing.T) {
	e := &Env{Out: io.Discard, Err: io.Discard}
	fs := e.flags("x", "x")
	n := fs.Int("n", 0, "")
	pos, err := parse(fs, []string{"a", "-n", "3", "b", "--", "-c"})
	if err != nil || *n != 3 || strings.Join(pos, ",") != "a,b,-c" {
		t.Errorf("pos %v n %d err %v", pos, *n, err)
	}
}
