// Command tdbg is a terminal debugger for the TurboLLM Android app. It runs on the phone and drives the installed
// app's own daemon with the requests the app's UI sends; see internal/cli.
package main

import (
	"os"

	"turbollm.dev/tdbg/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
