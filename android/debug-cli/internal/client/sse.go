package client

import (
	"bufio"
	"io"
	"strings"
)

// SSEMessage is one dispatched server-sent event, as web/src/lib/sse.ts readSseStream yields it.
type SSEMessage struct {
	Event string
	Data  string
	ID    string
	HasID bool
}

// SSEReader reads a text/event-stream body with readSseStream's rules: LF or CRLF lines, `data:` lines joined with
// "\n", one leading space stripped from a value, comments (`:`) skipped, a message dispatched on a blank line only if
// it had data, and an incomplete trailing block discarded. OnComment, when set, sees each comment line (keep-alives),
// which the web reader drops; the CLI shows them in --events mode.
type SSEReader struct {
	r         *bufio.Reader
	OnComment func(string)
}

// NewSSEReader wraps body.
func NewSSEReader(body io.Reader) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(body, 64*1024)}
}

// Next returns the next message, or io.EOF when the stream ended (a partial block at the end is dropped).
func (s *SSEReader) Next() (SSEMessage, error) {
	var msg SSEMessage
	hasData := false
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			// A line without its newline at EOF is part of an incomplete block: discarded, per the spec.
			if err == io.EOF {
				return SSEMessage{}, io.EOF
			}
			return SSEMessage{}, err
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			if hasData {
				return msg, nil
			}
			msg = SSEMessage{}
			continue
		}
		if strings.HasPrefix(line, ":") {
			if s.OnComment != nil {
				s.OnComment(line[1:])
			}
			continue
		}
		field, value := line, ""
		if i := strings.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "event":
			msg.Event = value
		case "data":
			if hasData {
				msg.Data += "\n" + value
			} else {
				msg.Data = value
				hasData = true
			}
		case "id":
			msg.ID = value
			msg.HasID = true
		}
	}
}
