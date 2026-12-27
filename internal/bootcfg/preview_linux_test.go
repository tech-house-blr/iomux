//go:build linux

package bootcfg

import (
	"strings"
	"testing"
)

func TestPreviewIOMMU(t *testing.T) {
	prev, err := PreviewIOMMU("Limine", "/etc/default/limine", "GenuineIntel", true)
	if err != nil {
		t.Fatalf("PreviewIOMMU enable error: %v", err)
	}
	if !strings.Contains(prev, "intel_iommu=on iommu=pt") || !strings.Contains(prev, "/etc/default/limine") {
		t.Fatalf("unexpected enable preview: %q", prev)
	}

	disablePrev, err := PreviewIOMMU("GRUB", "/etc/default/grub", "AuthenticAMD", false)
	if err != nil {
		t.Fatalf("PreviewIOMMU disable error: %v", err)
	}
	if !strings.Contains(disablePrev, "remove IOMMU flags") || !strings.Contains(disablePrev, "/etc/default/grub") {
		t.Fatalf("unexpected disable preview: %q", disablePrev)
	}

	if _, err := PreviewIOMMU("UnknownLoader", "", "GenuineIntel", true); err == nil {
		t.Fatalf("expected error for unsupported boot manager")
	}
}

func TestUpdateVFIOIDsInCmdline(t *testing.T) {
	added, ids := updateVFIOIDsInCmdline("quiet intel_iommu=on vfio-pci.ids=1002:744c", []string{"10de:28e0", "10de:22be"}, true)
	if len(ids) != 3 || !strings.Contains(added, "vfio-pci.ids=1002:744c,10de:28e0,10de:22be") {
		t.Fatalf("unexpected add result: line=%q ids=%v", added, ids)
	}

	removed, ids := updateVFIOIDsInCmdline(added, []string{"10de:28e0", "10de:22be"}, false)
	if len(ids) != 1 || !strings.Contains(removed, "vfio-pci.ids=1002:744c") || strings.Contains(removed, "10de:28e0") {
		t.Fatalf("unexpected partial remove result: line=%q ids=%v", removed, ids)
	}

	cleared, ids := updateVFIOIDsInCmdline(removed, []string{"1002:744c"}, false)
	if len(ids) != 0 || strings.Contains(cleared, "vfio-pci.ids=") {
		t.Fatalf("unexpected full clear result: line=%q ids=%v", cleared, ids)
	}
}
