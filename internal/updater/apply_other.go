//go:build !linux && !windows

package updater

import (
	"context"
	"fmt"
	"os/exec"
)

// Apply is supported on Linux and Windows.
func Apply(_ context.Context, _ CheckResult) (string, error) {
	return "", fmt.Errorf("self update is not supported on this operating system")
}

// Restart is supported on Linux and Windows.
func Restart(_ string) error {
	return fmt.Errorf("restart is not supported on this operating system")
}

// ApplyAndRestart is supported on Linux and Windows.
func ApplyAndRestart(_ context.Context, _ CheckResult) error {
	return fmt.Errorf("self update is not supported on this operating system")
}

func relaunchBinary(_ string) error {
	return fmt.Errorf("relaunch is not supported on this operating system")
}

func configureHiddenCmd(_ *exec.Cmd) {}
