package probe

import (
	"context"
	"fmt"
	"strings"

	"github.com/tech-house-blr/iomux/internal/model"
)

// Run executes the active OS platform probe and returns a complete SystemReport.
func Run(ctx context.Context) (*model.SystemReport, error) {
	return probePlatform(ctx)
}

func classifyGPUVendor(venID, name, provider string) (string, string) {
	// Always trust hardware PCI Vendor IDs first to avoid substring collisions
	// (e.g., "Intel Corporation" containing "ati").
	switch strings.ToUpper(venID) {
	case "10DE":
		return "NVIDIA", "nvidia"
	case "1002", "1022":
		return "AMD", "amd"
	case "8086":
		return "Intel", "intel"
	}

	combined := strings.ToLower(name + " " + provider)
	switch {
	case strings.Contains(combined, "nvidia") || strings.Contains(combined, "geforce") || strings.Contains(combined, "quadro") || strings.Contains(combined, "rtx"):
		return "NVIDIA", "nvidia"
	case strings.Contains(combined, "intel"):
		return "Intel", "intel"
	case strings.Contains(combined, "amd") || strings.Contains(combined, "radeon") || strings.Contains(combined, "advanced micro devices"):
		return "AMD", "amd"
	case strings.Contains(combined, "microsoft"):
		return "Microsoft", "generic"
	default:
		return "Virtual / Other", "generic"
	}
}

func isLikelyDiscreteGPU(vendorKey, name string, vram uint64) bool {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "microsoft basic") || strings.Contains(lower, "virtual") || strings.Contains(lower, "parsec") || strings.Contains(lower, "idd") || strings.Contains(lower, "virtio") || strings.Contains(lower, "qxl") || strings.Contains(lower, "bochs") {
		return false
	}
	if vendorKey == "nvidia" {
		return true
	}
	if vendorKey == "intel" {
		// Intel Core Ultra integrated GPUs are named "Intel Arc Graphics" or "Intel Arc 140V".
		// Only match dedicated Arc A/B/Pro series and DG1/DG2/Battlemage/Alchemist dGPUs.
		return strings.Contains(lower, "arc a") ||
			strings.Contains(lower, "arc b") ||
			strings.Contains(lower, "arc pro") ||
			strings.Contains(lower, "dg1") ||
			strings.Contains(lower, "dg2") ||
			strings.Contains(lower, "battlemage") ||
			strings.Contains(lower, "alchemist")
	}
	if vendorKey == "amd" {
		// Modern AMD Ryzen APUs (780M/890M/Strix/Phoenix/etc.) often have 4-8 GB BIOS UMA VRAM.
		for _, apu := range []string{
			"integrated", "780m", "890m", "880m", "760m", "740m", "680m", "660m",
			"vega", "raphael", "phoenix", "rembrandt", "cezanne", "renoir", "strix", "hawk point", "granite ridge",
		} {
			if strings.Contains(lower, apu) {
				return false
			}
		}
		if strings.Contains(lower, "rx ") || strings.Contains(lower, "pro ") || strings.Contains(lower, " xt") || strings.Contains(lower, "radeon vii") || vram >= 3*1024*1024*1024 {
			return true
		}
		return false
	}
	return vram >= 2*1024*1024*1024
}

func formatVRAM(b uint64) string {
	if b == 0 {
		return "Shared Memory"
	}
	const gb = 1024 * 1024 * 1024
	const mb = 1024 * 1024
	if b >= gb {
		val := float64(b) / float64(gb)
		if val >= 9.95 || val == float64(uint64(val)) {
			return fmt.Sprintf("%.0f GB", val)
		}
		return fmt.Sprintf("%.1f GB", val)
	}
	return fmt.Sprintf("%d MB", b/mb)
}
