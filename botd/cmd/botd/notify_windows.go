//go:build windows

package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unicode/utf16"
)

// windowsPowerShell resolves powershell.exe explicitly: Task Scheduler and
// SSH logon sessions do not always carry System32 on PATH.
func windowsPowerShell() string {
	for _, p := range []string{
		`C:\Windows\System32\WindowsPowerShell1.0\powershell.exe`,
		`C:\Windows\SysWOW64\WindowsPowerShell1.0\powershell.exe`,
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "powershell.exe"
}

// notifyDesktop shows a Windows balloon notification through the tray icon API.
// A toast would be prettier, but an arbitrary AppID is not guaranteed to be
// registered, while Shell_NotifyIcon works from any session the user can see.
func notifyDesktop(title, message string) error {
	script := fmt.Sprintf(`Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$n = New-Object System.Windows.Forms.NotifyIcon
$n.Icon = [System.Drawing.SystemIcons]::Information
$n.Visible = $true
$n.ShowBalloonTip(10000, %s, %s, [System.Windows.Forms.ToolTipIcon]::Warning)
Start-Sleep -Milliseconds 11000
$n.Dispose()`, psQuote(title), psQuote(message))
	units := utf16.Encode([]rune(script))
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		raw[2*i] = byte(u)
		raw[2*i+1] = byte(u >> 8)
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	cmd := exec.Command(windowsPowerShell(), "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", enc)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	_ = out
	return nil
}

// psQuote quotes s as a PowerShell single-quoted literal.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
