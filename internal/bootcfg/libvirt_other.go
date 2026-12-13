//go:build !linux

package bootcfg

import (
	"context"
	"fmt"
)

// AttachPCIGPUToVM is only supported on Linux KVM / Libvirt hosts.
func AttachPCIGPUToVM(_ context.Context, _, vmName, gpuBDF string) (string, error) {
	return "", fmt.Errorf("Libvirt PCIe passthrough for %s -> %s is only supported on Linux", gpuBDF, vmName)
}

// DetachPCIGPUFromVM is only supported on Linux KVM / Libvirt hosts.
func DetachPCIGPUFromVM(_ context.Context, _, vmName, gpuBDF string, _ bool) (string, error) {
	return "", fmt.Errorf("Libvirt PCIe passthrough detach for %s from %s is only supported on Linux", gpuBDF, vmName)
}
