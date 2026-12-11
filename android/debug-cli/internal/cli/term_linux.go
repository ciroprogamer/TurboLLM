//go:build linux || android

package cli

import (
	"os"
	"syscall"
	"unsafe"
)

// termSize is the terminal's rows and columns, 0 when stdout is not a terminal.
func termSize(f *os.File) (rows, cols int) {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if errno != 0 {
		return 0, 0
	}
	return int(ws.Row), int(ws.Col)
}
