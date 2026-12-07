//go:build amd64

package probe

func cpuid(eax, ecx uint32) (reax, rebx, recx, redx uint32)

const cpuidSupported = true
