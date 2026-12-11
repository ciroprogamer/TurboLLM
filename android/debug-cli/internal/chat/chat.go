// Package chat sends a chat turn exactly as the app's web UI does and follows its reply.
//
// Every body and header here mirrors turbollm/web/src (feat/rewrite):
//   - CreateBody: ChatScreen.tsx's first send (mut.create → chat-api.ts createConversation).
//   - SendBody: chat-api.ts sendMessage's JSON.stringify, field for field, undefined fields left out.
//   - Follow: chat-api.ts followChatTurn: the cursor, reset, lagged and resume rules.
//   - Stop: chat-api.ts stopGeneration.
//
// The daemon runs the turn; closing the stream never stops it (only Stop does), so a dropped connection resumes by GET.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"turbollm.dev/tdbg/internal/client"
)

// CreateBody is POST /api/v1/conversations as ChatScreen.tsx sends it on a chat's first message. Field order is the
// web object's, so the JSON is byte-for-byte what the web UI sends for the same choices.
//
// On Android the default chat agent is "blank" (personas.ts getDefaultAgentId: isAndroid ? 'blank' : 'default', unless
// the user picked another default in the app). Blank's config (agent-conversation.ts buildAgentConfig, personas.ts):
// no system prompt (buildSystemPrompt returns ” → `finalSystemPrompt || undefined`), allowedTools [] (its fixed tool
// list), toolPolicy undefined, and skillIds [] (chat-skills.ts skillIdsForNewConversation: Blank never takes the
// default skills). preserveThinking starts true (ChatScreen pendingPreserveThinking).
type CreateBody struct {
	ModelKey         string         `json:"modelKey"`
	SystemPrompt     string         `json:"systemPrompt,omitempty"`
	ToolPolicy       string         `json:"toolPolicy,omitempty"`
	ChatAgentID      string         `json:"chatAgentId,omitempty"`
	SkillIDs         []string       `json:"skillIds"`
	AllowedTools     []string       `json:"allowedTools"`
	Sampling         map[string]any `json:"sampling,omitempty"`
	PreserveThinking bool           `json:"preserveThinking"`
}

// BlankCreateBody is the Android app's default first-send body for a chat on the loaded model.
func BlankCreateBody(modelKey, systemPrompt string, sampling map[string]any, preserveThinking bool) CreateBody {
	if len(sampling) == 0 {
		sampling = nil // `Object.keys(pendingSampling).length ? pendingSampling : undefined`
	}
	return CreateBody{
		ModelKey:         modelKey,
		SystemPrompt:     systemPrompt, // Thread settings' system prompt wins over the agent's (empty for Blank)
		ChatAgentID:      "blank",
		SkillIDs:         []string{},
		AllowedTools:     []string{},
		Sampling:         sampling,
		PreserveThinking: preserveThinking,
	}
}

// SendBody is chat-api.ts sendMessage's body. Pointers and omitempty reproduce `x ? x : undefined`.
type SendBody struct {
	Content         string   `json:"content"`
	Images          []string `json:"images,omitempty"`
	Audio           []string `json:"audio,omitempty"`
	ReplyAudio      bool     `json:"replyAudio,omitempty"`
	StreamAudio     bool     `json:"streamAudio,omitempty"`
	DocContext      string   `json:"docContext,omitempty"`
	TextAttachments []string `json:"textAttachments,omitempty"`
	// Sent unless -1 (the default, "engine decides"): 0 turns thinking off.
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	// Turbo Link only: a remote machine's qualified id. Local chat ignores it.
	Model string `json:"model,omitempty"`
}

// ContinueBody is chat-api.ts continueConversation's body (regenerate / edit).
type ContinueBody struct {
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	Model           string `json:"model,omitempty"`
	Regenerate      bool   `json:"regenerate,omitempty"`
	MessageID       string `json:"messageId,omitempty"`
}

// Frame is one chat SSE frame (web/src/lib/chat-types.ts ChatFrame), with its seq when numbered.
type Frame struct {
	Event  string
	Data   json.RawMessage
	Seq    int
	HasSeq bool
	At     time.Time
}

var digits = regexp.MustCompile(`^\d+$`)

// readFrames turns a chat SSE body into frames as chatSseEvents does: unnamed or non-JSON messages are skipped.
func readFrames(body io.Reader, onComment func(string), yield func(Frame) (stop bool, err error)) error {
	r := client.NewSSEReader(body)
	r.OnComment = onComment
	for {
		m, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if m.Event == "" {
			continue
		}
		if !json.Valid([]byte(m.Data)) {
			continue
		}
		f := Frame{Event: m.Event, Data: json.RawMessage(m.Data), At: time.Now()}
		if m.HasID && digits.MatchString(m.ID) {
			fmt.Sscan(m.ID, &f.Seq)
			f.HasSeq = true
		}
		stop, err := yield(f)
		if err != nil || stop {
			return err
		}
	}
}

// Send posts the user's message and returns the open SSE response: POST /api/v1/conversations/:id/messages with the
// headers sendMessage sends ({'Content-Type': 'application/json', ...authHeaders()}: no Accept).
func Send(ctx context.Context, c *client.Client, convID string, body SendBody) (*http.Response, error) {
	return c.Do(ctx, client.Request{
		Method:           http.MethodPost,
		Path:             "/api/v1/conversations/" + url.PathEscape(convID) + "/messages",
		JSON:             body,
		NoDefaultHeaders: true,
		Headers:          map[string]string{"Content-Type": "application/json"},
	})
}

// Continue posts /continue (regenerate or retry) and returns the open SSE response.
func Continue(ctx context.Context, c *client.Client, convID string, body ContinueBody) (*http.Response, error) {
	return c.Do(ctx, client.Request{
		Method:           http.MethodPost,
		Path:             "/api/v1/conversations/" + url.PathEscape(convID) + "/continue",
		JSON:             body,
		NoDefaultHeaders: true,
		Headers:          map[string]string{"Content-Type": "application/json"},
	})
}

// Stream opens GET /api/v1/conversations/:id/stream as streamConversation does (Accept: text/event-stream). run ""
// attaches to whatever reply holds the chat now.
func Stream(ctx context.Context, c *client.Client, convID, run string, fromSeq int) (*http.Response, error) {
	q := url.Values{}
	if run != "" {
		q.Set("run", run)
		q.Set("fromSeq", fmt.Sprint(fromSeq))
	}
	path := "/api/v1/conversations/" + url.PathEscape(convID) + "/stream"
	if s := q.Encode(); s != "" {
		path += "?" + s
	}
	return c.Do(ctx, client.Request{
		Method:           http.MethodGet,
		Path:             path,
		NoDefaultHeaders: true,
		Headers:          map[string]string{"Accept": "text/event-stream"},
	})
}

// Stop is POST /api/v1/chat/stop {conversationId, messageId}: what stops a reply.
func Stop(ctx context.Context, c *client.Client, convID, messageID string) (bool, error) {
	var out struct {
		OK      bool  `json:"ok"`
		Stopped *bool `json:"stopped"`
	}
	body := map[string]any{"conversationId": convID}
	if messageID != "" {
		body["messageId"] = messageID
	}
	err := c.Send(ctx, http.MethodPost, "/api/v1/chat/stop", body, &out)
	return out.Stopped == nil || *out.Stopped, err
}

// Resume tuning, as chat-api.ts: RESUME_ATTEMPTS and resumeDelay.
const ResumeAttempts = 6

func resumeDelay(attempt int) time.Duration {
	ms := 500 * attempt
	if ms > 3000 {
		ms = 3000
	}
	return time.Duration(ms) * time.Millisecond
}

// FollowEvents reports what Follow does beyond the frames: reconnects, for the live report.
type FollowEvents struct {
	OnReconnect func(attempt int, run string, fromSeq int, cause error)
	OnComment   func(string) // keep-alives, for --events
}

// Opener starts a turn (Send or Continue). It must return the open SSE response.
type Opener func(ctx context.Context) (*http.Response, error)

// Follow is followChatTurn. first == nil attaches to the reply running now. yield sees every frame, plus a synthetic
// "reset" frame before the first numbered frame of a connection whose seq is not the cursor it asked for (and before
// the first numbered frame of a fresh attach). It returns after `done` or `error`, or when the daemon ends a stream
// cleanly. The returned run is the reply's id (the assistant message), for Stop.
func Follow(ctx context.Context, c *client.Client, convID string, first Opener, ev FollowEvents, yield func(Frame) error) (run string, err error) {
	next := 0
	accepted := first == nil
	attempt := 0
	asked := -1 // null: a fresh attach
	if first != nil {
		asked = 0
	}
	open := func() (*http.Response, error) {
		if first != nil {
			resp, err := first(ctx)
			first = nil
			if err == nil {
				accepted = true // the daemon answered 200: the turn exists (onAccepted)
			}
			return resp, err
		}
		return Stream(ctx, c, convID, run, next)
	}
	for {
		firstNumbered := true
		lagged := false
		finished := false
		cerr := func() error {
			resp, err := open()
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			return readFrames(resp.Body, ev.OnComment, func(f Frame) (bool, error) {
				if f.Event == "lagged" {
					lagged = true
					return true, nil
				}
				if f.Event == "meta" {
					var m struct {
						AssistantMessageID string `json:"assistantMessageId"`
					}
					if json.Unmarshal(f.Data, &m) == nil && m.AssistantMessageID != "" {
						run = m.AssistantMessageID
					}
					accepted = true
				}
				if f.HasSeq {
					if firstNumbered {
						firstNumbered = false
						if asked < 0 || f.Seq != asked {
							if err := yield(Frame{Event: "reset", Data: json.RawMessage(`{}`), At: f.At}); err != nil {
								return true, err
							}
						}
					}
					next = f.Seq + 1
					attempt = 0
				}
				if err := yield(f); err != nil {
					return true, err
				}
				if f.Event == "done" || f.Event == "error" {
					finished = true
					return true, nil
				}
				return false, nil
			})
		}()
		if cerr == nil {
			if finished || !lagged {
				return run, nil
			}
			attempt++
			if attempt > ResumeAttempts {
				return run, errors.New("the reply could not be followed: its stream kept falling behind")
			}
			if ev.OnReconnect != nil {
				ev.OnReconnect(attempt, run, next, errors.New("lagged"))
			}
		} else {
			if ctx.Err() != nil {
				return run, ctx.Err()
			}
			if !accepted {
				return run, cerr
			}
			var ae *client.APIError
			if errors.As(cerr, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != 408 && ae.Status != 429 {
				return run, cerr
			}
			attempt++
			if attempt > ResumeAttempts {
				return run, cerr
			}
			if ev.OnReconnect != nil {
				ev.OnReconnect(attempt, run, next, cerr)
			}
			select {
			case <-ctx.Done():
				return run, ctx.Err()
			case <-time.After(resumeDelay(attempt)):
			}
		}
		if run != "" {
			asked = next
		} else {
			asked = -1
		}
	}
}

// Frame payloads (chat-types.ts).

// Meta is the `meta` frame.
type Meta struct {
	UserMessageID      string `json:"userMessageId"`
	AssistantMessageID string `json:"assistantMessageId"`
}

// Delta is a `delta` or `reasoning` frame.
type Delta struct {
	Delta string `json:"delta"`
}

// Progress is a `progress` frame: the prefill as the engine reports it.
type Progress struct {
	Phase     string  `json:"phase"`
	Processed float64 `json:"processed"`
	Total     float64 `json:"total"`
	Pct       float64 `json:"pct"`
	Tps       float64 `json:"tps"`
}

// Stats is MessageStats: the final numbers, from the engine's timings.
type Stats struct {
	PromptTokens  *float64 `json:"promptTokens"`
	PromptMs      *float64 `json:"promptMs"`
	PromptTps     *float64 `json:"promptTps"`
	CachedTokens  *float64 `json:"cachedTokens"`
	GenTokens     *float64 `json:"genTokens"`
	GenMs         *float64 `json:"genMs"`
	Tps           *float64 `json:"tps"`
	TtftMs        *float64 `json:"ttftMs"`
	TotalMs       *float64 `json:"totalMs"`
	ThinkMs       *float64 `json:"thinkMs"`
	CtxUsed       *float64 `json:"ctxUsed"`
	CtxMax        *float64 `json:"ctxMax"`
	Model         string   `json:"model"`
	Aborted       bool     `json:"aborted"`
	DraftTokens   *float64 `json:"draftTokens"`
	DraftAccepted *float64 `json:"draftAccepted"`
}

// Message is the stored message a `done` frame carries.
type Message struct {
	ID        string          `json:"id"`
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	Reasoning string          `json:"reasoning"`
	Stats     *Stats          `json:"stats"`
	ToolCalls json.RawMessage `json:"toolCalls"`
}

// Done is the `done` frame.
type Done struct {
	Message *Message `json:"message"`
}

// ErrorFrame is the `error` frame.
type ErrorFrame struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ToolCall is a `tool_call` frame.
type ToolCall struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Args   json.RawMessage `json:"args"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
}
