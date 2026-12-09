//go:build darwin

package main

import (
	"fmt"
	"os/exec"
)

// notifyDesktop shows a macOS notification banner. Callers log the message too,
// so a missing osascript must not break the health loop.
func notifyDesktop(title, message string) error {
	script := fmt.Sprintf("display notification %q with title %q", message, title)
	return exec.Command("osascript", "-e", script).Run()
}
