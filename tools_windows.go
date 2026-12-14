//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

func hideConsoleWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

func findBashPath() string {
	candidates := []string{
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath("bash.exe"); err == nil {
		return p
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "bash"
}

func buildShellCommand(ctx context.Context, cmdStr string, cwd string) *exec.Cmd {
	bashPath := findBashPath()
	wrapped := wrapBashWithSandbox(cmdStr)
	cmd := exec.CommandContext(ctx, bashPath, "-c", wrapped)
	hideConsoleWindow(cmd)
	if cwd != "" {
		cmd.Dir = cwd
	}
	return cmd
}
