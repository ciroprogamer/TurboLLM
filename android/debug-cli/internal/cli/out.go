package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// tdbg's output is records, one per line, written in order and never redrawn:
//
//	kind key=value key="quoted value" … data=<rest of the line>
//
// (logfmt), or with --json one JSON object per line: {"kind":"…","key":value,…}. A record's keys come in a fixed
// order; a value that is absent is left out, never written as a placeholder. Strings with spaces, quotes, '=' or
// control characters are Go-quoted ("a\nb"). A payload that is JSON or a raw log line is the record's last field
// (a `tail`), written verbatim to the end of the line (embedded as JSON with --json).
//
// Records go to stdout; `error` and `warning` records go to stderr.

// tail is a record's last field, written verbatim: a JSON payload or a raw log line.
type tail string

// str0 is a string field written even when empty (an empty setting is still a setting).
type str0 string

// jsonNull is a field whose value is JSON null (written as null, not left out).
type jsonNull struct{}

// ok writes the record of an action the daemon accepted: ok action=<action> ….
func (e *Env) ok(action string, pairs ...any) {
	e.rec("ok", append([]any{"action", action}, pairs...)...)
}

// rec writes one record to stdout.
func (e *Env) rec(kind string, pairs ...any) { e.writeRec(e.Out, kind, pairs) }

// warn writes a warning record to stderr.
func (e *Env) warn(message string, pairs ...any) {
	e.writeRec(e.Err, "warning", append([]any{"message", message}, pairs...))
}

func (e *Env) writeRec(w io.Writer, kind string, pairs []any) {
	line := formatRec(e.JSON, kind, pairs)
	e.outMu.Lock()
	defer e.outMu.Unlock()
	io.WriteString(w, line)
}

// formatRec renders a record. pairs alternate key, value.
func formatRec(asJSON bool, kind string, pairs []any) string {
	var b bytes.Buffer
	if asJSON {
		b.WriteString(`{"kind":`)
		writeJSONString(&b, kind)
	} else {
		b.WriteString(kind)
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		key, _ := pairs[i].(string)
		v, ok := norm(pairs[i+1])
		if !ok || key == "" {
			continue
		}
		if asJSON {
			b.WriteByte(',')
			writeJSONString(&b, key)
			b.WriteByte(':')
			writeJSONValue(&b, v)
			continue
		}
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteByte('=')
		writeLogfmtValue(&b, v)
	}
	if asJSON {
		b.WriteByte('}')
	}
	b.WriteByte('\n')
	return b.String()
}

// norm turns a value into one of: string, float64, int64, bool, json.RawMessage, tail. ok is false when it is absent.
func norm(v any) (any, bool) {
	switch t := v.(type) {
	case nil:
		return nil, false
	case string:
		return t, t != ""
	case tail:
		return t, t != ""
	case str0:
		return string(t), true
	case jsonNull:
		return json.RawMessage("null"), true
	case bool:
		return t, true
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil, false
		}
		return math.Round(t*1000) / 1000, true
	case *float64:
		if t == nil {
			return nil, false
		}
		return norm(*t)
	case *int:
		if t == nil {
			return nil, false
		}
		return int64(*t), true
	case time.Duration:
		return math.Round(t.Seconds()*1000) / 1000, true
	case []string:
		return strings.Join(t, ","), len(t) > 0
	case json.RawMessage:
		var c bytes.Buffer
		if json.Compact(&c, t) != nil || c.Len() == 0 || c.String() == "null" {
			return nil, false
		}
		return json.RawMessage(c.Bytes()), true
	default:
		raw, err := json.Marshal(t)
		if err != nil || string(raw) == "null" {
			return nil, false
		}
		return json.RawMessage(raw), true
	}
}

func writeLogfmtValue(b *bytes.Buffer, v any) {
	switch t := v.(type) {
	case string:
		writeLogfmtString(b, t)
	case tail:
		b.WriteString(strings.ReplaceAll(string(t), "\n", `\n`))
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		b.WriteString(strconv.FormatFloat(t, 'f', -1, 64))
	case json.RawMessage:
		writeLogfmtString(b, string(t))
	}
}

func writeLogfmtString(b *bytes.Buffer, s string) {
	needs := s == ""
	for _, r := range s {
		if r == ' ' || r == '"' || r == '=' || r == '\\' || !unicode.IsPrint(r) {
			needs = true
			break
		}
	}
	if needs {
		b.WriteString(strconv.Quote(s))
	} else {
		b.WriteString(s)
	}
}

func writeJSONString(b *bytes.Buffer, s string) {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	b.Truncate(b.Len() - 1) // Encode's newline
}

func writeJSONValue(b *bytes.Buffer, v any) {
	switch t := v.(type) {
	case string:
		writeJSONString(b, t)
	case tail:
		if json.Valid([]byte(t)) {
			json.Compact(b, []byte(t))
		} else {
			writeJSONString(b, string(t))
		}
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		b.WriteString(strconv.FormatFloat(t, 'f', -1, 64))
	case json.RawMessage:
		b.Write(t)
	}
}

// flatten turns a JSON object into dotted key/value pairs (inAppLlama.mode=gpu), the syntax `tdbg load`/`profile set`
// take, sorted by key. Arrays stay JSON.
func flatten(prefix string, m map[string]any) []any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []any
	for _, k := range keys {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		switch v := m[k].(type) {
		case map[string]any:
			if len(v) == 0 {
				out = append(out, key, json.RawMessage(`{}`))
			}
			out = append(out, flatten(key, v)...)
		case string:
			out = append(out, key, str0(v))
		case nil:
			out = append(out, key, jsonNull{})
		default:
			out = append(out, key, v)
		}
	}
	return out
}

// clock is a wall-clock field value.
func clock(t time.Time) string { return t.Format("2006-01-02T15:04:05.000Z07:00") }
