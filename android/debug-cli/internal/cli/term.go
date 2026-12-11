package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
)

// isTTY reports whether w is a terminal.
func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func sizeOf(w io.Writer) (rows, cols int) {
	f, ok := w.(*os.File)
	if !ok {
		return 0, 0
	}
	rows, cols = termSize(f)
	if rows == 0 {
		rows, _ = strconv.Atoi(os.Getenv("LINES"))
		cols, _ = strconv.Atoi(os.Getenv("COLUMNS"))
	}
	return rows, cols
}

// statusBar keeps one status line pinned to the terminal's last row while text streams above it: the rows above are
// a scroll region (DECSTBM), and the status row is redrawn in place. Every write goes through it, so text and status
// never interleave.
type statusBar struct {
	mu     sync.Mutex
	w      io.Writer
	rows   int
	cols   int
	active bool
}

func newStatusBar(w io.Writer) *statusBar {
	b := &statusBar{w: w}
	rows, cols := sizeOf(w)
	if !isTTY(w) || rows < 4 {
		return b
	}
	b.rows, b.cols, b.active = rows, cols, true
	// Make room for the status row, keep the cursor where text continues, and confine scrolling above the last row.
	fmt.Fprintf(w, "\n\x1b[1A\x1b7\x1b[1;%dr\x1b8", rows-1)
	return b
}

// Text writes streamed text.
func (b *statusBar) Text(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	io.WriteString(b.w, s)
}

// Status redraws the status row (or, inactive, does nothing).
func (b *statusBar) Status(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.active {
		return
	}
	if rows, cols := sizeOf(b.w); rows >= 4 && (rows != b.rows || cols != b.cols) {
		b.rows, b.cols = rows, cols
		fmt.Fprintf(b.w, "\x1b7\x1b[1;%dr\x1b8", rows-1)
	}
	r := []rune(line)
	if b.cols > 1 && len(r) > b.cols-1 {
		r = append(r[:b.cols-2], '…')
	}
	fmt.Fprintf(b.w, "\x1b7\x1b[%d;1H\x1b[2K\x1b[7m%s\x1b[0m\x1b8", b.rows, string(r))
}

// Close clears the status row and gives the whole screen back.
func (b *statusBar) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.active {
		return
	}
	b.active = false
	fmt.Fprintf(b.w, "\x1b7\x1b[%d;1H\x1b[2K\x1b[r\x1b8", b.rows)
}

// isRegularFile reports whether w is a file on disk (a redirect to a log), not a terminal or a pipe.
func isRegularFile(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode().IsRegular()
}
