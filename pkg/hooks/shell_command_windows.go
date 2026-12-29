//go:build windows

package hooks

import (
	"context"
	"os/exec"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/sysproc"
)

func newShellCommand(ctx context.Context, command string) *exec.Cmd {
	trimmed := strings.TrimSpace(command)
	cmd := exec.CommandContext(ctx, "cmd", "/C", trimmed)
	sysproc.HideConsole(cmd)
	return cmd
}
