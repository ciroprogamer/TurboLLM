package cli

import (
	"bytes"
	"context"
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
	t.Setenv("TDBG_HOME", t.TempDir())
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	var out, errb bytes.Buffer
	e := &Env{Package: "com.turbollm.none", Host: "127.0.0.1", Port: port, Key: "tllm-test", Interval: 50 * time.Millisecond,
		NoForeground: true, Out: &out, Err: &errb}
	cmd := commands()[args[0]]
	err := cmd.run(context.Background(), e, args[1:])
	return out.String() + errb.String(), err
}

func TestChatSendsWhatTheAppSends(t *testing.T) {
	f := &fakeDaemon{}
	out, err := run(t, f, "chat", "Say hi", "--temp", "0.5", "--think-budget", "0", "--no-proc", "--no-poll", "--meter", "line")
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
	for _, want := range []string{"Hello there", "generate     3 tok in 60 ms = 50.0 t/s", "prompt    10 tok", "llama-server options: -t 4 -c 4096", "reply a1 in conversation c1: done"} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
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
	if !strings.Contains(out, "loaded "+modelKey) {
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
	if out, err := run(t, f, "settings", "set", "modelDefaults.maxTokens=512", "requestLog.captureBodies=true"); err != nil {
		t.Fatalf("%v\n%s", err, out)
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
	if err == nil || !strings.Contains(explain(e, err), "tdbg login") {
		t.Errorf("explain: %v", err)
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
