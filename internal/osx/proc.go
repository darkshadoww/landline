package osx

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// Command builds a child process that dies completely when its context ends. The child gets its own process
// group, and cancel kills the whole group. Without this a timeout kills only the wrapper (a shell, a CLI
// launcher) and its children keep running.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// Quick runs a short helper command with a timeout and returns its combined output.
func Quick(timeout time.Duration, stdin string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := Command(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = stringsReader(stdin)
	}
	return cmd.CombinedOutput()
}

// QuickEnv is Quick with an explicit environment.
func QuickEnv(timeout time.Duration, env []string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := Command(ctx, name, args...)
	cmd.Env = env
	return cmd.CombinedOutput()
}
