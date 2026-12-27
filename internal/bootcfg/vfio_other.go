//go:build !linux

package bootcfg

import (
	"context"
	"fmt"
)

// PreviewVFIOBootSwitch is only supported on Linux VFIO hosts.
func PreviewVFIOBootSwitch(_, _, gpuBDF string, _ bool) (string, error) {
	return "", fmt.Errorf("VFIO driver switching for %s is only supported on Linux", gpuBDF)
}

// SwitchGPUDriver is only supported on Linux VFIO hosts.
func SwitchGPUDriver(_ context.Context, _, _, gpuBDF string, _ bool) (string, error) {
	return "", fmt.Errorf("VFIO driver switching for %s is only supported on Linux", gpuBDF)
}
