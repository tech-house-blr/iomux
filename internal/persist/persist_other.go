//go:build !linux

package persist

import (
	"context"
	"fmt"
)

// Probe reports that system persistence controls are currently Linux-only.
func Probe(_ context.Context) Status {
	return Status{Supported: false}
}

// InstallAppMenu is currently supported on Linux only.
func InstallAppMenu(_ context.Context, _ []byte) (string, error) {
	return "", fmt.Errorf("application menu installation is currently supported on Linux only")
}

// RemoveAppMenu is currently supported on Linux only.
func RemoveAppMenu(_ context.Context) (string, error) {
	return "", fmt.Errorf("application menu removal is currently supported on Linux only")
}

// SetAutostart is currently supported on Linux only.
func SetAutostart(_ context.Context, _ bool, _ []byte) (string, error) {
	return "", fmt.Errorf("boot/login autostart is currently supported on Linux only")
}
