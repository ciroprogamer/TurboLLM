//go:build !linux && !android

package cli

import "os"

func termSize(f *os.File) (rows, cols int) { return 0, 0 }
