package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSEReader(t *testing.T) {
	in := ": keep-alive\r\n" +
		"event: meta\r\nid: 0\r\ndata: {\"a\":1}\r\n\r\n" +
		"data: line one\ndata:line two\n\n" + // no event name; two data lines joined, one leading space stripped
		"event: empty\n\n" + // no data: not dispatched
		"id: 7\nevent: delta\ndata:  two spaces\n\n" +
		"event: partial\ndata: {\"cut\":" // incomplete trailing block: dropped
	r := NewSSEReader(strings.NewReader(in))
	var comments []string
	r.OnComment = func(c string) { comments = append(comments, c) }
	var got []SSEMessage
	for {
		m, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, m)
	}
	want := []SSEMessage{
		{Event: "meta", Data: `{"a":1}`, ID: "0", HasID: true},
		{Data: "line one\nline two"},
		{Event: "delta", Data: " two spaces", ID: "7", HasID: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d messages %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if len(comments) != 1 || comments[0] != " keep-alive" {
		t.Errorf("comments = %q", comments)
	}
}

func TestDoHeadersAndErrors(t *testing.T) {
	var seen http.Header
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		body, _ = io.ReadAll(r.Body)
		if r.URL.Path == "/fail" {
			w.WriteHeader(409)
			io.WriteString(w, `{"error":{"code":"engine_running","message":"Stop it first.","field":"x"}}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	var trace bytes.Buffer
	c := New(srv.URL, "tllm-secretsecretsecret", "test")
	c.TraceBodies = true
	c.Trace = func(kind string, pairs ...any) { fmt.Fprintf(&trace, "%s %s\n", kind, pairs) }

	var out struct{ OK bool }
	if err := c.Send(context.Background(), http.MethodPost, "/api/v1/x", map[string]any{"b": 1}, &out); err != nil || !out.OK {
		t.Fatalf("send: %v %+v", err, out)
	}
	if got := seen.Get("X-TurboLLM-Auth"); got != "tllm-secretsecretsecret" {
		t.Errorf("auth header = %q", got)
	}
	if seen.Get("Origin") != "" || seen.Get("Authorization") != "" || seen.Get("Cookie") != "" {
		t.Errorf("unexpected credential/origin headers: %v", seen)
	}
	if seen.Get("Accept") != "application/json" || seen.Get("Content-Type") != "application/json" {
		t.Errorf("default headers: %v", seen)
	}
	if string(body) != `{"b":1}` {
		t.Errorf("body = %s", body)
	}
	if strings.Contains(trace.String(), "secretsecret") {
		t.Errorf("trace leaks the key:\n%s", trace.String())
	}
	if !strings.Contains(trace.String(), "http_request") || !strings.Contains(trace.String(), "X-Turbollm-Auth") {
		t.Errorf("trace has no request record with headers:\n%s", trace.String())
	}

	err := c.Send(context.Background(), http.MethodPost, "/fail", map[string]any{}, nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 409 || ae.Code != "engine_running" || ae.Field != "x" {
		t.Fatalf("error = %#v", err)
	}
	if !IsStatus(err, 404, 409) || IsStatus(err, 500) {
		t.Error("IsStatus")
	}

	// NoKey and NoDefaultHeaders: a chat send carries only Content-Type and the key.
	if _, err := c.Do(context.Background(), Request{Method: http.MethodGet, Path: "/healthz", NoKey: true}); err != nil {
		t.Fatal(err)
	}
	if seen.Get("X-TurboLLM-Auth") != "" {
		t.Error("NoKey sent a key")
	}
	resp, err := c.Do(context.Background(), Request{Method: http.MethodPost, Path: "/m", JSON: map[string]any{}, NoDefaultHeaders: true,
		Headers: map[string]string{"Content-Type": "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if seen.Get("Accept") != "" || seen.Get("Content-Type") != "application/json" {
		t.Errorf("NoDefaultHeaders: %v", seen)
	}
}

func TestUnreachable(t *testing.T) {
	c := New("http://127.0.0.1:1", "", "test")
	_, err := c.Do(context.Background(), Request{Method: http.MethodGet, Path: "/"})
	if !Unreachable(err) {
		t.Fatalf("Unreachable(%v) = false", err)
	}
}
