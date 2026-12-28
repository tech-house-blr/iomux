//go:build linux

package probe

import "testing"

func TestCollectVFIOIDs(t *testing.T) {
	got := map[string]bool{}
	collectVFIOIDs("# comment options vfio-pci ids=dead:beef\noptions vfio-pci ids=10DE:28E0,10de:22be\nquiet vfio-pci.ids=1002:744c\n", got)
	for _, want := range []string{"10de:28e0", "10de:22be", "1002:744c"} {
		if !got[want] {
			t.Fatalf("expected %s to be collected, got %v", want, got)
		}
	}
	if got["dead:beef"] {
		t.Fatalf("commented line must be ignored: %v", got)
	}
}

func TestIsLikelyDiscreteGPU(t *testing.T) {
	if isLikelyDiscreteGPU("intel", "Intel Arc Graphics", 0) {
		t.Fatalf("Intel Core Ultra integrated Arc Graphics must not be classified as discrete")
	}
	if isLikelyDiscreteGPU("intel", "Intel Arc 140V GPU", 0) {
		t.Fatalf("Intel Lunar Lake Arc 140V iGPU must not be classified as discrete")
	}
	if !isLikelyDiscreteGPU("intel", "Intel Arc A770 Graphics", 16*1024*1024*1024) {
		t.Fatalf("Intel Arc A770 must be classified as discrete")
	}
	if isLikelyDiscreteGPU("amd", "AMD Radeon 780M Graphics", 4*1024*1024*1024) {
		t.Fatalf("AMD Radeon 780M APU with 4 GB UMA VRAM must not be classified as discrete")
	}
	if !isLikelyDiscreteGPU("amd", "AMD Radeon RX 7900 XT", 20*1024*1024*1024) {
		t.Fatalf("AMD Radeon RX 7900 XT must be classified as discrete")
	}
}
