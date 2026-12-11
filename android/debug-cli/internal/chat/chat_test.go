package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"turbollm.dev/tdbg/internal/client"
)

// The bodies are byte-for-byte what the web UI's JSON.stringify produces for the same choices (field order and
// undefined fields left out): ChatScreen's first send → createConversation, and chat-api.ts sendMessage.
func TestBodies(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"blank create", BlankCreateBody("m|Q4|1", "", map[string]any{}, true),
			`{"modelKey":"m|Q4|1","chatAgentId":"blank","skillIds":[],"allowedTools":[],"preserveThinking":true}`},
		{"create with system and sampling", BlankCreateBody("m", "Be brief.", map[string]any{"temp": 0.5}, false),
			`{"modelKey":"m","systemPrompt":"Be brief.","chatAgentId":"blank","skillIds":[],"allowedTools":[],"sampling":{"temp":0.5},"preserveThinking":false}`},
		{"plain send", SendBody{Content: "hi"}, `{"content":"hi"}`},
		{"send with everything", SendBody{Content: "c", Images: []string{"data:image/png;base64,AA=="}, DocContext: "[Attached: a.txt]\nx",
			TextAttachments: []string{"a.txt"}, ThinkingBudget: ptr(0), ReasoningEffort: "low"},
			`{"content":"c","images":["data:image/png;base64,AA=="],"docContext":"[Attached: a.txt]\nx","textAttachments":["a.txt"],"thinkingBudget":0,"reasoningEffort":"low"}`},
		{"regenerate", ContinueBody{Regenerate: true, MessageID: "r1"}, `{"regenerate":true,"messageId":"r1"}`},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.v)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, raw, c.want)
		}
	}
}

func ptr(n int) *int { return &n }

func frame(event string, seq int, data string) string {
	if seq < 0 {
		return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data)
	}
	return fmt.Sprintf("event: %s\nid: %d\ndata: %s\n\n", event, seq, data)
}

// fakeDaemon scripts a chat turn: the POST's stream and each resume GET's.
type fakeDaemon struct {
	mu      sync.Mutex
	post    string
	streams []string // one per GET /stream, in order
	gets    []string // the query of each GET
	headers []http.Header
}

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headers = append(f.headers, r.Header.Clone())
	w.Header().Set("Content-Type", "text/event-stream")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, f.post)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/stream"):
		f.gets = append(f.gets, r.URL.RawQuery)
		if len(f.streams) == 0 {
			return
		}
		io.WriteString(w, f.streams[0])
		f.streams = f.streams[1:]
	default:
		http.NotFound(w, r)
	}
}

func follow(t *testing.T, f *fakeDaemon) (events []string, run string, err error) {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := client.New(srv.URL, "tllm-k", "test")
	open := func(ctx context.Context) (*http.Response, error) {
		return Send(ctx, c, "conv1", SendBody{Content: "hi"})
	}
	run, err = Follow(context.Background(), c, "conv1", open, FollowEvents{}, func(fr Frame) error {
		e := fr.Event
		if fr.HasSeq {
			e += fmt.Sprintf("#%d", fr.Seq)
		}
		events = append(events, e)
		return nil
	})
	return events, run, err
}

func TestFollowCompleteTurn(t *testing.T) {
	f := &fakeDaemon{post: frame("meta", 0, `{"userMessageId":"u1","assistantMessageId":"a1"}`) +
		frame("delta", 1, `{"delta":"he"}`) + frame("delta", 2, `{"delta":"llo"}`) + frame("done", 3, `{"message":{"id":"a1"}}`)}
	events, run, err := follow(t, f)
	if err != nil || run != "a1" {
		t.Fatalf("run %q err %v", run, err)
	}
	if got := strings.Join(events, " "); got != "meta#0 delta#1 delta#2 done#3" {
		t.Errorf("events = %s", got)
	}
	if len(f.gets) != 0 {
		t.Errorf("resumed without a drop: %v", f.gets)
	}
	h := f.headers[0]
	if h.Get("Accept") != "" || h.Get("Content-Type") != "application/json" || h.Get("X-TurboLLM-Auth") != "tllm-k" {
		t.Errorf("send headers %v", h)
	}
}

func TestFollowResumesAfterDrop(t *testing.T) {
	// The POST's stream ends after seq 1 without done (a dropped connection): resume from seq 2 of run a1.
	f := &fakeDaemon{
		post:    frame("meta", 0, `{"assistantMessageId":"a1"}`) + frame("delta", 1, `{"delta":"a"}`),
		streams: []string{frame("delta", 2, `{"delta":"b"}`) + frame("done", 3, `{}`)},
	}
	// A clean end of the POST's stream is "the turn is over" for followChatTurn: only a throw or lagged resumes. So the
	// drop is modeled as lagged, which resumes at once with the cursor.
	f.post += frame("lagged", -1, `{}`)
	events, _, err := follow(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, " "); got != "meta#0 delta#1 delta#2 done#3" {
		t.Errorf("events = %s", got)
	}
	if len(f.gets) != 1 || f.gets[0] != "fromSeq=2&run=a1" {
		t.Errorf("resume queries = %v", f.gets)
	}
	if f.headers[1].Get("Accept") != "text/event-stream" {
		t.Errorf("resume Accept = %q", f.headers[1].Get("Accept"))
	}
}

func TestFollowResetOnReplay(t *testing.T) {
	// The daemon no longer has the cursor and replays from seq 0: the view gets a reset first.
	f := &fakeDaemon{
		post: frame("meta", 0, `{"assistantMessageId":"a1"}`) + frame("delta", 1, `{"delta":"a"}`) + frame("lagged", -1, `{}`),
		streams: []string{frame("meta", 0, `{"assistantMessageId":"a1"}`) + frame("delta", 1, `{"delta":"a"}`) +
			frame("delta", 2, `{"delta":"b"}`) + frame("done", 3, `{}`)},
	}
	events, _, err := follow(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, " "); got != "meta#0 delta#1 reset meta#0 delta#1 delta#2 done#3" {
		t.Errorf("events = %s", got)
	}
}

func TestFollowRefusedSend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		io.WriteString(w, `{"error":{"code":"model_not_loaded","message":"Load a model."}}`)
	}))
	defer srv.Close()
	c := client.New(srv.URL, "k", "test")
	open := func(ctx context.Context) (*http.Response, error) { return Send(ctx, c, "c", SendBody{Content: "x"}) }
	_, err := Follow(context.Background(), c, "c", open, FollowEvents{}, func(Frame) error { return nil })
	var ae *client.APIError
	if err == nil || !strings.Contains(err.Error(), "model_not_loaded") {
		t.Fatalf("err = %v (%T)", err, ae)
	}
}

func TestReadFramesSkipsUnnamedAndInvalid(t *testing.T) {
	in := "data: {\"x\":1}\n\n" + frame("delta", -1, "not json") + frame("delta", 4, `{"delta":"ok"}`) + "event: notice\nid: abc\ndata: {}\n\n"
	var got []string
	readFrames(strings.NewReader(in), nil, func(f Frame) (bool, error) {
		got = append(got, fmt.Sprintf("%s:%v:%d", f.Event, f.HasSeq, f.Seq))
		return false, nil
	})
	if strings.Join(got, " ") != "delta:true:4 notice:false:0" {
		t.Errorf("frames = %v", got)
	}
}

func TestFollowResumesAfterBrokenConnection(t *testing.T) {
	var gets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			io.WriteString(w, frame("meta", 0, `{"assistantMessageId":"a1"}`)+frame("delta", 1, `{"delta":"a"}`))
			w.(http.Flusher).Flush()
			// Drop the connection mid-response (chunked, unterminated): the client sees an unexpected EOF.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		gets = append(gets, r.URL.RawQuery)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frame("delta", 2, `{"delta":"b"}`)+frame("done", 3, `{}`))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "k", "test")
	open := func(ctx context.Context) (*http.Response, error) { return Send(ctx, c, "c", SendBody{Content: "x"}) }
	var events []string
	reconnects := 0
	_, err := Follow(context.Background(), c, "c", open, FollowEvents{OnReconnect: func(int, string, int, error) { reconnects++ }}, func(f Frame) error {
		events = append(events, f.Event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, " ") != "meta delta delta done" || reconnects != 1 || len(gets) != 1 || gets[0] != "fromSeq=2&run=a1" {
		t.Errorf("events %v reconnects %d gets %v", events, reconnects, gets)
	}
}
