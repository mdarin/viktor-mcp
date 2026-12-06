//go:build !windows

package main

import (
	"fmt"
	"os"
)

// runService is Windows-only; on other platforms use `syncd` (launchd /
// systemd supervise the process themselves).
func runService(args []string) {
	fmt.Fprintln(os.Stderr, "the service subcommand is Windows-only; use 'syncd'")
	os.Exit(2)
}
