//go:build !windows

package main

import (
	"context"
	"os/exec"
)

func hideConsoleWindow(cmd *exec.Cmd) {}

func buildShellCommand(ctx context.Context, cmdStr string, cwd string) *exec.Cmd {
	wrapped := wrapBashWithSandbox(cmdStr)
	cmd := exec.CommandContext(ctx, "bash", "-c", wrapped)
	if cwd != "" {
		cmd.Dir = cwd
	}
	return cmd
}
