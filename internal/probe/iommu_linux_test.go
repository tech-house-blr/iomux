//go:build linux

package probe

import "testing"

func TestClassifyKernelIOMMUStatus(t *testing.T) {
	tests := []struct {
		name            string
		isRunning       bool
		active          bool
		configured      bool
		disabled        bool
		activeByDefault bool
		runtimeFlags    string
		want            string
	}{
		{
			name:            "AMD default active on running kernel without boot flags",
			isRunning:       true,
			active:          true,
			configured:      false,
			disabled:        false,
			activeByDefault: true,
			runtimeFlags:    "",
			want:            "Active (Default)",
		},
		{
			name:            "AMD default active on non-running LTS kernel without boot flags",
			isRunning:       false,
			active:          false,
			configured:      false,
			disabled:        false,
			activeByDefault: true,
			runtimeFlags:    "",
			want:            "Default (No Boot Flags)",
		},
		{
			name:            "explicit iommu=off on non-running LTS kernel even when host defaults on",
			isRunning:       false,
			active:          false,
			configured:      false,
			disabled:        true,
			activeByDefault: true,
			runtimeFlags:    "",
			want:            "Disabled",
		},
		{
			name:            "explicit iommu=off staged while IOMMU still active at runtime",
			isRunning:       true,
			active:          true,
			configured:      false,
			disabled:        true,
			activeByDefault: true,
			runtimeFlags:    "",
			want:            "Disabled (Reboot Required)",
		},
		{
			name:            "explicit flags active on running kernel",
			isRunning:       true,
			active:          true,
			configured:      true,
			disabled:        false,
			activeByDefault: false,
			runtimeFlags:    "intel_iommu=on iommu=pt",
			want:            "Active",
		},
		{
			name:            "explicit flags configured on non-running LTS kernel",
			isRunning:       false,
			active:          false,
			configured:      true,
			disabled:        false,
			activeByDefault: false,
			runtimeFlags:    "intel_iommu=on iommu=pt",
			want:            "Enabled",
		},
		{
			name:            "flags removed after booting with explicit flags on non-default-on Intel host",
			isRunning:       true,
			active:          true,
			configured:      false,
			disabled:        false,
			activeByDefault: false,
			runtimeFlags:    "intel_iommu=on iommu=pt",
			want:            "Disabled (Reboot Required)",
		},
		{
			name:            "flags removed after booting with explicit flags on AMD default-on host",
			isRunning:       true,
			active:          true,
			configured:      false,
			disabled:        false,
			activeByDefault: true,
			runtimeFlags:    "amd_iommu=on iommu=pt",
			want:            "Default Mode (Reboot Required)",
		},
		{
			name:            "IOMMU inactive with no boot flags",
			isRunning:       true,
			active:          false,
			configured:      false,
			disabled:        false,
			activeByDefault: false,
			runtimeFlags:    "",
			want:            "Disabled",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyKernelIOMMUStatus(tc.isRunning, tc.active, tc.configured, tc.disabled, tc.activeByDefault, tc.runtimeFlags)
			if got != tc.want {
				t.Fatalf("classifyKernelIOMMUStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHasIOMMUExplicitlyDisabled(t *testing.T) {
	if !hasIOMMUExplicitlyDisabled("quiet amd_iommu=off splash") {
		t.Fatalf("expected amd_iommu=off to be detected")
	}
	if !hasIOMMUExplicitlyDisabled("iommu=off") {
		t.Fatalf("expected iommu=off to be detected")
	}
	if hasIOMMUExplicitlyDisabled("quiet intel_iommu=on iommu=pt") {
		t.Fatalf("unexpectedly marked enabled cmdline as disabled")
	}
}
