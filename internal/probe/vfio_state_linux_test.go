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
