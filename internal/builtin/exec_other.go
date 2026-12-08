//go:build !unix

package builtin

import (
	"context"
	osexec "os/exec"
)

func runCommandWithProcessGroup(ctx context.Context, cmd *osexec.Cmd) error {
	return cmd.Run()
}
