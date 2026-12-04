package installer

import (
	"bytes"
	"context"
	"os/exec"
)

// Executor runs host commands for the installer. The production
// implementation shells out; tests inject a fake that records calls and
// returns scripted results, so no test ever runs apt, dpkg or systemctl.
type Executor interface {
	// Run executes name with args and returns stdout, stderr and the exit
	// error (nil on exit 0). No shell is involved: the command is executed
	// directly, so no argument is ever interpreted by a shell.
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// RealExecutor executes commands on the host.
type RealExecutor struct{}

func (RealExecutor) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

// Command is one recorded executor call (for tests and the journal).
type Command struct {
	Name string
	Args []string
}
