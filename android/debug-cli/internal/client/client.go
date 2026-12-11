// Package client talks to the TurboLLM daemon that runs inside the installed Android app, the way the app's own web
// UI does (turbollm/web/src/lib/api.ts request(), chat-api.ts req()):
//
//   - Accept: application/json on every JSON call, Content-Type: application/json when there is a body;
//   - the API key in X-TurboLLM-Auth, the header the web UI sends a stored key in (api.ts authHeaders);
//   - never an Origin, Referer or Fetch-Metadata header: the daemon refuses a browser's cross-site write, and a CLI is
//     not a browser (auth.ts BROWSER_HEADERS);
//   - straight to 127.0.0.1, never through a proxy (DaemonAuth.kt goes to the port itself for the same reason).
//
// The key is what an adb shell needs: the app's own secret (TURBOLLM_APP_SECRET) never leaves the app process, and a
// loopback caller without it is judged like a LAN peer, which a valid key admits (auth.ts appSecretPresented).
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// AuthHeader is the header the web UI sends a stored API key in (web/src/lib/api.ts authHeaders).
const AuthHeader = "X-TurboLLM-Auth"

// Client is one daemon connection.
type Client struct {
	Base      string // http://127.0.0.1:7000
	Key       string
	UserAgent string
	// Verbose traces every request (method, path, status, time) through Trace; TraceBodies adds headers and bodies.
	Verbose     bool
	TraceBodies bool
	// Trace receives the trace records: http_request, http_response, http_error, http_body (kind, then key/value pairs).
	Trace func(kind string, pairs ...any)
	HTTP  *http.Client
	seq   atomic.Int64
}

// New returns a client for the daemon at base.
func New(base, key, version string) *Client {
	tr := &http.Transport{
		Proxy:               nil, // to the port itself, never through a system proxy
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
		// The daemon's SSE responses must not be buffered or decompressed behind our back.
		DisableCompression: true,
	}
	return &Client{
		Base:      strings.TrimRight(base, "/"),
		Key:       key,
		UserAgent: "tdbg/" + version,
		Trace:     func(string, ...any) {},
		HTTP:      &http.Client{Transport: tr},
	}
}

// APIError is the daemon's error envelope { error: { code, message } } with the HTTP status.
type APIError struct {
	Status  int
	Code    string
	Message string
	Field   string
	Body    string
}

func (e *APIError) Error() string {
	if e.Code != "" || e.Message != "" {
		msg := fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
		if e.Field != "" {
			msg += " (field " + e.Field + ")"
		}
		return msg
	}
	b := strings.TrimSpace(e.Body)
	if len(b) > 300 {
		b = b[:300] + "…"
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, b)
}

// IsStatus reports whether err is an APIError with one of the statuses.
func IsStatus(err error, statuses ...int) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	for _, s := range statuses {
		if ae.Status == s {
			return true
		}
	}
	return false
}

// Unreachable reports whether err means nothing answered on the daemon's port (the app is not running, or its
// daemon has not bound yet).
func Unreachable(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe) || strings.Contains(fmt.Sprint(err), "connection refused")
}

// Request is one call. JSON, when not nil, is sent as the body with Content-Type: application/json, exactly as the web
// client's `json:` init does. Raw, when not nil, is sent as is (with ContentType).
type Request struct {
	Method      string
	Path        string
	JSON        any
	Raw         []byte
	ContentType string
	// Headers replaces the default headers for calls whose web counterpart sends a different set (the chat send POST
	// sends Content-Type and the key only, no Accept; the stream GET sends Accept: text/event-stream).
	Headers map[string]string
	// NoDefaultHeaders: send Headers only (plus the key).
	NoDefaultHeaders bool
	// NoKey: send no key (healthz, or a check of what the daemon does without one).
	NoKey bool
	// Timeout applies to JSON calls (the whole call, body included); 0 means 60 s there. Do has none: streams.
	Timeout time.Duration
}

// Do sends the request and returns the raw response; the caller closes its body. A status >= 400 is returned as an
// *APIError with the body read.
func (c *Client) Do(ctx context.Context, r Request) (*http.Response, error) {
	var body io.Reader
	var sent []byte
	if r.JSON != nil {
		b, err := json.Marshal(r.JSON)
		if err != nil {
			return nil, err
		}
		sent = b
		body = bytes.NewReader(b)
	} else if r.Raw != nil {
		sent = r.Raw
		body = bytes.NewReader(r.Raw)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, c.Base+r.Path, body)
	if err != nil {
		return nil, err
	}
	if !r.NoDefaultHeaders {
		req.Header.Set("Accept", "application/json")
		if r.JSON != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if r.Raw != nil && r.ContentType != "" {
		req.Header.Set("Content-Type", r.ContentType)
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	if c.Key != "" && !r.NoKey {
		req.Header.Set(AuthHeader, c.Key)
	}
	req.Header.Set("User-Agent", c.UserAgent)

	n := c.seq.Add(1)
	start := time.Now()
	if c.Verbose || c.TraceBodies {
		pairs := []any{"n", n, "method", r.Method, "path", r.Path}
		if c.TraceBodies {
			h := map[string]string{}
			for k, v := range req.Header {
				val := strings.Join(v, ",")
				if strings.EqualFold(k, AuthHeader) || strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "X-Api-Key") {
					val = redact(val)
				}
				h[k] = val
			}
			raw, _ := json.Marshal(h)
			pairs = append(pairs, "headers", json.RawMessage(raw))
			if len(sent) > 0 {
				pairs = append(pairs, "body", truncate(string(sent), 4000))
			}
		}
		c.Trace("http_request", pairs...)
	}
	resp, err := c.HTTP.Do(req)
	ms := func() int64 { return time.Since(start).Milliseconds() }
	if err != nil {
		if c.Verbose || c.TraceBodies {
			c.Trace("http_error", "n", n, "ms", ms(), "error", err.Error())
		}
		return nil, err
	}
	if c.Verbose || c.TraceBodies {
		c.Trace("http_response", "n", n, "status", resp.StatusCode, "content_type", resp.Header.Get("Content-Type"), "ms", ms())
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if c.TraceBodies {
			c.Trace("http_body", "n", n, "body", truncate(string(raw), 4000))
		}
		return nil, parseError(resp.StatusCode, raw)
	}
	return resp, nil
}

func parseError(status int, raw []byte) error {
	ae := &APIError{Status: status, Body: string(raw)}
	var env struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Field   string `json:"field"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil && env.Error != nil {
		ae.Code, ae.Message, ae.Field = env.Error.Code, env.Error.Message, env.Error.Field
	}
	return ae
}

// JSON sends the request and decodes a JSON answer into out (which may be nil). 204 leaves out untouched.
func (c *Client) JSON(ctx context.Context, r Request, out any) error {
	if r.Timeout == 0 {
		r.Timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	resp, err := c.Do(ctx, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if c.TraceBodies {
		c.Trace("http_body", "path", r.Path, "body", truncate(string(raw), 4000))
	}
	if resp.StatusCode == http.StatusNoContent || out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if p, ok := out.(*[]byte); ok {
		*p = raw
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decoding %s %s: %w", r.Method, r.Path, err)
	}
	return nil
}

// Get is JSON for a GET.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.JSON(ctx, Request{Method: http.MethodGet, Path: path}, out)
}

// Send is JSON for a call with a JSON body.
func (c *Client) Send(ctx context.Context, method, path string, body, out any) error {
	return c.JSON(ctx, Request{Method: method, Path: path, JSON: body}, out)
}

func redact(s string) string {
	if len(s) <= 9 {
		return "***"
	}
	return s[:9] + "…"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("… (%d bytes)", len(s))
}
