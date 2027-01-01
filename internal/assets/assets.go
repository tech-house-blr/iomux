package assets

import (
	"bytes"
	"embed"
	"image"
	_ "image/png"
	"sync"

	"gioui.org/op/paint"
)

//go:embed img/*.png
var embeddedFS embed.FS

// IconKey identifies an embedded PNG logo or icon asset.
type IconKey string

const (
	IconAppLogo    IconKey = "app_logo.png"
	IconHyperV     IconKey = "hv_hyperv.png"
	IconVBS        IconKey = "hv_vbs.png"
	IconWSL        IconKey = "hv_wsl.png"
	IconVirtMgr    IconKey = "hv_virtmgr.png"
	IconBareMetal  IconKey = "hv_baremetal.png"
	IconVMware     IconKey = "hv_vmware.png"
	IconVirtualBox IconKey = "hv_vbox.png"
	IconAndroid    IconKey = "hv_android.png"
	IconGPUNVIDIA  IconKey = "gpu_nvidia.png"
	IconGPUAMD     IconKey = "gpu_amd.png"
	IconGPUIntel   IconKey = "gpu_intel.png"
	IconDMA        IconKey = "feat_dma.png"
	IconUEFI       IconKey = "feat_uefi.png"
)

var (
	cacheMu sync.Mutex
	cache   = map[IconKey]paint.ImageOp{}
)

// ImageOp decodes (once) and returns a cached Gio paint.ImageOp for an embedded icon.
func ImageOp(key IconKey) (paint.ImageOp, bool) {
	cacheMu.Lock()
	defer cacheMu.Unlock()

	if op, ok := cache[key]; ok {
		return op, true
	}

	raw, err := embeddedFS.ReadFile("img/" + string(key))
	if err != nil {
		return paint.ImageOp{}, false
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return paint.ImageOp{}, false
	}

	op := paint.NewImageOp(img)
	cache[key] = op
	return op, true
}

// IconForHypervisor returns the product logo key for a hypervisor or controller ID.
func IconForHypervisor(id string) IconKey {
	switch id {
	case "hyperv":
		return IconHyperV
	case "vbs":
		return IconVBS
	case "wsl2", "kvm", "linux":
		return IconWSL
	case "virtmgr":
		return IconVirtMgr
	case "vmware":
		return IconVMware
	case "vbox":
		return IconVirtualBox
	case "emulator":
		return IconAndroid
	case "baremetal":
		return IconBareMetal
	default:
		return IconAppLogo
	}
}

// AppIconPNG returns the raw embedded PNG bytes of the IOMux application logo
// for installing into desktop icon themes (e.g. ~/.local/share/icons/hicolor).
func AppIconPNG() []byte {
	raw, err := embeddedFS.ReadFile("img/" + string(IconAppLogo))
	if err != nil {
		return nil
	}
	return raw
}

// IconForGPUVendor returns the official vendor logo key for a host GPU.
func IconForGPUVendor(vendorKey string) IconKey {
	switch vendorKey {
	case "nvidia":
		return IconGPUNVIDIA
	case "amd":
		return IconGPUAMD
	case "intel":
		return IconGPUIntel
	default:
		return IconAppLogo
	}
}
