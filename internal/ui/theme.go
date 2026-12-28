package ui

import (
	"image/color"

	"gioui.org/text"
	"gioui.org/widget/material"

	"github.com/tech-house-blr/iomux/internal/assets"
)

// Palette defines a pure neutral black dark theme (zero blue tint).
var Palette = struct {
	Canvas       color.NRGBA
	Surface      color.NRGBA
	SurfaceHover color.NRGBA
	Border       color.NRGBA
	BorderStrong color.NRGBA
	Divider      color.NRGBA

	TextPrimary color.NRGBA
	TextBody    color.NRGBA
	TextMuted   color.NRGBA
	TextDim     color.NRGBA

	StatusGreen   color.NRGBA
	StatusAmber   color.NRGBA
	StatusRed     color.NRGBA
	StatusNeutral color.NRGBA
}{
	Canvas:       rgb(0x0A, 0x0A, 0x0A),
	Surface:      rgb(0x14, 0x14, 0x14),
	SurfaceHover: rgb(0x1E, 0x1E, 0x1E),
	Border:       rgb(0x26, 0x26, 0x26),
	BorderStrong: rgb(0x3D, 0x3D, 0x3D),
	Divider:      rgb(0x22, 0x22, 0x22),

	TextPrimary: rgb(0xFA, 0xFA, 0xFA),
	TextBody:    rgb(0xD4, 0xD4, 0xD4),
	TextMuted:   rgb(0x8E, 0x8E, 0x8E),
	TextDim:     rgb(0x66, 0x66, 0x66),

	StatusGreen:   rgb(0x22, 0xC5, 0x5E),
	StatusAmber:   rgb(0xEA, 0xB3, 0x08),
	StatusRed:     rgb(0xEF, 0x44, 0x44),
	StatusNeutral: rgb(0xA3, 0xA3, 0xA3),
}

func rgb(r, g, b uint8) color.NRGBA {
	return color.NRGBA{R: r, G: g, B: b, A: 0xFF}
}

func withAlpha(c color.NRGBA, a uint8) color.NRGBA {
	c.A = a
	return c
}

func newDarkTheme() *material.Theme {
	th := material.NewTheme()
	th.Face = assets.PrimaryTypeface
	th.Shaper = text.NewShaper(text.WithCollection(assets.FontCollection()))
	th.Palette = material.Palette{
		Bg:         Palette.Canvas,
		Fg:         Palette.TextPrimary,
		ContrastBg: Palette.TextPrimary,
		ContrastFg: Palette.Canvas,
	}
	return th
}

func statusColor(level string) color.NRGBA {
	s := level
	switch s {
	case "ok", "none", "Ready", "Eligible", "Running", "Enabled", "Active", "Active (Default)", "Default (No Boot Flags)", "Standby (IOMMU Ready)", "Running (/dev/kvm)", "Running (Libvirt)", "Ready (/dev/kvm)", "Ready (Libvirt)", "Supported", "Supported (Advanced Optimus)", "Hybrid Mode (iGPU Panel)", "Hybrid Mode":
		return Palette.StatusGreen
	case "warn", "warning", "Needs Hyper-V", "Needs Hyper V", "Needs WSL 2", "Needs IOMMU", "Shared Group", "Single-GPU Host", "Single GPU Host", "Check Drivers", "Check Driver", "Limited", "Primary GPU Warning", "Likely Ready", "Modules Unloaded", "Discrete Mode (dGPU Panel)", "Discrete Mode (dGPU Only)", "Configured (Reboot Required)", "Disabled (Reboot Required)", "Default Mode (Reboot Required)", "Inactive":
		return Palette.StatusAmber
	case "error", "conflict", "Unsupported", "Blocked", "VT-x Conflict", "Hardware Conflict", "Driver Conflict":
		return Palette.StatusRed
	default:
		if len(s) >= 5 && s[:5] == "Group" {
			if len(s) >= 8 && containsSub(s, "Isolated") {
				return Palette.StatusGreen
			}
			return Palette.StatusAmber
		}
		return Palette.StatusNeutral
	}
}

func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
