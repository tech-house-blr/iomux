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
	if !strings.Contains(disablePrev, "remove explicit IOMMU boot flags") || !strings.Contains(disablePrev, "/etc/default/grub") {
		t.Fatalf("unexpected AMD disable preview: %q", disablePrev)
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

func TestTransformGrubConfigDualVariables(t *testing.T) {
	// 1. Fedora/RHEL style: only GRUB_CMDLINE_LINUX exists
	fedora := "GRUB_TIMEOUT=5\nGRUB_CMDLINE_LINUX=\"rhgb quiet\"\n"
	en := transformGrubConfig(fedora, func(raw string) string {
		return updateCmdlineTokens(raw, "GenuineIntel", true)
	})
	if !strings.Contains(en, `GRUB_CMDLINE_LINUX="rhgb quiet intel_iommu=on iommu=pt"`) || strings.Contains(en, "GRUB_CMDLINE_LINUX_DEFAULT") {
		t.Fatalf("unexpected Fedora GRUB enable output:\n%s", en)
	}
	dis := transformGrubConfig(en, func(raw string) string {
		return updateCmdlineTokens(raw, "GenuineIntel", false)
	})
	if !strings.Contains(dis, `GRUB_CMDLINE_LINUX="rhgb quiet"`) {
		t.Fatalf("unexpected Fedora GRUB disable output:\n%s", dis)
	}

	// 2. Dual variables where IOMMU flag was placed in GRUB_CMDLINE_LINUX: removal clears both
	dual := "GRUB_CMDLINE_LINUX_DEFAULT=\"quiet splash\"\nGRUB_CMDLINE_LINUX=\"intel_iommu=on iommu=pt\"\n"
	dualRemoved := transformGrubConfig(dual, func(raw string) string {
		return updateCmdlineTokens(raw, "GenuineIntel", false)
	})
	if strings.Contains(dualRemoved, "intel_iommu") || strings.Contains(dualRemoved, "iommu=pt") {
		t.Fatalf("expected IOMMU flags stripped from both GRUB variables:\n%s", dualRemoved)
	}

	// 3. Dual variables where vfio-pci.ids already lives in GRUB_CMDLINE_LINUX: adding second GPU preserves existing IDs
	dualVFIO := "GRUB_CMDLINE_LINUX_DEFAULT=\"quiet\"\nGRUB_CMDLINE_LINUX=\"rhgb vfio-pci.ids=1002:744c\"\n"
	dualVFIOAdded := transformGrubConfig(dualVFIO, func(raw string) string {
		line, _ := updateVFIOIDsInCmdline(raw, []string{"10de:28e0", "10de:22be"}, true)
		return line
	})
	if !strings.Contains(dualVFIOAdded, "vfio-pci.ids=1002:744c,10de:28e0,10de:22be") {
		t.Fatalf("expected existing GRUB_CMDLINE_LINUX VFIO IDs preserved:\n%s", dualVFIOAdded)
	}
}

func TestTransformLimineConfigWhitespaceAndSingleQuotes(t *testing.T) {
	spaced := "ESP_PATH=\"/boot\"\nKERNEL_CMDLINE[default] += \"quiet splash\"\n"
	got := transformLimineConfig(spaced, "ignored-proc-cmdline", func(raw string) string {
		return updateCmdlineTokens(raw, "AuthenticAMD", true)
	})
	if strings.Count(got, "KERNEL_CMDLINE") != 1 || !strings.Contains(got, `KERNEL_CMDLINE[default] += "quiet splash amd_iommu=on iommu=pt"`) {
		t.Fatalf("expected in-place Limine update with spaces around +=:\n%s", got)
	}

	singleQ := "KERNEL_CMDLINE['default'] = 'quiet'\n"
	gotSQ := transformLimineConfig(singleQ, "ignored", func(raw string) string {
		return updateCmdlineTokens(raw, "GenuineIntel", true)
	})
	if strings.Count(gotSQ, "KERNEL_CMDLINE") != 1 || !strings.Contains(gotSQ, "KERNEL_CMDLINE['default'] = 'quiet intel_iommu=on iommu=pt'") {
		t.Fatalf("expected in-place single-quoted Limine update:\n%s", gotSQ)
	}
}

func TestGrub2MkconfigArgsBLS(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantBLS bool
	}{
		{name: "unquoted true", content: "GRUB_TIMEOUT=5\nGRUB_ENABLE_BLSCFG=true\n", wantBLS: true},
		{name: "double quoted true", content: "GRUB_ENABLE_BLSCFG=\"true\"\n", wantBLS: true},
		{name: "single quoted true", content: "GRUB_ENABLE_BLSCFG='TRUE'\n", wantBLS: true},
		{name: "commented out", content: "# GRUB_ENABLE_BLSCFG=true\nGRUB_TIMEOUT=5\n", wantBLS: false},
		{name: "explicit false", content: "GRUB_ENABLE_BLSCFG=false\n", wantBLS: false},
		{name: "last assignment wins", content: "GRUB_ENABLE_BLSCFG=true\nGRUB_ENABLE_BLSCFG=false\n", wantBLS: false},
		{name: "empty", content: "", wantBLS: false},
	}
	for _, tc := range cases {
		args := grub2MkconfigArgs(tc.content)
		got := strings.Join(args, " ")
		hasBLS := strings.Contains(got, "--update-bls-cmdline")
		if hasBLS != tc.wantBLS {
			t.Fatalf("%s: grub2MkconfigArgs=%q, wantBLS=%v", tc.name, got, tc.wantBLS)
		}
	}
}
