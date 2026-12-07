//go:build !amd64 && !386

package probe

func cpuid(eax, ecx uint32) (uint32, uint32, uint32, uint32) {
	return 0, 0, 0, 0
}

const cpuidSupported = false
