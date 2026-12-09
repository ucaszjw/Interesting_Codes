//go:build windows

package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// healNapCat tries to bring NapCat back after the health check noticed the bot
// is mute. Two failure modes matter: the container stopped while Docker is up,
// or the whole Docker Desktop engine is gone (typical after a WSL update). In
// the second case starting Docker Desktop is the only fix; the container's
// restart policy then revives NapCat on its own.
func (b *bot) healNapCat() {
	name := b.cfg.Health.NapCatContainer
	if name == "" {
		name = "napcat"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput()
	if err == nil {
		slog.Info("botd: napcat start requested", "container", name, "output", strings.TrimSpace(string(out)))
		return
	}
	slog.Warn("botd: napcat start failed", "container", name, "error", err, "output", strings.TrimSpace(string(out)))

	exe := b.cfg.Health.DockerDesktop
	if exe == "" {
		slog.Warn("botd: no docker_desktop_path configured, cannot launch Docker Desktop")
		return
	}
	cmdExe := `C:\Windows\System32\cmd.exe`
	if _, statErr := os.Stat(cmdExe); statErr != nil {
		cmdExe = "cmd"
	}
	cmd := exec.Command(cmdExe, "/C", "start", "", exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		slog.Warn("botd: docker desktop launch failed", "exe", exe, "error", err)
		return
	}
	slog.Info("botd: docker desktop launch requested", "exe", exe)
}
