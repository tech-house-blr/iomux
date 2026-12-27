//go:build !linux

package bootcfg

import (
	"context"
	"errors"
	"fmt"
)

// ErrAuthCancelled is returned when an elevation prompt is cancelled.
var ErrAuthCancelled = errors.New("authentication cancelled")

// PreviewIOMMU is only supported on Linux bootloaders.
func PreviewIOMMU(bootManager, _, _ string, _ bool) (string, error) {
	return "", fmt.Errorf("bootloader IOMMU modification is only supported on Linux (detected: %s)", bootManager)
}

// ApplyIOMMU is only supported on Linux bootloaders.
func ApplyIOMMU(_ context.Context, bootManager, _, _ string, _ bool) (string, error) {
	return "", fmt.Errorf("bootloader IOMMU modification is only supported on Linux (detected: %s)", bootManager)
}
