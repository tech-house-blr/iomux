package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gioui.org/app"
	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/tech-house-blr/iomux/internal/assets"
	"github.com/tech-house-blr/iomux/internal/bootcfg"
	"github.com/tech-house-blr/iomux/internal/model"
	"github.com/tech-house-blr/iomux/internal/persist"
	"github.com/tech-house-blr/iomux/internal/probe"
	"github.com/tech-house-blr/iomux/internal/updater"
	"github.com/tech-house-blr/iomux/internal/version"
)

type activeTab int

const (
	tabOverview activeTab = iota
	tabGPUs
	tabIOMMU
	tabVMs
	tabSettings
)

// App owns the native Gio window state and live audit report.
type App struct {
	window *app.Window
	theme  *material.Theme

	mu                  sync.RWMutex
	report              *model.SystemReport
	loading             bool
	exporting           bool
	iommuApplying       bool
	iommuMsg            string
	iommuErr            bool
	pendingIOMMU        bool
	pendingIOMMUEnable  bool
	pendingIOMMUPreview string
	gpuSwitching        bool
	gpuSwitchingIdx     int
	gpuSwitchMsg        string
	gpuSwitchErr        bool
	pendingSwitchGPU    int
	pendingSwitchWarn   string
	loadErr             string
	toastMsg            string

	tab                activeTab
	scrollList         widget.List
	btnRefresh         widget.Clickable
	btnExport          widget.Clickable
	btnTabOver         widget.Clickable
	btnTabGPUs         widget.Clickable
	btnTabIOMMU        widget.Clickable
	btnTabVMs          widget.Clickable
	btnTabSettings     widget.Clickable
	btnIOMMUOn         widget.Clickable
	btnIOMMUOff        widget.Clickable
	btnIOMMUConfirm    widget.Clickable
	btnIOMMUCancel     widget.Clickable
	gpuSwitchBtns      []widget.Clickable
	btnGPUConfirm      widget.Clickable
	btnGPUCancel       widget.Clickable
	selectedVM         int
	vmRowClicks        []widget.Clickable
	vmExpandAnim       []float32
	vmLastAnim         time.Time
	vmPCIBtns          []widget.Clickable
	vmPCIBusy          bool
	vmPCIBusyGPU       int
	vmPCIMsg           string
	vmPCIErr           bool
	persistStatus      persist.Status
	persistBusy        bool
	persistMsg         string
	persistErr         bool
	btnAppMenu         widget.Clickable
	btnAutostart       widget.Clickable
	updateCfg          updater.Config
	updateChecking     bool
	updateApplying     bool
	updateResult       *updater.CheckResult
	updateMsg          string
	updateErr          bool
	startupToast       string
	updateRestartModal bool
	updateRestartExe   string
	updateRestartVer   string
	updateRestartSHA   string
	btnCheckUpdate     widget.Clickable
	btnInstallUpdate   widget.Clickable
	btnDismissUpdate   widget.Clickable
	btnAutoUpdate      widget.Clickable
	btnRestartNow      widget.Clickable
	btnRestartLater    widget.Clickable
}

// NewApp creates the native Gio application controller.
func NewApp(w *app.Window, startupVerify updater.StartupVerifyResult) *App {
	a := &App{
		window:           w,
		theme:            newDarkTheme(),
		loading:          true,
		tab:              tabOverview,
		selectedVM:       -1,
		gpuSwitchingIdx:  -1,
		pendingSwitchGPU: -1,
		vmPCIBusyGPU:     -1,
		updateCfg:        updater.LoadConfig(),
	}
	if startupVerify.Message != "" {
		a.updateMsg = startupVerify.Message
		a.updateErr = startupVerify.Status != "verified"
		a.startupToast = startupVerify.Message
	}
	a.scrollList.Axis = layout.Vertical
	return a
}

// Run starts the window event loop and runs the initial hardware audit.
func (a *App) Run() error {
	a.triggerAudit()
	if a.startupToast != "" {
		a.setToast(a.startupToast)
		a.startupToast = ""
	}
	if a.updateCfg.AutoCheckOnStartup {
		a.checkForUpdates(true)
	}

	var ops op.Ops
	for {
		switch e := a.window.Event().(type) {
		case app.ViewEvent:
			applyNativeDarkChrome(e)
		case app.DestroyEvent:
			return e.Err
		case app.FrameEvent:
			gtx := app.NewContext(&ops, e)
			a.handleClicks(gtx)
			a.layout(gtx)
			e.Frame(gtx.Ops)
		}
	}
}

func (a *App) triggerAudit() {
	a.mu.Lock()
	a.loading = true
	a.loadErr = ""
	a.pendingSwitchGPU = -1
	a.pendingSwitchWarn = ""
	a.pendingIOMMU = false
	a.pendingIOMMUPreview = ""
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		ctx := context.Background()
		rep, err := probe.Run(ctx)
		pst := persist.Probe(ctx)
		a.mu.Lock()
		a.loading = false
		a.persistStatus = pst
		if err != nil {
			a.loadErr = err.Error()
		} else {
			a.report = rep
		}
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) exportSnapshot() {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.exporting {
		a.mu.Unlock()
		return
	}
	a.exporting = true
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		defer func() {
			a.mu.Lock()
			a.exporting = false
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
		}()

		defaultName := fmt.Sprintf("iomux_snapshot_%s.json", time.Now().Format("20060102_150405"))
		targetPath, err := chooseSaveJSONPath(defaultName)
		if err != nil {
			if errors.Is(err, errDialogCancelled) {
				return
			}
			a.setToast("Save dialog error: " + err.Error())
			return
		}

		if err := model.WriteSnapshotJSON(targetPath, rep); err != nil {
			a.setToast("Save failed: " + err.Error())
			return
		}
		a.setToast("Saved " + displaySavedPath(targetPath))
	}()
}

func (a *App) requestIOMMUChange(enable bool) {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.iommuApplying || !rep.IOMMU.CanModify {
		a.mu.Unlock()
		return
	}
	bootMgr := rep.IOMMU.BootManager
	cfgPath := rep.IOMMU.ConfigPath
	cpuVendor := rep.CPU.Vendor
	preview, err := bootcfg.PreviewIOMMU(bootMgr, cfgPath, cpuVendor, enable)
	if err != nil {
		a.iommuMsg = "Cannot plan bootloader update: " + err.Error()
		a.iommuErr = true
		a.pendingIOMMU = false
		a.pendingIOMMUPreview = ""
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
		return
	}
	a.iommuMsg = ""
	a.iommuErr = false
	a.pendingIOMMU = true
	a.pendingIOMMUEnable = enable
	a.pendingIOMMUPreview = preview
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) applyIOMMUChange(enable bool) {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.iommuApplying || !rep.IOMMU.CanModify {
		a.mu.Unlock()
		return
	}
	bootMgr := rep.IOMMU.BootManager
	cfgPath := rep.IOMMU.ConfigPath
	cpuVendor := rep.CPU.Vendor
	a.iommuApplying = true
	a.pendingIOMMU = false
	a.pendingIOMMUPreview = ""
	a.iommuMsg = ""
	a.iommuErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		msg, err := bootcfg.ApplyIOMMU(context.Background(), bootMgr, cfgPath, cpuVendor, enable)
		a.mu.Lock()
		a.iommuApplying = false
		if err != nil {
			if errors.Is(err, bootcfg.ErrAuthCancelled) {
				a.iommuMsg = "Authentication cancelled; no bootloader changes made."
				a.iommuErr = false
			} else {
				a.iommuMsg = "Failed to update bootloader: " + err.Error()
				a.iommuErr = true
			}
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		a.iommuMsg = msg
		a.iommuErr = false
		a.mu.Unlock()
		a.triggerAudit()
	}()
}

func displaySavedPath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		cleanPath := filepath.Clean(path)
		if strings.HasPrefix(cleanPath, cleanHome+string(filepath.Separator)) {
			return "~" + cleanPath[len(cleanHome):]
		}
	}
	return path
}

func hasNonVFIOCompanion(gpu model.GPUDevice) bool {
	for _, c := range gpu.CompanionDevices {
		open := strings.LastIndexByte(c, '(')
		closeIdx := strings.LastIndexByte(c, ')')
		if open >= 0 && closeIdx > open {
			drv := strings.TrimSpace(c[open+1 : closeIdx])
			if drv != "" && drv != "vfio-pci" && drv != "vfio_pci" {
				return true
			}
		}
	}
	return false
}

func desiredGPUSwitchToVFIO(gpu model.GPUDevice) bool {
	return !gpu.VFIOBootStaged
}

// identicalGPUPeers returns the PCI addresses of other GPUs that share the same
// vendor and device ID as GPUs[idx].
func identicalGPUPeers(gpus []model.GPUDevice, idx int) []string {
	if idx < 0 || idx >= len(gpus) {
		return nil
	}
	self := gpus[idx]
	if self.VendorID == "" || self.DeviceID == "" {
		return nil
	}
	var out []string
	for j, g := range gpus {
		if j == idx {
			continue
		}
		if strings.EqualFold(g.VendorID, self.VendorID) && strings.EqualFold(g.DeviceID, self.DeviceID) {
			out = append(out, g.LocationPath)
		}
	}
	return out
}

func (a *App) requestGPUSwitch(idx int) {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.gpuSwitching || idx < 0 || idx >= len(rep.GPUs) {
		a.mu.Unlock()
		return
	}
	gpu := rep.GPUs[idx]
	toVFIO := desiredGPUSwitchToVFIO(gpu)

	a.gpuSwitchMsg = ""
	a.gpuSwitchErr = false
	a.pendingSwitchGPU = -1
	a.pendingSwitchWarn = ""

	if !strings.EqualFold(rep.Host.OS, "linux") {
		a.gpuSwitchMsg = "VFIO GPU driver switching is only supported on Linux hosts."
		a.gpuSwitchErr = true
		a.mu.Unlock()
		return
	}

	if toVFIO && !rep.CPU.IOMMUAvailable {
		a.gpuSwitchMsg = "Enable IOMMU in the IOMMU tab and reboot before switching a GPU to vfio_pci."
		a.gpuSwitchErr = true
		a.mu.Unlock()
		return
	}

	preview, err := bootcfg.PreviewVFIOBootSwitch(rep.Host.BootManager, rep.Host.BootManagerConfig, gpu.LocationPath, toVFIO)
	if err != nil {
		a.gpuSwitchMsg = "Cannot plan boot config update: " + err.Error()
		a.gpuSwitchErr = true
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
		return
	}

	var notices []string
	// Evaluate single-monitor, multi-monitor, and shared-IOMMU edge cases before binding
	if toVFIO {
		var thisPorts []string
		for _, d := range gpu.AttachedDisplays {
			thisPorts = append(thisPorts, d.Port)
		}
		var otherPorts []string
		for j, og := range rep.GPUs {
			if j == idx {
				continue
			}
			for _, d := range og.AttachedDisplays {
				otherPorts = append(otherPorts, d.Port+" ("+og.Vendor+")")
			}
		}

		switch {
		case len(thisPorts) > 0 && len(otherPorts) == 0:
			notices = append(notices, fmt.Sprintf(
				"Warning: %s drives your only active monitor (%s). Switching to vfio_pci will disable local display output after reboot.",
				strings.ReplaceAll(gpu.Name, "-", " "), strings.Join(thisPorts, ", "),
			))
		case len(thisPorts) > 0 && len(otherPorts) > 0:
			notices = append(notices, fmt.Sprintf(
				"Multi monitor notice: switching %s to vfio_pci will disconnect %s from Linux after reboot (desktop stays active on %s).",
				strings.ReplaceAll(gpu.Name, "-", " "), strings.Join(thisPorts, ", "), strings.Join(otherPorts, ", "),
			))
		}
		if gpu.IOMMUGroup >= 0 && !gpu.IOMMUGroupIsolated && len(gpu.IOMMUGroupPeers) > 0 {
			notices = append(notices, fmt.Sprintf(
				"IOMMU Group #%d is shared with: %s.",
				gpu.IOMMUGroup, strings.Join(gpu.IOMMUGroupPeers, ", "),
			))
		}
	}
	if toVFIO {
		if peers := identicalGPUPeers(rep.GPUs, idx); len(peers) > 0 {
			notices = append(notices, fmt.Sprintf(
				"Warning: vfio-pci.ids matches by device ID, so identical GPU(s) %s will also be bound to VFIO on reboot.",
				strings.Join(peers, ", "),
			))
		}
	} else if gpu.AssignedVM != "" {
		notices = append(notices, fmt.Sprintf(
			"Warning: this GPU is still attached to VM %s. Detach it there first, or starting that VM after reboot may fail or freeze the desktop.",
			strings.ReplaceAll(gpu.AssignedVM, "-", " "),
		))
	}
	notices = append(notices, preview)

	a.pendingSwitchGPU = idx
	a.pendingSwitchWarn = strings.Join(notices, " ")
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) executeGPUSwitch(idx int, toVFIO bool) {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.gpuSwitching || idx < 0 || idx >= len(rep.GPUs) {
		a.mu.Unlock()
		return
	}
	bdf := rep.GPUs[idx].LocationPath
	bootMgr := rep.Host.BootManager
	bootCfg := rep.Host.BootManagerConfig
	a.gpuSwitching = true
	a.gpuSwitchingIdx = idx
	a.pendingSwitchGPU = -1
	a.pendingSwitchWarn = ""
	a.gpuSwitchMsg = ""
	a.gpuSwitchErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		msg, err := bootcfg.SwitchGPUDriver(context.Background(), bootMgr, bootCfg, bdf, toVFIO)
		a.mu.Lock()
		a.gpuSwitching = false
		a.gpuSwitchingIdx = -1
		if err != nil {
			if errors.Is(err, bootcfg.ErrAuthCancelled) {
				a.gpuSwitchMsg = "Authentication cancelled; VFIO configuration unchanged."
				a.gpuSwitchErr = false
			} else {
				a.gpuSwitchMsg = "VFIO update failed: " + err.Error()
				a.gpuSwitchErr = true
			}
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		a.gpuSwitchMsg = msg
		a.gpuSwitchErr = false
		a.mu.Unlock()
		a.triggerAudit()
	}()
}

func (a *App) setToast(msg string) {
	a.mu.Lock()
	a.toastMsg = msg
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) handleClicks(gtx layout.Context) {
	if a.btnRefresh.Clicked(gtx) {
		a.setToast("")
		a.triggerAudit()
	}
	if a.btnExport.Clicked(gtx) {
		a.exportSnapshot()
	}
	if a.btnTabOver.Clicked(gtx) {
		a.tab = tabOverview
		a.scrollList.Position = layout.Position{}
	}
	if a.btnTabGPUs.Clicked(gtx) {
		a.tab = tabGPUs
		a.scrollList.Position = layout.Position{}
	}
	if a.btnTabIOMMU.Clicked(gtx) {
		a.tab = tabIOMMU
		a.scrollList.Position = layout.Position{}
	}
	if a.btnIOMMUOn.Clicked(gtx) {
		a.requestIOMMUChange(true)
	}
	if a.btnIOMMUOff.Clicked(gtx) {
		a.requestIOMMUChange(false)
	}
	if a.btnIOMMUCancel.Clicked(gtx) {
		a.mu.Lock()
		a.pendingIOMMU = false
		a.pendingIOMMUPreview = ""
		a.mu.Unlock()
	}
	if a.btnIOMMUConfirm.Clicked(gtx) {
		a.mu.RLock()
		doConfirm := a.pendingIOMMU
		enable := a.pendingIOMMUEnable
		a.mu.RUnlock()
		if doConfirm {
			a.applyIOMMUChange(enable)
		}
	}
	if a.btnTabVMs.Clicked(gtx) {
		a.tab = tabVMs
		a.selectedVM = -1
		for i := range a.vmExpandAnim {
			a.vmExpandAnim[i] = 0
		}
		a.vmLastAnim = time.Time{}
		a.scrollList.Position = layout.Position{}
	}
	if a.btnTabSettings.Clicked(gtx) {
		a.tab = tabSettings
		a.scrollList.Position = layout.Position{}
	}
	if a.btnAppMenu.Clicked(gtx) {
		a.toggleAppMenu()
	}
	if a.btnAutostart.Clicked(gtx) {
		a.toggleAutostart()
	}
	if a.btnCheckUpdate.Clicked(gtx) {
		a.checkForUpdates(false)
	}
	if a.btnInstallUpdate.Clicked(gtx) {
		a.installPendingUpdate()
	}
	if a.btnDismissUpdate.Clicked(gtx) {
		a.mu.Lock()
		a.updateResult = nil
		a.updateMsg = ""
		a.updateErr = false
		a.mu.Unlock()
	}
	if a.btnAutoUpdate.Clicked(gtx) {
		a.toggleAutoUpdate()
	}
	if a.btnRestartNow.Clicked(gtx) {
		a.restartToUpdatedBinary()
	}
	if a.btnRestartLater.Clicked(gtx) {
		a.mu.Lock()
		a.updateRestartModal = false
		a.mu.Unlock()
	}

	a.mu.RLock()
	vmTotal := 0
	gpuTotal := 0
	pendingIdx := a.pendingSwitchGPU
	pendingToVFIO := true
	if a.report != nil {
		vmTotal = len(a.report.Type1VMs) + len(a.report.OtherVMs)
		gpuTotal = len(a.report.GPUs)
		if pendingIdx >= 0 && pendingIdx < gpuTotal {
			pendingToVFIO = desiredGPUSwitchToVFIO(a.report.GPUs[pendingIdx])
		}
	}
	a.mu.RUnlock()

	if a.btnGPUCancel.Clicked(gtx) {
		a.mu.Lock()
		a.pendingSwitchGPU = -1
		a.pendingSwitchWarn = ""
		a.mu.Unlock()
	}
	if a.btnGPUConfirm.Clicked(gtx) && pendingIdx >= 0 && pendingIdx < gpuTotal {
		a.executeGPUSwitch(pendingIdx, pendingToVFIO)
	}
	for i := range a.gpuSwitchBtns {
		if i < gpuTotal && a.gpuSwitchBtns[i].Clicked(gtx) {
			a.requestGPUSwitch(i)
		}
	}

	if vmTotal > 0 {
		if a.selectedVM >= vmTotal {
			a.selectedVM = -1
		}
		for i := range a.vmRowClicks {
			if i < vmTotal && a.vmRowClicks[i].Clicked(gtx) {
				a.mu.Lock()
				a.vmPCIMsg = ""
				a.vmPCIErr = false
				a.mu.Unlock()
				if a.selectedVM == i {
					a.selectedVM = -1
				} else {
					a.selectedVM = i
				}
			}
		}
		if a.selectedVM >= 0 && a.selectedVM < vmTotal {
			for gIdx := range a.vmPCIBtns {
				if gIdx < gpuTotal && a.vmPCIBtns[gIdx].Clicked(gtx) {
					a.executeVMPCIAction(a.selectedVM, gIdx)
				}
			}
		}
	} else {
		a.selectedVM = -1
	}
}

func vmHasPCIDevice(vm model.VirtualMachine, bdf string) bool {
	target := strings.ToLower(strings.TrimSpace(bdf))
	if target == "" {
		return false
	}
	for _, dev := range vm.PCIDevices {
		if strings.ToLower(strings.TrimSpace(dev)) == target {
			return true
		}
	}
	return false
}

func findOtherVMWithPCIDevice(allVMs []model.VirtualMachine, selfName, bdf string) string {
	for _, other := range allVMs {
		if other.Name == selfName {
			continue
		}
		if vmHasPCIDevice(other, bdf) {
			return other.Name
		}
	}
	return ""
}

func (a *App) executeVMPCIAction(vmIdx, gpuIdx int) {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.vmPCIBusy || gpuIdx < 0 || gpuIdx >= len(rep.GPUs) {
		a.mu.Unlock()
		return
	}
	allVMs := make([]model.VirtualMachine, 0, len(rep.Type1VMs)+len(rep.OtherVMs))
	allVMs = append(allVMs, rep.Type1VMs...)
	allVMs = append(allVMs, rep.OtherVMs...)
	if vmIdx < 0 || vmIdx >= len(allVMs) {
		a.mu.Unlock()
		return
	}
	vm := allVMs[vmIdx]
	gpu := rep.GPUs[gpuIdx]
	if gpu.LocationPath == "" {
		a.mu.Unlock()
		return
	}

	attached := vmHasPCIDevice(vm, gpu.LocationPath)
	isVFIO := gpu.KernelDriver == "vfio-pci" || gpu.KernelDriver == "vfio_pci"
	if !attached {
		if !isVFIO {
			a.vmPCIMsg = "Bind this GPU to VFIO in the Overview tab and reboot before attaching it to a VM."
			a.vmPCIErr = true
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		if other := findOtherVMWithPCIDevice(allVMs, vm.Name, gpu.LocationPath); other != "" {
			a.vmPCIMsg = fmt.Sprintf("GPU %s is already attached to %s. Detach it there first.", gpu.LocationPath, other)
			a.vmPCIErr = true
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
	}

	uri := vm.ConnectionURI
	vmName := vm.Name
	vmRunning := strings.EqualFold(vm.State, "Running")
	bdf := gpu.LocationPath
	a.vmPCIBusy = true
	a.vmPCIBusyGPU = gpuIdx
	a.vmPCIMsg = ""
	a.vmPCIErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		var msg string
		var err error
		if attached {
			msg, err = bootcfg.DetachPCIGPUFromVM(context.Background(), uri, vmName, bdf, vmRunning)
		} else {
			msg, err = bootcfg.AttachPCIGPUToVM(context.Background(), uri, vmName, bdf)
		}

		a.mu.Lock()
		a.vmPCIBusy = false
		a.vmPCIBusyGPU = -1
		if err != nil {
			if errors.Is(err, bootcfg.ErrAuthCancelled) {
				a.vmPCIMsg = "Authentication cancelled; VM PCIe configuration unchanged."
				a.vmPCIErr = false
			} else {
				a.vmPCIMsg = "PCIe passthrough failed: " + err.Error()
				a.vmPCIErr = true
			}
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		if !attached && vmRunning {
			msg += " Shut down (power off) and start the VM to apply."
		}
		a.vmPCIMsg = msg
		a.vmPCIErr = false
		a.mu.Unlock()
		a.triggerAudit()
	}()
}

func (a *App) layout(gtx layout.Context) layout.Dimensions {
	fillBackground(gtx, Palette.Canvas)

	a.mu.RLock()
	rep := a.report
	loading := a.loading
	exporting := a.exporting
	loadErr := a.loadErr
	toast := a.toastMsg
	showRestartModal := a.updateRestartModal
	restartVer := a.updateRestartVer
	restartSHA := a.updateRestartSHA
	a.mu.RUnlock()

	mainContent := func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutHeader(gtx, rep, loading, exporting, toast)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutTabs(gtx, rep)
			}),
			layout.Rigid(divider),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				if loading && rep == nil {
					return a.layoutCenterMessage(gtx, "Scanning GPUs, MUX topology, IOMMU groups, and hypervisors...", Palette.TextMuted)
				}
				if loadErr != "" && rep == nil {
					return a.layoutCenterMessage(gtx, "Audit failed: "+loadErr, Palette.StatusRed)
				}
				if rep == nil {
					return layout.Dimensions{}
				}
				return a.layoutBody(gtx, rep)
			}),
		)
	}

	if !showRestartModal {
		return mainContent(gtx)
	}

	return layout.Stack{}.Layout(gtx,
		layout.Expanded(mainContent),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fillBackground(gtx, color.NRGBA{R: 0x00, G: 0x00, B: 0x00, A: 0xB8})
			return a.layoutRestartModal(gtx, restartVer, restartSHA)
		}),
	)
}

func (a *App) layoutRestartModal(gtx layout.Context, ver, sha string) layout.Dimensions {
	shortSHA := sha
	if len(shortSHA) > 16 {
		shortSHA = shortSHA[:16] + "..."
	}
	return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		maxW := gtx.Dp(unit.Dp(480))
		if gtx.Constraints.Max.X > maxW {
			gtx.Constraints.Max.X = maxW
		}
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		gtx.Constraints.Min.Y = 0
		return panel(gtx, layout.Inset{Top: unit.Dp(20), Bottom: unit.Dp(20), Left: unit.Dp(22), Right: unit.Dp(22)}, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconAppLogo, unit.Dp(28))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							l := material.Body1(a.theme, "Update Installed. Restart IOMux?")
							l.TextSize = unit.Sp(15)
							l.Font.Weight = font.SemiBold
							l.Color = Palette.TextPrimary
							return l.Layout(gtx)
						}),
					)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					body := fmt.Sprintf("IOMux %s has been downloaded and verified (SHA256 %s). Restart now to switch to the updated version, or choose Restart Later if you are in the middle of something.", ver, shortSHA)
					l := material.Body2(a.theme, body)
					l.TextSize = unit.Sp(12)
					l.Color = Palette.TextBody
					return l.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(18)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceStart, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return flatButton(gtx, a.theme, &a.btnRestartLater, "Restart Later", false)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return flatButton(gtx, a.theme, &a.btnRestartNow, "Restart Now", true)
						}),
					)
				}),
			)
		})
	})
}

func formatHostSubtitle(rep *model.SystemReport) string {
	if rep == nil {
		return "Scanning host hardware, hypervisors, and GPUs..."
	}
	cpu := strings.NewReplacer("(R)", "", "(TM)", "", "-", " ").Replace(rep.CPU.BrandName)
	cpu = strings.Join(strings.Fields(cpu), " ")

	if strings.EqualFold(rep.Host.OS, "linux") {
		parts := []string{rep.Host.ProductName}
		if rep.Host.KernelVersion != "" {
			parts = append(parts, "Kernel "+rep.Host.KernelVersion)
		}
		if cpu != "" {
			parts = append(parts, cpu)
		}
		if rep.Host.IsElevated {
			parts = append(parts, "root")
		}
		return strings.Join(parts, " · ")
	}

	priv := "Standard User"
	if rep.Host.IsElevated {
		priv = "Administrator"
	}
	osLabel := strings.TrimSpace(rep.Host.ProductName + " " + rep.Host.DisplayVersion)
	return fmt.Sprintf("%s · %s · %s", osLabel, cpu, priv)
}

func (a *App) layoutHeader(gtx layout.Context, rep *model.SystemReport, loading, exporting bool, toast string) layout.Dimensions {
	return layout.Inset{Top: unit.Dp(16), Bottom: unit.Dp(8), Left: unit.Dp(24), Right: unit.Dp(24)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconAppLogo, unit.Dp(36))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.H6(a.theme, "IOMux")
						l.TextSize = unit.Sp(16)
						l.Font.Weight = font.Bold
						l.Color = Palette.TextPrimary
						return l.Layout(gtx)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, formatHostSubtitle(rep))
						l.TextSize = unit.Sp(11.5)
						l.Color = Palette.TextMuted
						l.MaxLines = 1
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if toast == "" {
					return layout.Dimensions{}
				}
				return layout.Inset{Right: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, toast)
					l.TextSize = unit.Sp(11)
					l.Color = Palette.StatusGreen
					return l.Layout(gtx)
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := "Refresh"
				if loading {
					lbl = "Scanning..."
				}
				return flatButton(gtx, a.theme, &a.btnRefresh, lbl, true)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				expLbl := "Export JSON"
				if exporting {
					expLbl = "Saving..."
				}
				return flatButton(gtx, a.theme, &a.btnExport, expLbl, false)
			}),
		)
	})
}

func (a *App) layoutTabs(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	vmCount := 0
	gpuCount := 0
	if rep != nil {
		vmCount = len(rep.Type1VMs) + len(rep.OtherVMs)
		gpuCount = len(rep.GPUs)
	}

	return layout.Inset{Left: unit.Dp(24), Right: unit.Dp(24)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabOver, "Overview", a.tab == tabOverview)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabGPUs, fmt.Sprintf("GPUs (%d)", gpuCount), a.tab == tabGPUs)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				iommuTabLbl := "IOMMU"
				if rep != nil && strings.EqualFold(rep.Host.OS, "windows") {
					iommuTabLbl = "Virt & DMA"
				}
				return tabItem(gtx, a.theme, &a.btnTabIOMMU, iommuTabLbl, a.tab == tabIOMMU)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabVMs, fmt.Sprintf("VMs (%d)", vmCount), a.tab == tabVMs)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabSettings, "Settings", a.tab == tabSettings)
			}),
		)
	})
}

func (a *App) layoutCenterMessage(gtx layout.Context, msg string, c color.NRGBA) layout.Dimensions {
	return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		l := material.Body1(a.theme, msg)
		l.Color = c
		return l.Layout(gtx)
	})
}

func (a *App) layoutBody(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	var items []layout.Widget
	switch a.tab {
	case tabOverview:
		items = a.overviewSections(rep)
	case tabGPUs:
		items = a.gpusSections(rep)
	case tabIOMMU:
		items = a.iommuSections(rep)
	case tabVMs:
		items = a.vmsSections(rep)
	case tabSettings:
		items = a.settingsSections(rep)
	}

	listStyle := material.List(a.theme, &a.scrollList)
	listStyle.ScrollbarStyle.Indicator.Color = Palette.BorderStrong
	listStyle.ScrollbarStyle.Indicator.HoverColor = Palette.TextMuted
	listStyle.ScrollbarStyle.Track.Color = color.NRGBA{}

	return layout.Inset{Top: unit.Dp(18), Left: unit.Dp(24), Right: unit.Dp(14), Bottom: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return listStyle.Layout(gtx, len(items), func(gtx layout.Context, idx int) layout.Dimensions {
			return layout.Inset{Bottom: unit.Dp(12), Right: unit.Dp(10)}.Layout(gtx, items[idx])
		})
	})
}

func (a *App) overviewSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget

	// 1. Hero System & Hypervisor Control Card (includes OS Type & Kernel)
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return a.layoutControlCard(gtx, rep)
	})

	// 2. Display MUX & Dynamic dMUX Card
	if rep.DisplayMux.Applicable {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Display MUX & Dynamic dMUX")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutDisplayMuxCard(gtx, rep.DisplayMux)
		})
	}

	// 3. Monitors (Physical GPU-wired + Virtual / Network displays)
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Monitors (%d)", len(rep.Monitors)))
	})
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return a.layoutMonitorsList(gtx, rep.Monitors)
	})

	// 4. Detected GPUs Quick Summary
	if len(rep.GPUs) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Detected Graphics Hardware")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutGPUOverviewList(gtx, rep)
		})
	}

	// 4. Active / Installed Virtualization Stack
	var activeStack []model.HypervisorEntry
	for _, h := range rep.Hypervisors {
		if h.Installed || h.Active || h.OwnsRingMinus1 {
			activeStack = append(activeStack, h)
		}
	}
	if len(activeStack) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Virtualization Stack")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutHypervisorsList(gtx, activeStack)
		})
	}

	// 5. Active driver conflicts only
	var conflicts []model.DiagnosticFinding
	for _, f := range rep.Findings {
		if f.Severity == "error" {
			conflicts = append(conflicts, f)
		}
	}
	if len(conflicts) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Active Conflicts")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutFindingsPanel(gtx, conflicts)
		})
	}

	// 6. Probe Warnings
	if len(rep.ProbeWarnings) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(12)), func(gtx layout.Context) layout.Dimensions {
				var rows []layout.FlexChild
				for i, w := range rep.ProbeWarnings {
					msg := w
					top := unit.Dp(0)
					if i > 0 {
						top = unit.Dp(4)
					}
					rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: top}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, "Note: "+msg)
							l.TextSize = unit.Sp(11)
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						})
					}))
				}
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
			})
		})
	}

	return items
}

func (a *App) layoutControlCard(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	iconKey := assets.IconForHypervisor(rep.Control.ControllerID)

	badgeText := rep.Control.StatusBadge
	if badgeText == "" {
		if rep.Control.RingMinus1Active {
			badgeText = "Active"
		} else {
			badgeText = "Bare Metal"
		}
	}

	badgeCol := Palette.StatusGreen
	if !rep.Control.RingMinus1Active || rep.Control.ControllerID == "vbs" || rep.Control.ControllerID == "nested" {
		badgeCol = Palette.StatusAmber
	}

	return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, iconKey, unit.Dp(52))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "SYSTEM & HYPERVISOR CONTROL")
										l.TextSize = unit.Sp(10.5)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return statusLabel(gtx, a.theme, badgeText, badgeCol)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.H5(a.theme, rep.Control.PrimaryController)
								l.TextSize = unit.Sp(18.5)
								l.Font.Weight = font.Bold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, rep.Control.Summary)
								l.TextSize = unit.Sp(12)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
						)
					}),
				)
			}),
		}

		if len(rep.Control.Facts) > 0 {
			var factCols []layout.FlexChild
			for i, fact := range rep.Control.Facts {
				f := fact
				if i > 0 {
					factCols = append(factCols, layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout))
				}
				factCols = append(factCols, layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return kvBlock(gtx, a.theme, f.Label, f.Value, Palette.TextPrimary)
				}))
			}
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(14)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, factCols...)
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (a *App) layoutDisplayMuxCard(gtx layout.Context, m model.DisplayMuxInfo) layout.Dimensions {
	muxCol := statusColor(m.MUXStatus)
	dmuxCol := statusColor(m.DMUXStatus)
	routeCol := statusColor(m.ActiveRoute)

	portsVal := "None Wired"
	if len(m.DGPUWiredPorts) > 0 {
		portsVal = strings.Join(m.DGPUWiredPorts, ", ")
	} else if m.DGPUOnVFIO {
		portsVal = "Unavailable (on VFIO)"
	} else if !m.IsLaptop {
		portsVal = "Standard GPU Outputs"
	}

	return panel(gtx, layout.UniformInset(unit.Dp(16)), func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Hardware MUX")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.MUXStatus, muxCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Dynamic dMUX")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.DMUXStatus, dmuxCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Active Display Route")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.ActiveRoute, routeCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(0.95, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Direct dGPU Ports", portsVal, Palette.TextPrimary)
					}),
				)
			}),
		}

		if m.Notes != "" {
			note := m.Notes
			if len(m.Signals) > 0 {
				note += " Detected via: " + strings.Join(m.Signals, ", ") + "."
			}
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, note)
					l.TextSize = unit.Sp(11.5)
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (a *App) layoutMonitorsList(gtx layout.Context, monitors []model.MonitorEntry) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		if len(monitors) == 0 {
			return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, "No physical, virtual, or network monitors currently active.")
				l.TextSize = unit.Sp(11.5)
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			})
		}

		var rows []layout.FlexChild
		for i, m := range monitors {
			mon := m
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				badgeTxt := mon.ConnectionType
				if mon.Port != "" {
					badgeTxt += " · " + mon.Port
				}
				badgeFg := Palette.TextMuted
				badgeBorder := Palette.Border
				if mon.ConnectionType == "Network" || mon.ConnectionType == "Virtual" {
					badgeFg = Palette.StatusAmber
					badgeBorder = withAlpha(Palette.StatusAmber, 0x55)
				}

				sub := mon.SwitchNote
				if mon.Resolution != "" {
					if sub != "" {
						sub += " · " + mon.Resolution
					} else {
						sub = mon.Resolution
					}
				}

				stCol := Palette.StatusGreen
				if mon.Status == "Standby" {
					stCol = Palette.StatusAmber
				} else if mon.Status != "Active" && mon.Status != "Streaming" {
					stCol = Palette.StatusNeutral
				}

				switchLbl := "Hardware Wired"
				switchCol := Palette.TextMuted
				if !mon.CanGPUSwitch {
					switchLbl = "No Physical GPU Wire"
					switchCol = Palette.StatusAmber
				}

				return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconForGPUVendor(mon.GPUVendorKey), unit.Dp(36))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											l := material.Body1(a.theme, mon.Name)
											l.TextSize = unit.Sp(13)
											l.Font.Weight = font.SemiBold
											l.Color = Palette.TextPrimary
											return l.Layout(gtx)
										}),
										layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return pillBadge(gtx, a.theme, badgeTxt, badgeFg, Palette.SurfaceHover, badgeBorder)
										}),
									)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, sub)
									l.TextSize = unit.Sp(11)
									l.Color = Palette.TextMuted
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return statusLabel(gtx, a.theme, mon.Status, stCol)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, switchLbl)
									l.TextSize = unit.Sp(10.5)
									l.Color = switchCol
									return l.Layout(gtx)
								}),
							)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutGPUOverviewList(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	gpus := rep.GPUs
	isLinux := strings.EqualFold(rep.Host.OS, "linux")

	if len(a.gpuSwitchBtns) < len(gpus) {
		extra := make([]widget.Clickable, len(gpus)-len(a.gpuSwitchBtns))
		a.gpuSwitchBtns = append(a.gpuSwitchBtns, extra...)
	}

	a.mu.RLock()
	switching := a.gpuSwitching
	switchingIdx := a.gpuSwitchingIdx
	pendingIdx := a.pendingSwitchGPU
	pendingWarn := a.pendingSwitchWarn
	switchMsg := a.gpuSwitchMsg
	switchErr := a.gpuSwitchErr
	a.mu.RUnlock()

	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, g := range gpus {
			idx := i
			gpu := g
			if idx > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				drv := strings.ReplaceAll(gpu.KernelDriver, "-", "_")
				if drv == "" {
					drv = gpu.WDDMVersion
				}
				sub := gpu.VRAMDisplay
				if drv != "" {
					sub += " · " + drv
				}
				if gpu.LocationPath != "" {
					sub += " · " + gpu.LocationPath
				}
				isVFIO := gpu.KernelDriver == "vfio-pci" || gpu.KernelDriver == "vfio_pci"
				if !isVFIO {
					if gpu.IsDiscrete {
						sub += " · Discrete GPU"
					} else {
						sub += " · Integrated GPU"
					}
				}

				monLabel, monDetail, monCol := formatGPUDisplayStatus(gpu)
				cleanName := strings.ReplaceAll(gpu.Name, "-", " ")

				btnLbl := "Bind to VFIO"
				switch {
				case switching && switchingIdx == idx:
					btnLbl = "Applying..."
				case isVFIO && gpu.VFIOBootStaged:
					btnLbl = "Return to Host"
				case isVFIO && !gpu.VFIOBootStaged:
					btnLbl = "Keep on VFIO"
				case !isVFIO && gpu.VFIOBootStaged:
					btnLbl = "Cancel VFIO"
				default:
					btnLbl = "Bind to VFIO"
				}

				return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					children := []layout.FlexChild{
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconForGPUVendor(gpu.VendorKey), unit.Dp(36))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									titleRow := []layout.FlexChild{
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											l := material.Body1(a.theme, cleanName)
											l.TextSize = unit.Sp(13)
											l.Font.Weight = font.SemiBold
											l.Color = Palette.TextPrimary
											return l.Layout(gtx)
										}),
									}
									if gpu.AssignedVM != "" {
										vmLbl := "VFIO · " + strings.ReplaceAll(gpu.AssignedVM, "-", " ")
										titleRow = append(titleRow,
											layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, vmLbl, Palette.StatusGreen, rgb(0x0E, 0x1F, 0x14), rgb(0x1E, 0x4D, 0x2E))
											}),
										)
									} else if isVFIO {
										titleRow = append(titleRow,
											layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, "VFIO Passthrough", Palette.StatusGreen, rgb(0x0E, 0x1F, 0x14), rgb(0x1E, 0x4D, 0x2E))
											}),
										)
									}
									if gpu.VFIOBootStaged && !isVFIO {
										titleRow = append(titleRow,
											layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, "VFIO Pending Reboot", Palette.StatusAmber, rgb(0x22, 0x1A, 0x0B), rgb(0x52, 0x3E, 0x12))
											}),
										)
									} else if !gpu.VFIOBootStaged && isVFIO {
										titleRow = append(titleRow,
											layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, "Host Pending Reboot", Palette.StatusAmber, rgb(0x22, 0x1A, 0x0B), rgb(0x52, 0x3E, 0x12))
											}),
										)
									}
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, titleRow...)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, sub)
									l.TextSize = unit.Sp(11)
									l.Color = Palette.TextMuted
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return statusLabel(gtx, a.theme, monLabel, monCol)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, monDetail)
									l.TextSize = unit.Sp(10.5)
									l.Color = Palette.TextMuted
									l.MaxLines = 1
									return l.Layout(gtx)
								}),
							)
						}),
					}

					if isLinux && gpu.LocationPath != "" {
						children = append(children,
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.gpuSwitchBtns[idx], btnLbl, false)
							}),
						)
					}

					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, children...)
				})
			}))
		}

		// Inline multi-monitor / single-display confirmation bar
		if pendingIdx >= 0 && pendingIdx < len(gpus) && pendingWarn != "" {
			rows = append(rows,
				layout.Rigid(divider),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, pendingWarn)
								l.TextSize = unit.Sp(11.5)
								l.Color = Palette.StatusAmber
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnGPUConfirm, "Confirm & Apply", true)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnGPUCancel, "Cancel", false)
							}),
						)
					})
				}),
			)
		} else if switchMsg != "" {
			msgCol := Palette.StatusGreen
			if switchErr {
				msgCol = Palette.StatusRed
			}
			rows = append(rows,
				layout.Rigid(divider),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, switchMsg)
						l.TextSize = unit.Sp(11.5)
						l.Color = msgCol
						return l.Layout(gtx)
					})
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func formatGPUDisplayStatus(g model.GPUDevice) (label, detail string, col color.NRGBA) {
	if g.AssignedVM != "" {
		vmName := strings.ReplaceAll(g.AssignedVM, "-", " ")
		if strings.EqualFold(g.AssignedVMState, "Running") {
			return "Passed to " + vmName, "Active in VM (Running)", Palette.StatusGreen
		}
		state := g.AssignedVMState
		if state == "" {
			state = "Shut off"
		}
		return "Assigned to " + vmName, "VFIO Passthrough · VM " + state, Palette.StatusGreen
	}
	if g.KernelDriver == "vfio-pci" || g.KernelDriver == "vfio_pci" {
		return "VFIO Passthrough", "Isolated · Ready for VM", Palette.StatusGreen
	}
	if len(g.AttachedDisplays) == 0 {
		if len(g.ConnectedOutputs) > 0 {
			return strings.Join(g.ConnectedOutputs, ", ") + " · Connected", "Monitor Hooked Up", Palette.StatusGreen
		}
		if g.IsDiscrete {
			return "No Monitor", "Idle · Free for Passthrough", Palette.TextDim
		}
		return "No Monitor", "No Display Attached", Palette.TextDim
	}

	if len(g.AttachedDisplays) == 1 {
		d := g.AttachedDisplays[0]
		lbl := d.Port + " · " + d.Status
		det := d.Name
		if d.Resolution != "" {
			if det != "" {
				det += " · " + d.Resolution
			} else {
				det = d.Resolution
			}
		}
		c := Palette.StatusGreen
		if d.Status == "Standby" {
			c = Palette.StatusAmber
		} else if d.Status != "Active" {
			c = Palette.StatusNeutral
		}
		return lbl, det, c
	}

	var ports []string
	anyActive := false
	for _, d := range g.AttachedDisplays {
		ports = append(ports, d.Port)
		if d.Status == "Active" {
			anyActive = true
		}
	}
	st := "Connected"
	c := Palette.StatusNeutral
	if anyActive {
		st = "Active"
		c = Palette.StatusGreen
	}
	return fmt.Sprintf("%d Monitors · %s", len(g.AttachedDisplays), st), strings.Join(ports, ", "), c
}

func (a *App) layoutHypervisorsList(gtx layout.Context, list []model.HypervisorEntry) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, h := range list {
			entry := h
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutHypervisorRow(gtx, entry)
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutHypervisorRow(gtx layout.Context, h model.HypervisorEntry) layout.Dimensions {
	dotCol := statusColor(h.ConflictLevel)
	if (h.OwnsRingMinus1 || h.Active) && h.ConflictLevel == "none" {
		dotCol = Palette.StatusGreen
	}

	var runningMods []string
	for _, d := range h.Drivers {
		if d.Running {
			runningMods = append(runningMods, strings.ReplaceAll(d.Name, "-", "_"))
		}
	}
	subtext := h.ConflictNote
	if len(runningMods) > 0 {
		if subtext != "" {
			subtext += " · Modules: " + strings.Join(runningMods, ", ")
		} else {
			subtext = "Modules: " + strings.Join(runningMods, ", ")
		}
	}

	return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconForHypervisor(h.ID), unit.Dp(36))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body1(a.theme, h.Name)
								l.TextSize = unit.Sp(13)
								l.Font.Weight = font.SemiBold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, h.Category)
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextDim
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, subtext)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, h.Mode, dotCol)
			}),
		)
	})
}

func (a *App) layoutFindingsPanel(gtx layout.Context, list []model.DiagnosticFinding) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, f := range list {
			item := f
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				col := statusColor(item.Severity)
				hint := item.ActionHint
				if hint == "" {
					hint = item.Detail
				}
				return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return statusLabel(gtx, a.theme, item.Title, col)
						}),
						layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, hint)
							l.TextSize = unit.Sp(11.5)
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) gpusSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget

	if len(rep.GPUs) == 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, "No PCIe or integrated graphics adapters were detected on this machine.")
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			})
		})
		return items
	}

	for _, g := range rep.GPUs {
		gpu := g
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutGPUCard(gtx, gpu)
		})
	}
	return items
}

func (a *App) layoutGPUCard(gtx layout.Context, g model.GPUDevice) layout.Dimensions {
	badgeTxt := "Integrated GPU"
	badgeFg := Palette.TextMuted
	badgeBg := Palette.SurfaceHover
	badgeBorder := Palette.Border

	switch {
	case g.VendorID == "":
		badgeTxt = "Virtual Adapter"
	case g.KernelDriver == "vfio-pci" || g.KernelDriver == "vfio_pci":
		badgeTxt = "VFIO Passthrough"
		if g.AssignedVM != "" {
			badgeTxt = "VFIO · " + strings.ReplaceAll(g.AssignedVM, "-", " ")
		}
		badgeFg = Palette.StatusGreen
		badgeBorder = withAlpha(Palette.StatusGreen, 0x55)
	case g.IsDiscrete && !g.IsPrimaryDisplay:
		badgeTxt = "Discrete · Passthrough Candidate"
		badgeFg = Palette.StatusGreen
		badgeBorder = withAlpha(Palette.StatusGreen, 0x55)
	case g.IsPrimaryDisplay && g.IsDiscrete:
		badgeTxt = "Discrete · Host Display"
		badgeFg = Palette.StatusAmber
		badgeBorder = withAlpha(Palette.StatusAmber, 0x55)
	case g.IsPrimaryDisplay:
		badgeTxt = "Integrated · Host Display"
	case g.IsDiscrete:
		badgeTxt = "Discrete GPU"
	}

	var metaParts []string
	if g.VRAMDisplay != "" {
		metaParts = append(metaParts, g.VRAMDisplay)
	}
	if g.KernelDriver != "" {
		drv := "Driver: " + strings.ReplaceAll(g.KernelDriver, "-", "_")
		if g.DriverVersion != "" {
			drv += " (" + g.DriverVersion + ")"
		}
		metaParts = append(metaParts, drv)
	} else {
		if g.WDDMVersion != "" {
			metaParts = append(metaParts, g.WDDMVersion)
		}
		if g.DriverVersion != "" {
			metaParts = append(metaParts, "Driver "+g.DriverVersion)
		}
	}
	if len(g.AttachedDisplays) > 0 {
		var dispStrs []string
		for _, d := range g.AttachedDisplays {
			s := d.Name + " (" + d.Port
			if d.Resolution != "" {
				s += " · " + d.Resolution
			}
			s += " · " + d.Status + ")"
			dispStrs = append(dispStrs, s)
		}
		metaParts = append(metaParts, "Monitor: "+strings.Join(dispStrs, ", "))
	} else if len(g.ConnectedOutputs) > 0 {
		metaParts = append(metaParts, "Active Output: "+strings.Join(g.ConnectedOutputs, ", "))
	}
	if len(g.ExternalPorts) > 0 {
		metaParts = append(metaParts, "Wired Ports: "+strings.Join(g.ExternalPorts, ", "))
	}
	meta := strings.Join(metaParts, " · ")

	var pciParts []string
	if g.VendorID != "" {
		pciParts = append(pciParts, fmt.Sprintf("PCI %s:%s", strings.ToLower(g.VendorID), strings.ToLower(g.DeviceID)))
	}
	if g.LocationPath != "" {
		pciParts = append(pciParts, "Slot "+g.LocationPath)
	}
	if len(g.CompanionDevices) > 0 {
		pciParts = append(pciParts, "Companion "+strings.Join(g.CompanionDevices, ", "))
	}
	pci := strings.Join(pciParts, " · ")
	if pci == "" {
		pci = "Software / Virtual Display Device"
	}

	readinessCol := func(gtx layout.Context, chk model.PassthroughCheck) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, chk.Label)
				l.TextSize = unit.Sp(11)
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, chk.Status, statusColor(chk.Status))
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, chk.Reason)
				l.TextSize = unit.Sp(11)
				l.Color = Palette.TextDim
				return l.Layout(gtx)
			}),
		)
	}

	checks := g.Readiness.Checks
	if len(checks) == 0 && g.Readiness.GPUPStatus != "" {
		checks = []model.PassthroughCheck{
			{Label: "Hyper V GPU P", Status: strings.ReplaceAll(g.Readiness.GPUPStatus, "-", " "), Reason: g.Readiness.GPUPReason},
			{Label: "Hyper V DDA", Status: g.Readiness.DDAStatus, Reason: g.Readiness.DDAReason},
			{Label: "WSL 2 GPU", Status: g.Readiness.WSL2Status, Reason: g.Readiness.WSL2Reason},
		}
	}

	var checkFlex []layout.FlexChild
	for i, c := range checks {
		chk := c
		if i > 0 {
			checkFlex = append(checkFlex, layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout))
		}
		checkFlex = append(checkFlex, layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return readinessCol(gtx, chk)
		}))
	}

	cleanName := strings.ReplaceAll(g.Name, "-", " ")

	return panel(gtx, layout.UniformInset(unit.Dp(16)), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconForGPUVendor(g.VendorKey), unit.Dp(52))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.H6(a.theme, cleanName)
										l.TextSize = unit.Sp(15)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextPrimary
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, badgeTxt, badgeFg, badgeBg, badgeBorder)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, meta)
								l.TextSize = unit.Sp(11.5)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, pci)
								l.TextSize = unit.Sp(10.5)
								l.Color = Palette.TextDim
								return l.Layout(gtx)
							}),
						)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			layout.Rigid(divider),
			layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, checkFlex...)
			}),
		)
	})
}

func (a *App) iommuSections(rep *model.SystemReport) []layout.Widget {
	if strings.EqualFold(rep.Host.OS, "windows") {
		return a.windowsVirtDMASections(rep)
	}

	var items []layout.Widget

	if !rep.IOMMU.Applicable {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, "Bootloader IOMMU kernel configuration applies to Linux hosts. Enable Intel VT d or AMD IOMMU in UEFI BIOS.")
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			})
		})
		return items
	}

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return a.layoutIOMMUControlCard(gtx, rep)
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Installed Kernels & Boot Entries (%d)", len(rep.IOMMU.Kernels)))
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			if len(rep.IOMMU.Kernels) == 0 {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, "No installed kernels discovered in /usr/lib/modules.")
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				})
			}

			var rows []layout.FlexChild
			for i, k := range rep.IOMMU.Kernels {
				entry := k
				if i > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutKernelIOMMURow(gtx, entry)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	return items
}

func (a *App) layoutIOMMUControlCard(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	info := rep.IOMMU
	a.mu.RLock()
	applying := a.iommuApplying
	statusMsg := a.iommuMsg
	isErr := a.iommuErr
	pendingIOMMU := a.pendingIOMMU
	pendingPreview := a.pendingIOMMUPreview
	a.mu.RUnlock()

	activeByDefault := info.RuntimeActive && !info.ConfiguredGlobal && !info.NeedsReboot

	badgeText := "Inactive"
	badgeCol := Palette.StatusAmber
	summary := fmt.Sprintf("IOMMU is currently inactive. Click Enable IOMMU to add '%s' to %s via Polkit (creates a backup automatically).", info.RecommendedFlags, info.ConfigPath)

	switch {
	case activeByDefault:
		badgeText = fmt.Sprintf("Active (%d Groups)", info.GroupCount)
		badgeCol = Palette.StatusGreen
		summary = fmt.Sprintf("Active by default (%d isolation groups); flags not set in boot config (%s).", info.GroupCount, info.ConfigPath)
	case info.RuntimeActive && !info.NeedsReboot:
		badgeText = fmt.Sprintf("Active (%d Groups)", info.GroupCount)
		badgeCol = Palette.StatusGreen
		summary = fmt.Sprintf("IOMMU is active at runtime with %d isolation groups ready for VFIO PCIe passthrough.", info.GroupCount)
	case info.ConfiguredGlobal && !info.RuntimeActive:
		badgeText = "Configured (Reboot Required)"
		badgeCol = Palette.StatusAmber
		summary = fmt.Sprintf("IOMMU flags are written in %s. Reboot your machine and verify VT d / IOMMU is enabled in UEFI BIOS.", info.ConfigPath)
	case !info.ConfiguredGlobal && info.RuntimeActive:
		if info.DefaultOn && !info.ExplicitlyDisabled {
			badgeText = "Default Mode (Reboot Required)"
			badgeCol = Palette.StatusAmber
			summary = fmt.Sprintf("Explicit IOMMU boot flags were removed from %s. Reboot to return to kernel default IOMMU mode.", info.ConfigPath)
		} else {
			badgeText = "Disabled (Reboot Required)"
			badgeCol = Palette.StatusAmber
			summary = fmt.Sprintf("IOMMU flags were removed from %s. Reboot to apply the change.", info.ConfigPath)
		}
	}

	title := info.CPUPlatform
	if info.BootManager != "" {
		title += " · " + info.BootManager
	}

	updateLbl := info.UpdateCommand
	if updateLbl == "" {
		updateLbl = "None"
	}
	cfgLbl := info.ConfigPath
	if cfgLbl == "" {
		cfgLbl = "Not Detected"
	}

	return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconAppLogo, unit.Dp(48))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "IOMMU & BOOTLOADER CONTROL")
										l.TextSize = unit.Sp(10.5)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return statusLabel(gtx, a.theme, badgeText, badgeCol)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.H5(a.theme, title)
								l.TextSize = unit.Sp(18)
								l.Font.Weight = font.Bold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, summary)
								l.TextSize = unit.Sp(11.5)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if !info.CanModify {
							return layout.Dimensions{}
						}
						if info.ConfiguredGlobal {
							lbl := "Disable IOMMU"
							if info.DefaultOn {
								lbl = "Remove Boot Flags"
							}
							if applying {
								lbl = "Applying..."
							}
							return flatButton(gtx, a.theme, &a.btnIOMMUOff, lbl, false)
						}
						if activeByDefault || (info.DefaultOn && info.RuntimeActive && !info.ExplicitlyDisabled) {
							lbl := "Add Boot Flags"
							if applying {
								lbl = "Applying..."
							}
							return flatButton(gtx, a.theme, &a.btnIOMMUOn, lbl, false)
						}
						lbl := "Enable IOMMU"
						if applying {
							lbl = "Applying..."
						}
						return flatButton(gtx, a.theme, &a.btnIOMMUOn, lbl, true)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(14)}.Layout),
			layout.Rigid(divider),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Flexed(0.9, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Boot Manager", info.BootManager, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Config File", cfgLbl, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.15, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "IOMMU Parameters", info.RecommendedFlags, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(0.95, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Update Tool", updateLbl, Palette.TextPrimary)
					}),
				)
			}),
		}

		if pendingIOMMU && pendingPreview != "" {
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, pendingPreview)
							l.TextSize = unit.Sp(11.5)
							l.Color = Palette.StatusAmber
							return l.Layout(gtx)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return flatButton(gtx, a.theme, &a.btnIOMMUConfirm, "Confirm & Apply", true)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return flatButton(gtx, a.theme, &a.btnIOMMUCancel, "Cancel", false)
						}),
					)
				}),
			)
		} else if statusMsg != "" {
			msgCol := Palette.StatusGreen
			if isErr {
				msgCol = Palette.StatusRed
			}
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, statusMsg)
					l.TextSize = unit.Sp(11.5)
					l.Color = msgCol
					return l.Layout(gtx)
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (a *App) layoutKernelIOMMURow(gtx layout.Context, k model.KernelBootEntry) layout.Dimensions {
	flagsTxt := k.IOMMUFlags
	if flagsTxt == "" {
		if k.IOMMUStatus == "Active (Default)" || k.IOMMUStatus == "Default (No Boot Flags)" {
			flagsTxt = "Active by default; flags not set in boot config"
		} else {
			flagsTxt = "No IOMMU flags configured"
		}
	}
	sub := k.Version
	if k.BootManager != "" {
		sub += " · " + k.BootManager
	}
	if k.ConfigSource != "" {
		sub += " (" + k.ConfigSource + ")"
	}

	stCol := statusColor(k.IOMMUStatus)
	if k.IOMMUStatus == "Disabled" {
		stCol = Palette.StatusNeutral
	}

	return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconWSL, unit.Dp(34))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body1(a.theme, k.Name)
								l.TextSize = unit.Sp(13)
								l.Font.Weight = font.SemiBold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								if !k.IsRunning {
									return layout.Dimensions{}
								}
								return layout.Inset{Left: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
									return pillBadge(gtx, a.theme, "Running", Palette.StatusGreen, Palette.SurfaceHover, withAlpha(Palette.StatusGreen, 0x55))
								})
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, sub)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
			layout.Flexed(0.65, func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, flagsTxt)
				l.TextSize = unit.Sp(11)
				if k.IOMMUFlags != "" {
					l.Color = Palette.TextBody
				} else {
					l.Color = Palette.TextDim
				}
				return l.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, k.IOMMUStatus, stCol)
			}),
		)
	})
}

type windowsVirtRow struct {
	icon     assets.IconKey
	title    string
	subtitle string
	status   string
	color    color.NRGBA
}

func (a *App) windowsVirtDMASections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return a.layoutWindowsVirtDMACard(gtx, rep)
	})

	vbs := rep.Control.VBS
	isGuest := rep.Control.ControllerID == "nested"

	// Hardware Virtualization & DMA Protection checks
	cpuTech := strings.ReplaceAll(rep.CPU.VirtualizationTech, "-", " ")
	if cpuTech == "" {
		cpuTech = "CPU Hardware Virtualization"
	}
	cpuStatus := "Not Detected"
	cpuCol := Palette.StatusAmber
	cpuSub := "Enable Intel VT x or AMD V (SVM) in UEFI BIOS for Hyper V and WSL 2."
	if rep.CPU.VirtualizationCapable {
		cpuStatus = "Supported"
		cpuCol = Palette.StatusGreen
		cpuSub = "Hardware virtualization extensions detected on " + strings.ReplaceAll(rep.CPU.BrandName, "-", " ") + "."
	}
	if rep.CPUID.HypervisorPresent && rep.CPUID.HyperVRootPartition {
		cpuStatus = "Active"
		cpuCol = Palette.StatusGreen
		cpuSub = "Hyper V root partition owns hardware virtualization extensions."
	} else if isGuest {
		cpuStatus = "Guest VM"
		cpuCol = Palette.StatusAmber
		cpuSub = fmt.Sprintf("Running inside a virtual machine (%s). Enable nested virtualization on the host if needed.", strings.TrimSpace(rep.CPUID.VendorID))
	}

	dmaStatus := "Not Reported"
	dmaCol := Palette.StatusAmber
	dmaSub := strings.ReplaceAll(rep.CPU.IOMMUDetail, "-", " ")
	if vbs.DMAProtectionAvailable || rep.CPU.IOMMUAvailable {
		dmaStatus = "Active"
		dmaCol = Palette.StatusGreen
		if dmaSub == "" {
			dmaSub = "Kernel DMA Protection (IOMMU) is active via Win32_DeviceGuard."
		}
	} else if isGuest {
		dmaStatus = "Host Managed"
		dmaCol = Palette.StatusNeutral
		dmaSub = "PCIe IOMMU isolation is managed by the bare metal hypervisor host."
	}

	vbsStatus := strings.ReplaceAll(vbs.StatusLabel, "-", " ")
	if vbsStatus == "" {
		vbsStatus = "Unknown"
	}
	vbsCol := Palette.StatusNeutral
	switch vbs.StatusCode {
	case 2:
		vbsCol = Palette.StatusGreen
	case 1:
		vbsCol = Palette.StatusAmber
	}
	vbsSub := "Core Isolation / Virtualization Based Security is off."
	if len(vbs.SecurityServicesRunning) > 0 {
		vbsSub = "Running services: " + strings.ReplaceAll(strings.Join(vbs.SecurityServicesRunning, ", "), "-", " ")
	} else if len(vbs.SecurityServicesConfigured) > 0 {
		vbsSub = "Configured services: " + strings.ReplaceAll(strings.Join(vbs.SecurityServicesConfigured, ", "), "-", " ")
	} else if vbs.StatusCode == 2 {
		vbsSub = "VBS is active and protecting kernel memory."
	} else if vbs.RegistryEnabled {
		vbsSub = "Enabled in Registry (reboot or compatible firmware required)."
	}

	hvciRunning := false
	for _, svc := range vbs.SecurityServicesRunning {
		if strings.Contains(strings.ToLower(svc), "hvci") || strings.Contains(strings.ToLower(svc), "code integrity") {
			hvciRunning = true
			break
		}
	}
	hvciStatus := "Disabled"
	hvciCol := Palette.StatusNeutral
	hvciSub := "Hypervisor protected Code Integrity (Memory Integrity) is disabled."
	if hvciRunning {
		hvciStatus = "Running"
		hvciCol = Palette.StatusGreen
		hvciSub = "Hypervisor protected Code Integrity is actively enforcing signed kernel pages."
	} else if vbs.HVCIEnabled {
		hvciStatus = "Configured"
		hvciCol = Palette.StatusAmber
		hvciSub = "Memory Integrity is enabled in Registry but not currently running."
	}

	fw := rep.Host.FirmwareType
	if fw == "" {
		fw = "Unknown"
	}
	sb := rep.Host.SecureBootState
	if sb == "" {
		sb = "Unavailable"
	}
	sbStatus := "Secure Boot " + sb
	sbCol := Palette.StatusNeutral
	switch sb {
	case "Enabled":
		sbCol = Palette.StatusGreen
	case "Disabled":
		sbCol = Palette.StatusAmber
	}
	sbSub := fmt.Sprintf("Firmware: %s · Boot Manager: %s", fw, rep.Host.BootManager)

	cpuidStatus := "Bare Metal"
	cpuidCol := Palette.StatusNeutral
	cpuidSub := "No Ring 1 hypervisor active; Windows has direct bare metal hardware access."
	if rep.CPUID.HypervisorPresent {
		vendor := strings.TrimSpace(rep.CPUID.VendorID)
		if vendor == "" {
			vendor = "Unknown"
		}
		cpuidStatus = "Active"
		cpuidCol = Palette.StatusGreen
		if isGuest {
			cpuidCol = Palette.StatusAmber
			cpuidSub = fmt.Sprintf("CPUID hypervisor bit set (%s). Windows is running as a guest VM.", vendor)
		} else {
			cpuidSub = fmt.Sprintf("CPUID hypervisor bit set (%s). Ring 1 virtualization layer is active.", vendor)
		}
	}

	cpuIcon := assets.IconBareMetal
	if strings.EqualFold(rep.CPU.Vendor, "GenuineIntel") {
		cpuIcon = assets.IconGPUIntel
	} else if strings.EqualFold(rep.CPU.Vendor, "AuthenticAMD") {
		cpuIcon = assets.IconGPUAMD
	}
	cpuidIcon := assets.IconBareMetal
	if rep.CPUID.HypervisorPresent && rep.CPUID.HyperVRootPartition {
		cpuidIcon = assets.IconHyperV
	}

	checks := []windowsVirtRow{
		{icon: cpuIcon, title: cpuTech, subtitle: cpuSub, status: cpuStatus, color: cpuCol},
		{icon: assets.IconDMA, title: "Kernel DMA Protection (IOMMU)", subtitle: dmaSub, status: dmaStatus, color: dmaCol},
		{icon: assets.IconVBS, title: "Virtualization Based Security (VBS)", subtitle: vbsSub, status: vbsStatus, color: vbsCol},
		{icon: assets.IconHyperV, title: "Memory Integrity (HVCI)", subtitle: hvciSub, status: hvciStatus, color: hvciCol},
		{icon: assets.IconUEFI, title: "UEFI Firmware & Secure Boot", subtitle: sbSub, status: sbStatus, color: sbCol},
		{icon: cpuidIcon, title: "Ring 1 Hypervisor (CPUID)", subtitle: cpuidSub, status: cpuidStatus, color: cpuidCol},
	}

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, "Hardware Virtualization & DMA Protection")
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			var rows []layout.FlexChild
			for i, c := range checks {
				row := c
				if i > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutWindowsVirtCheckRow(gtx, row)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	// Hardware Security Properties (Win32_DeviceGuard) breakdown
	availSet := make(map[string]bool, len(vbs.AvailableSecurityProperties))
	for _, prop := range vbs.AvailableSecurityProperties {
		availSet[prop] = true
	}
	type secPropSpec struct {
		name string
		desc string
		icon assets.IconKey
	}
	allSecProps := []secPropSpec{
		{name: "Base Virtualization Support", desc: "CPU virtualization extensions (VT x / AMD V) and Second Level Address Translation (SLAT).", icon: cpuIcon},
		{name: "Secure Boot", desc: "Cryptographic UEFI firmware verification of the Windows boot chain.", icon: assets.IconUEFI},
		{name: "DMA Protection (IOMMU)", desc: "Hardware PCIe DMA remapping preventing unauthorized device memory access.", icon: assets.IconDMA},
		{name: "Secure Memory Overwrite", desc: "Firmware Memory Overwrite Request (MOR) clearing RAM across warm reboots.", icon: assets.IconBareMetal},
		{name: "UEFI Code Readonly", desc: "Locks UEFI runtime services executable memory pages as read only.", icon: assets.IconUEFI},
		{name: "SMM Security Mitigations", desc: "System Management Mode firmware isolation and memory protection.", icon: assets.IconUEFI},
		{name: "Mode Based Execution Control (MBEC)", desc: "Hardware page execution control accelerating Hypervisor protected Code Integrity.", icon: assets.IconBareMetal},
		{name: "APIC Virtualization", desc: "Hardware interrupt controller virtualization acceleration (Intel APICv / AMD AVIC).", icon: assets.IconBareMetal},
	}

	var propRows []windowsVirtRow
	for _, sp := range allSecProps {
		if availSet[sp.name] {
			propRows = append(propRows, windowsVirtRow{
				icon:     sp.icon,
				title:    sp.name,
				subtitle: sp.desc,
				status:   "Available",
				color:    Palette.StatusGreen,
			})
		}
	}
	for _, sp := range allSecProps {
		if !availSet[sp.name] {
			propRows = append(propRows, windowsVirtRow{
				icon:     sp.icon,
				title:    sp.name,
				subtitle: sp.desc,
				status:   "Not Available",
				color:    Palette.StatusNeutral,
			})
		}
	}

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Hardware Security Properties (%d / %d Available)", len(vbs.AvailableSecurityProperties), len(allSecProps)))
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			var rows []layout.FlexChild
			for i, p := range propRows {
				row := p
				if i > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutWindowsVirtCheckRow(gtx, row)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	// Windows Optional Features table
	feats := rep.Control.OptionalFeatures
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Windows Virtualization Features (%d)", len(feats)))
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			if len(feats) == 0 {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, "No Windows virtualization optional features reported by WMI (Win32_OptionalFeature).")
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				})
			}

			var rows []layout.FlexChild
			for i, f := range feats {
				feat := f
				if i > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				stCol := Palette.StatusNeutral
				if strings.EqualFold(feat.State, "Enabled") {
					stCol = Palette.StatusGreen
				}
				row := windowsVirtRow{
					icon:     assets.IconHyperV,
					title:    strings.ReplaceAll(feat.DisplayName, "-", " "),
					subtitle: "Feature ID: " + feat.Name,
					status:   feat.State,
					color:    stCol,
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutWindowsVirtCheckRow(gtx, row)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	return items
}

func (a *App) layoutWindowsVirtDMACard(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	vbs := rep.Control.VBS
	isGuest := rep.Control.ControllerID == "nested"

	badgeText := "BIOS Virt Ready"
	badgeCol := Palette.StatusGreen
	summary := "Hardware virtualization is available on this Windows host. Enable Hyper V or Virtual Machine Platform for WSL 2 and GPU P."

	switch {
	case isGuest:
		vendor := strings.TrimSpace(rep.CPUID.VendorID)
		if vendor == "" {
			vendor = "Hypervisor"
		}
		badgeText = "Guest VM (" + vendor + ")"
		badgeCol = Palette.StatusAmber
		summary = "Windows is running inside a virtual machine. IOMMU / PCIe passthrough is controlled by the bare metal host; nested virtualization and VBS depend on host VM settings."
	case vbs.DMAProtectionAvailable && vbs.StatusCode == 2:
		badgeText = "DMA & VBS Active"
		badgeCol = Palette.StatusGreen
		summary = "Kernel DMA Protection (IOMMU) and Virtualization Based Security are active on this Windows host."
	case vbs.DMAProtectionAvailable:
		badgeText = "DMA Protection Active"
		badgeCol = Palette.StatusGreen
		summary = "Kernel DMA Protection (IOMMU / VT d / AMD Vi) is active and reported by Windows Device Guard."
	case rep.CPUID.HypervisorPresent && rep.CPUID.HyperVRootPartition:
		badgeText = "Hyper V Active"
		badgeCol = Palette.StatusGreen
		summary = "Windows Hyper V Ring 1 hypervisor is active for WSL 2, GPU P, and Hyper V virtual machines."
	case !rep.CPU.VirtualizationCapable:
		badgeText = "Check UEFI BIOS"
		badgeCol = Palette.StatusAmber
		summary = "Hardware virtualization extensions were not detected. Enable Intel VT x / VT d or AMD V / IOMMU in UEFI BIOS."
	}

	if !rep.Host.IsElevated {
		summary += " Launch as Administrator to inspect BCD hypervisorlaunchtype and live Hyper V VMs."
	}

	platform := "Intel VT d & DMA Protection"
	if strings.EqualFold(rep.CPU.Vendor, "AuthenticAMD") {
		platform = "AMD Vi & DMA Protection"
	}
	title := platform + " · " + rep.Host.BootManager

	dmaKV := "Not Reported"
	if vbs.DMAProtectionAvailable || rep.CPU.IOMMUAvailable {
		dmaKV = "Active (IOMMU)"
	} else if isGuest {
		dmaKV = "Host Managed"
	}

	vbsKV := strings.ReplaceAll(vbs.StatusLabel, "-", " ")
	if vbsKV == "" {
		vbsKV = "Unknown"
	}

	fw := rep.Host.FirmwareType
	if fw == "" {
		fw = "Unknown"
	}
	sb := rep.Host.SecureBootState
	if sb == "" {
		sb = "Unavailable"
	}
	fwKV := fw + " · Secure Boot " + sb

	bcdKV := rep.Control.BCDLaunchType
	if bcdKV == "" {
		if !rep.Host.IsElevated {
			bcdKV = "Admin Required"
		} else {
			bcdKV = "Unknown"
		}
	}

	return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconHyperV, unit.Dp(48))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "WINDOWS VIRTUALIZATION & DMA PROTECTION")
										l.TextSize = unit.Sp(10.5)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return statusLabel(gtx, a.theme, badgeText, badgeCol)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.H5(a.theme, title)
								l.TextSize = unit.Sp(18)
								l.Font.Weight = font.Bold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, summary)
								l.TextSize = unit.Sp(11.5)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
						)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(14)}.Layout),
			layout.Rigid(divider),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Flexed(1.0, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Kernel DMA / IOMMU", dmaKV, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.0, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "VBS / Core Isolation", vbsKV, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.15, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Firmware & Secure Boot", fwKV, Palette.TextPrimary)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(0.95, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Hypervisor Boot (BCD)", bcdKV, Palette.TextPrimary)
					}),
				)
			}),
		)
	})
}

func (a *App) layoutWindowsVirtCheckRow(gtx layout.Context, row windowsVirtRow) layout.Dimensions {
	return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, row.icon, unit.Dp(34))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body1(a.theme, row.title)
						l.TextSize = unit.Sp(13)
						l.Font.Weight = font.SemiBold
						l.Color = Palette.TextPrimary
						return l.Layout(gtx)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, row.subtitle)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, row.status, row.color)
			}),
		)
	})
}

func (a *App) vmsSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget
	isLinux := strings.EqualFold(rep.Host.OS, "linux")

	allVMs := make([]model.VirtualMachine, 0, len(rep.Type1VMs)+len(rep.OtherVMs))
	allVMs = append(allVMs, rep.Type1VMs...)
	allVMs = append(allVMs, rep.OtherVMs...)

	if len(a.vmRowClicks) < len(allVMs) {
		extra := make([]widget.Clickable, len(allVMs)-len(a.vmRowClicks))
		a.vmRowClicks = append(a.vmRowClicks, extra...)
	}
	if len(a.vmExpandAnim) < len(allVMs) {
		extra := make([]float32, len(allVMs)-len(a.vmExpandAnim))
		a.vmExpandAnim = append(a.vmExpandAnim, extra...)
	}
	if a.selectedVM >= len(allVMs) {
		a.selectedVM = -1
	}

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Virtual Machines (%d)", len(allVMs)))
	})

	// Single-open animated accordion VM list
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		a.stepVMAnimations(gtx, len(allVMs))
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(8), Right: unit.Dp(8)}, func(gtx layout.Context) layout.Dimensions {
			if len(allVMs) == 0 {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					msg := "No Virt Manager, QEMU/KVM, Libvirt, Proxmox, or VirtualBox virtual machines detected on this host."
					if !isLinux {
						msg = "No Hyper V, WSL 2, VMware, or VirtualBox virtual machines found."
						if !rep.Host.IsElevated {
							msg += " Run as Administrator to enumerate Hyper V VMs."
						}
					}
					l := material.Body2(a.theme, msg)
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				})
			}

			var rows []layout.FlexChild
			for i, vm := range allVMs {
				idx := i
				v := vm
				selected := idx == a.selectedVM
				anim := a.vmExpandAnim[idx]
				if idx > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutVMRow(gtx, rep, allVMs, v, &a.vmRowClicks[idx], selected, anim)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	// Only display WSL 2 Runtime card on Windows when WSL is installed
	if !isLinux && rep.WSL.Installed {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "WSL 2 Runtime")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(14)), func(gtx layout.Context) layout.Dimensions {
				status := "Needs Active Hypervisor"
				dot := Palette.StatusAmber
				if rep.WSL.GPUReady {
					status = "GPU Ready (/dev/dxg)"
					dot = Palette.StatusGreen
				}
				detail := rep.WSL.Notes
				if rep.WSL.KernelVersion != "" {
					detail = fmt.Sprintf("Kernel %s · WSLg %s · %s", rep.WSL.KernelVersion, rep.WSL.WSLgVersion, rep.WSL.Notes)
				}
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconWSL, unit.Dp(36))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body1(a.theme, "Windows Subsystem for Linux 2")
								l.TextSize = unit.Sp(13)
								l.Font.Weight = font.SemiBold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, detail)
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return statusLabel(gtx, a.theme, status, dot)
					}),
				)
			})
		})
	}

	return items
}

func (a *App) stepVMAnimations(gtx layout.Context, count int) {
	const animDuration = 200 * time.Millisecond
	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	var dt float32
	if !a.vmLastAnim.IsZero() {
		elapsed := now.Sub(a.vmLastAnim)
		if elapsed > 50*time.Millisecond {
			elapsed = 50 * time.Millisecond
		}
		if elapsed > 0 {
			dt = float32(elapsed) / float32(animDuration)
		}
	}

	animating := false
	for i := count; i < len(a.vmExpandAnim); i++ {
		a.vmExpandAnim[i] = 0
	}
	for i := 0; i < count && i < len(a.vmExpandAnim); i++ {
		target := float32(0)
		if i == a.selectedVM {
			target = 1
		}
		cur := a.vmExpandAnim[i]
		if cur == target {
			continue
		}
		step := dt
		if step == 0 {
			if a.vmLastAnim.IsZero() {
				// First frame of a new transition: schedule next frame immediately
				animating = true
				continue
			}
			// Fallback step if frame clock didn't advance (e.g. headless render)
			step = float32(16*time.Millisecond) / float32(animDuration)
		}
		if cur < target {
			cur += step
			if cur > target {
				cur = target
			}
		} else {
			cur -= step
			if cur < target {
				cur = target
			}
		}
		a.vmExpandAnim[i] = cur
		if cur != target {
			animating = true
		}
	}

	if animating {
		a.vmLastAnim = now
		gtx.Execute(op.InvalidateCmd{})
	} else {
		a.vmLastAnim = time.Time{}
	}
}

func (a *App) layoutVMRow(gtx layout.Context, rep *model.SystemReport, allVMs []model.VirtualMachine, vm model.VirtualMachine, clk *widget.Clickable, selected bool, anim float32) layout.Dimensions {
	dot := Palette.StatusNeutral
	if strings.EqualFold(vm.State, "Running") {
		dot = Palette.StatusGreen
	}
	var parts []string
	parts = append(parts, strings.ReplaceAll(vm.Hypervisor, "-", " "))
	if vm.VCPUs > 0 {
		parts = append(parts, fmt.Sprintf("%d vCPUs", vm.VCPUs))
	}
	if vm.MemoryMB > 0 {
		parts = append(parts, formatVMMemory(vm.MemoryMB))
	}
	if vm.Firmware != "" {
		parts = append(parts, vm.Firmware)
	}
	if vm.GPUAttachmentMode != "" && vm.GPUAttachmentMode != "None" {
		parts = append(parts, "GPU: "+strings.ReplaceAll(vm.GPUAttachmentMode, "-", " "))
	}
	meta := strings.Join(parts, " · ")

	bg := color.NRGBA{}
	border := color.NRGBA{}
	if selected {
		bg = Palette.SurfaceHover
		border = Palette.Border
	} else if clk.Hovered() {
		bg = rgb(0x19, 0x19, 0x19)
	}

	chevron := ">"
	if selected {
		chevron = "v"
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return flatBox(gtx, bg, border, unit.Dp(6), layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10), Left: unit.Dp(10), Right: unit.Dp(10)}, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconForHypervisor(vm.HypervisorID), unit.Dp(36))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body1(a.theme, strings.ReplaceAll(vm.Name, "-", " "))
									l.TextSize = unit.Sp(13)
									l.Font.Weight = font.SemiBold
									l.Color = Palette.TextPrimary
									return l.Layout(gtx)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, meta)
									l.TextSize = unit.Sp(11)
									l.Color = Palette.TextMuted
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return statusLabel(gtx, a.theme, vm.State, dot)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, chevron)
							l.TextSize = unit.Sp(12)
							l.Font.Weight = font.Bold
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						}),
					)
				})
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if anim <= 0.001 {
				return layout.Dimensions{}
			}
			// Ease-out cubic curve for smooth drop-down expansion & collapse
			inv := 1 - anim
			ease := 1 - inv*inv*inv

			macro := op.Record(gtx.Ops)
			dims := a.layoutVMInlineDetails(gtx, rep, allVMs, vm)
			call := macro.Stop()

			visibleH := int(float32(dims.Size.Y) * ease)
			if visibleH <= 0 {
				return layout.Dimensions{}
			}
			stack := clip.Rect{Max: image.Pt(dims.Size.X, visibleH)}.Push(gtx.Ops)
			call.Add(gtx.Ops)
			stack.Pop()
			return layout.Dimensions{Size: image.Pt(dims.Size.X, visibleH)}
		}),
	)
}

func (a *App) layoutVMInlineDetails(gtx layout.Context, rep *model.SystemReport, allVMs []model.VirtualMachine, vm model.VirtualMachine) layout.Dimensions {
	vcpuVal := "Unknown"
	if vm.VCPUs > 0 {
		vcpuVal = fmt.Sprintf("%d vCPUs", vm.VCPUs)
		if vm.CPUModel != "" {
			vcpuVal += " (" + vm.CPUModel + ")"
		}
	}
	memVal := "Unknown"
	if vm.MemoryMB > 0 {
		memVal = formatVMMemory(vm.MemoryMB)
	}
	fwVal := vm.Firmware
	if vm.Machine != "" {
		if fwVal != "" {
			fwVal += " · " + vm.Machine
		} else {
			fwVal = vm.Machine
		}
	}
	if fwVal == "" {
		fwVal = vm.Type
	}

	gpuVal := vm.GPUAttachmentMode
	if gpuVal == "" {
		gpuVal = "None"
	}
	gpuCol := Palette.TextPrimary
	if vm.GPUAttached {
		gpuCol = Palette.StatusGreen
	}

	connParts := []string{}
	if vm.ConnectionURI != "" {
		connParts = append(connParts, vm.ConnectionURI)
	}
	if vm.Arch != "" {
		connParts = append(connParts, vm.Arch)
	}
	if vm.Autostart {
		connParts = append(connParts, "Autostart On")
	} else {
		connParts = append(connParts, "Autostart Off")
	}

	detailRow := func(label, val string) layout.FlexChild {
		return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						cGtx := gtx
						cGtx.Constraints.Min.X = gtx.Dp(unit.Dp(170))
						cGtx.Constraints.Max.X = gtx.Dp(unit.Dp(170))
						l := material.Body2(a.theme, label)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(cGtx)
					}),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, val)
						l.TextSize = unit.Sp(11.5)
						l.Color = Palette.TextBody
						return l.Layout(gtx)
					}),
				)
			})
		})
	}

	return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(10), Left: unit.Dp(10), Right: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return flatBox(gtx, rgb(0x0E, 0x0E, 0x0E), Palette.Border, unit.Dp(6), layout.UniformInset(unit.Dp(14)), func(gtx layout.Context) layout.Dimensions {
			children := []layout.FlexChild{
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "vCPUs & Model", vcpuVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(0.85, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "Memory", memVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "Firmware & Machine", fwVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "GPU / Display", gpuVal, gpuCol)
						}),
					)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
			}

			if len(connParts) > 0 {
				children = append(children, detailRow("Connection & Boot", strings.Join(connParts, " · ")))
			}

			disksVal := "None"
			if len(vm.Disks) > 0 {
				disksVal = strings.Join(vm.Disks, "\n")
			}
			children = append(children, detailRow("Storage Disks", disksVal))

			netsVal := "None"
			if len(vm.Networks) > 0 {
				netsVal = strings.Join(vm.Networks, ", ")
			}
			children = append(children, detailRow("Network Interfaces", netsVal))

			pciVal := "None attached (no VFIO hostdev in XML)"
			if len(vm.PCIDevices) > 0 {
				pciVal = strings.Join(vm.PCIDevices, ", ")
			}
			children = append(children, detailRow("PCIe Passthrough", pciVal))

			if vm.ID != "" {
				children = append(children, detailRow("VM UUID", vm.ID))
			}
			if vm.Notes != "" {
				children = append(children, detailRow("Notes", vm.Notes))
			}

			// PCIe GPU Passthrough controls for Linux Libvirt / Virt Manager VMs
			isLibvirt := strings.EqualFold(rep.Host.OS, "linux") && (vm.HypervisorID == "virtmgr" || vm.HypervisorID == "kvm")
			if isLibvirt && len(rep.GPUs) > 0 {
				if len(a.vmPCIBtns) < len(rep.GPUs) {
					extra := make([]widget.Clickable, len(rep.GPUs)-len(a.vmPCIBtns))
					a.vmPCIBtns = append(a.vmPCIBtns, extra...)
				}
				a.mu.RLock()
				pciBusy := a.vmPCIBusy
				pciBusyGPU := a.vmPCIBusyGPU
				pciMsg := a.vmPCIMsg
				pciErr := a.vmPCIErr
				a.mu.RUnlock()

				children = append(children,
					layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
					layout.Rigid(divider),
					layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, "GPU PCIe Passthrough")
						l.TextSize = unit.Sp(11.5)
						l.Font.Weight = font.SemiBold
						l.Color = Palette.TextPrimary
						return l.Layout(gtx)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
				)

				for gi, g := range rep.GPUs {
					gIdx := gi
					gpu := g
					if gpu.LocationPath == "" {
						continue
					}
					attachedHere := vmHasPCIDevice(vm, gpu.LocationPath)
					otherVM := findOtherVMWithPCIDevice(allVMs, vm.Name, gpu.LocationPath)
					isVFIO := gpu.KernelDriver == "vfio-pci" || gpu.KernelDriver == "vfio_pci"
					cleanGPU := strings.ReplaceAll(gpu.Name, "-", " ")

					children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							rowItems := []layout.FlexChild{
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return iconBox(gtx, assets.IconForGPUVendor(gpu.VendorKey), unit.Dp(26))
								}),
								layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
								layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											l := material.Body2(a.theme, cleanGPU)
											l.TextSize = unit.Sp(12)
											l.Font.Weight = font.SemiBold
											l.Color = Palette.TextPrimary
											return l.Layout(gtx)
										}),
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											drv := strings.ReplaceAll(gpu.KernelDriver, "-", "_")
											sub := gpu.LocationPath
											if drv != "" {
												sub += " · " + drv
											}
											l := material.Body2(a.theme, sub)
											l.TextSize = unit.Sp(10.5)
											l.Color = Palette.TextMuted
											return l.Layout(gtx)
										}),
									)
								}),
								layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
							}

							switch {
							case attachedHere:
								btnLbl := "Detach GPU"
								if pciBusy && pciBusyGPU == gIdx {
									btnLbl = "Detaching..."
								}
								rowItems = append(rowItems,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, "Attached", Palette.StatusGreen, rgb(0x0E, 0x1F, 0x14), rgb(0x1E, 0x4D, 0x2E))
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return flatButton(gtx, a.theme, &a.vmPCIBtns[gIdx], btnLbl, false)
									}),
								)
							case otherVM != "":
								rowItems = append(rowItems,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, "In Use by "+strings.ReplaceAll(otherVM, "-", " "), Palette.StatusAmber, rgb(0x22, 0x1A, 0x0B), rgb(0x52, 0x3E, 0x12))
									}),
								)
							case isVFIO && hasNonVFIOCompanion(gpu):
								rowItems = append(rowItems,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "Companion device still on host driver")
										l.TextSize = unit.Sp(10.5)
										l.Color = Palette.StatusAmber
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, "Partial VFIO", Palette.StatusAmber, rgb(0x22, 0x1A, 0x0B), rgb(0x52, 0x3E, 0x12))
									}),
								)
							case isVFIO:
								btnLbl := "Attach GPU"
								if pciBusy && pciBusyGPU == gIdx {
									btnLbl = "Attaching..."
								}
								rowItems = append(rowItems,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, "VFIO Ready", Palette.StatusGreen, rgb(0x0E, 0x1F, 0x14), rgb(0x1E, 0x4D, 0x2E))
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return flatButton(gtx, a.theme, &a.vmPCIBtns[gIdx], btnLbl, false)
									}),
								)
							default:
								rowItems = append(rowItems,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "Bind to VFIO in Overview first")
										l.TextSize = unit.Sp(10.5)
										l.Color = Palette.TextDim
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, "Needs VFIO", Palette.TextMuted, Palette.Surface, Palette.Border)
									}),
								)
							}

							return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, rowItems...)
						})
					}))
				}

				if pciMsg != "" {
					msgCol := Palette.StatusGreen
					if pciErr {
						msgCol = Palette.StatusRed
					}
					children = append(children,
						layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, pciMsg)
							l.TextSize = unit.Sp(11)
							l.Color = msgCol
							return l.Layout(gtx)
						}),
					)
				}
			}

			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
		})
	})
}

func formatVMMemory(mb uint64) string {
	if mb >= 1024 && mb%1024 == 0 {
		return fmt.Sprintf("%d GB (%d MB)", mb/1024, mb)
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB (%d MB)", float64(mb)/1024.0, mb)
	}
	return fmt.Sprintf("%d MB", mb)
}

func (a *App) toggleAppMenu() {
	a.mu.Lock()
	if a.persistBusy {
		a.mu.Unlock()
		return
	}
	installed := a.persistStatus.AppMenuInstalled
	a.persistBusy = true
	a.persistMsg = ""
	a.persistErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		ctx := context.Background()
		var msg string
		var err error
		if installed {
			msg, err = persist.RemoveAppMenu(ctx)
		} else {
			msg, err = persist.InstallAppMenu(ctx, assets.AppIconPNG())
		}
		pst := persist.Probe(ctx)
		a.mu.Lock()
		a.persistBusy = false
		a.persistStatus = pst
		if err != nil {
			a.persistMsg = "App menu update failed: " + err.Error()
			a.persistErr = true
		} else {
			a.persistMsg = msg
			a.persistErr = false
		}
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) toggleAutostart() {
	a.mu.Lock()
	if a.persistBusy {
		a.mu.Unlock()
		return
	}
	enabled := a.persistStatus.AutostartEnabled
	a.persistBusy = true
	a.persistMsg = ""
	a.persistErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		ctx := context.Background()
		msg, err := persist.SetAutostart(ctx, !enabled, assets.AppIconPNG())
		pst := persist.Probe(ctx)
		a.mu.Lock()
		a.persistBusy = false
		a.persistStatus = pst
		if err != nil {
			a.persistMsg = "Autostart update failed: " + err.Error()
			a.persistErr = true
		} else {
			a.persistMsg = msg
			a.persistErr = false
		}
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) checkForUpdates(silent bool) {
	a.mu.Lock()
	if a.updateChecking || a.updateApplying {
		a.mu.Unlock()
		return
	}
	a.updateChecking = true
	if !silent {
		a.updateMsg = ""
		a.updateErr = false
	}
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := updater.Check(ctx, updater.NewDefaultSource(), version.Current())
		a.mu.Lock()
		a.updateChecking = false
		if err != nil {
			if !silent {
				a.updateMsg = "Update check failed: " + err.Error()
				a.updateErr = true
			}
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		resCopy := res
		a.updateResult = &resCopy
		var silentToast string
		if res.UpdateAvailable {
			a.updateMsg = fmt.Sprintf("Version %s is available (%s verified).", res.LatestVersion, res.DigestSource)
			a.updateErr = false
			if silent {
				silentToast = fmt.Sprintf("Update %s available in Settings", res.LatestVersion)
			}
		} else if !silent {
			a.updateMsg = fmt.Sprintf("IOMux %s is up to date (latest release: %s).", res.CurrentVersion, res.LatestVersion)
			a.updateErr = false
		}
		a.mu.Unlock()
		if silentToast != "" {
			a.setToast(silentToast)
		} else if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) installPendingUpdate() {
	a.mu.Lock()
	if a.updateApplying || a.updateChecking || a.updateResult == nil {
		a.mu.Unlock()
		return
	}
	res := *a.updateResult
	a.updateApplying = true
	a.updateMsg = fmt.Sprintf("Downloading and verifying %s...", res.LatestVersion)
	a.updateErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		exePath, err := updater.Apply(ctx, res)
		a.mu.Lock()
		a.updateApplying = false
		if err != nil {
			a.updateMsg = "Update failed: " + err.Error()
			a.updateErr = true
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
			return
		}
		a.updateRestartExe = exePath
		a.updateRestartVer = res.LatestVersion
		a.updateRestartSHA = res.ExpectedSHA256
		a.updateRestartModal = true
		a.updateMsg = fmt.Sprintf("Installed %s (SHA256 verified). Restart IOMux when ready.", res.LatestVersion)
		a.updateErr = false
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) restartToUpdatedBinary() {
	a.mu.Lock()
	exePath := a.updateRestartExe
	if exePath == "" {
		a.updateRestartModal = false
		a.mu.Unlock()
		return
	}
	a.updateRestartModal = false
	a.mu.Unlock()

	if err := updater.Restart(exePath); err != nil {
		a.mu.Lock()
		a.updateMsg = "Restart failed: " + err.Error()
		a.updateErr = true
		a.updateRestartExe = ""
		a.updateRestartVer = ""
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
		return
	}
	os.Exit(0)
}

func (a *App) toggleAutoUpdate() {
	a.mu.Lock()
	next := a.updateCfg
	next.AutoCheckOnStartup = !next.AutoCheckOnStartup
	if err := updater.SaveConfig(next); err != nil {
		a.updateMsg = "Could not save update preference: " + err.Error()
		a.updateErr = true
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
		return
	}
	a.updateCfg = next
	if next.AutoCheckOnStartup {
		a.updateMsg = "Enabled automatic update checks on startup."
	} else {
		a.updateMsg = "Disabled automatic update checks on startup."
	}
	a.updateErr = false
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) settingsSections(rep *model.SystemReport) []layout.Widget {
	a.mu.RLock()
	pst := a.persistStatus
	busy := a.persistBusy
	msg := a.persistMsg
	isErr := a.persistErr
	updCfg := a.updateCfg
	updChecking := a.updateChecking
	updApplying := a.updateApplying
	updRes := a.updateResult
	updMsg := a.updateMsg
	updErr := a.updateErr
	updRestartExe := a.updateRestartExe
	updRestartVer := a.updateRestartVer
	a.mu.RUnlock()

	var items []layout.Widget

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, "Software Updates (OTA)")
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			curVer := version.Current()
			updStatus := "Version " + curVer
			updDot := Palette.StatusNeutral
			checkLbl := "Check for Updates"
			if updChecking {
				updStatus = "Checking..."
				checkLbl = "Checking..."
			} else if updApplying {
				updStatus = "Updating..."
				checkLbl = "Updating..."
			} else if updRes != nil && updRes.UpdateAvailable {
				updStatus = updRes.LatestVersion + " Available"
				updDot = Palette.StatusAmber
			} else if updRes != nil {
				updStatus = "Up to Date"
				updDot = Palette.StatusGreen
			}

			autoUpdStatus := "Disabled"
			autoUpdDot := Palette.StatusNeutral
			autoUpdLbl := "Enable"
			if updCfg.AutoCheckOnStartup {
				autoUpdStatus = "Enabled"
				autoUpdDot = Palette.StatusGreen
				autoUpdLbl = "Disable"
			}

			rows := []layout.FlexChild{
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return iconBox(gtx, assets.IconAppLogo, unit.Dp(36))
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												l := material.Body1(a.theme, "IOMux Release Updates")
												l.TextSize = unit.Sp(13)
												l.Font.Weight = font.SemiBold
												l.Color = Palette.TextPrimary
												return l.Layout(gtx)
											}),
											layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, curVer, Palette.TextMuted, Palette.SurfaceHover, Palette.Border)
											}),
										)
									}),
									layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "Checks GitHub Releases, verifies SHA256 fingerprint before and after restart, and rolls back on mismatch.")
										l.TextSize = unit.Sp(11)
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, updStatus, updDot)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnCheckUpdate, checkLbl, false)
							}),
						)
					})
				}),
			}

			if updRestartExe != "" {
				rows = append(rows,
					layout.Rigid(divider),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
								layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, fmt.Sprintf("IOMux %s is installed and ready. Restart whenever you are ready to switch.", updRestartVer))
									l.TextSize = unit.Sp(11.5)
									l.Color = Palette.StatusGreen
									return l.Layout(gtx)
								}),
								layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return flatButton(gtx, a.theme, &a.btnRestartNow, "Restart Now", true)
								}),
							)
						})
					}),
				)
			} else if updRes != nil && updRes.UpdateAvailable && !updApplying {
				fp := updRes.ExpectedSHA256
				if len(fp) > 16 {
					fp = fp[:16] + "..."
				}
				sizeMB := float64(updRes.BinaryAsset.Size) / (1024 * 1024)
				detail := fmt.Sprintf("Ready to install %s (%s · %.1f MiB · SHA256 %s via %s). You will be asked before restarting.",
					updRes.LatestVersion, updRes.BinaryAsset.Name, sizeMB, fp, updRes.DigestSource)
				rows = append(rows,
					layout.Rigid(divider),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
								layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, detail)
									l.TextSize = unit.Sp(11.5)
									l.Color = Palette.StatusAmber
									return l.Layout(gtx)
								}),
								layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return flatButton(gtx, a.theme, &a.btnInstallUpdate, "Download & Install", true)
								}),
								layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return flatButton(gtx, a.theme, &a.btnDismissUpdate, "Dismiss", false)
								}),
							)
						})
					}),
				)
			}

			rows = append(rows,
				layout.Rigid(divider),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return iconBox(gtx, assets.IconVBS, unit.Dp(36))
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body1(a.theme, "Check for Updates on Startup")
										l.TextSize = unit.Sp(13)
										l.Font.Weight = font.SemiBold
										l.Color = Palette.TextPrimary
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "Automatically check GitHub Releases for newer versions whenever IOMux starts.")
										l.TextSize = unit.Sp(11)
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, autoUpdStatus, autoUpdDot)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnAutoUpdate, autoUpdLbl, false)
							}),
						)
					})
				}),
			)

			if updMsg != "" {
				uCol := Palette.StatusGreen
				if updErr {
					uCol = Palette.StatusRed
				} else if updRes != nil && updRes.UpdateAvailable {
					uCol = Palette.StatusAmber
				}
				rows = append(rows,
					layout.Rigid(divider),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, updMsg)
							l.TextSize = unit.Sp(11.5)
							l.Color = uCol
							return l.Layout(gtx)
						})
					}),
				)
			}

			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return layout.Spacer{Height: unit.Dp(8)}.Layout(gtx)
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, "System Persistence & Startup")
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			if !pst.Supported {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, "Application menu and boot autostart integration is currently supported on Linux desktops.")
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				})
			}

			appStatus := "Not Installed"
			appDot := Palette.StatusNeutral
			appBtnLbl := "Add to App Menu"
			if pst.AppMenuInstalled {
				appStatus = "Installed"
				appDot = Palette.StatusGreen
				appBtnLbl = "Remove"
			}
			if busy {
				appBtnLbl = "Working..."
			}

			autoStatus := "Disabled"
			autoDot := Palette.StatusNeutral
			autoBtnLbl := "Enable Autostart"
			if pst.AutostartEnabled {
				autoStatus = "Enabled"
				autoDot = Palette.StatusGreen
				autoBtnLbl = "Disable Autostart"
			}
			if busy {
				autoBtnLbl = "Working..."
			}

			appSub := "Install IOMux as an app so you can launch it from your system application menu."
			autoSub := fmt.Sprintf("Automatically launch IOMux on login using %s.", pst.AutostartBackend)

			rows := []layout.FlexChild{
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return iconBox(gtx, assets.IconAppLogo, unit.Dp(36))
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body1(a.theme, "Install IOMux as an App")
										l.TextSize = unit.Sp(13)
										l.Font.Weight = font.SemiBold
										l.Color = Palette.TextPrimary
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, appSub)
										l.TextSize = unit.Sp(11)
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, appStatus, appDot)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnAppMenu, appBtnLbl, false)
							}),
						)
					})
				}),
				layout.Rigid(divider),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return iconBox(gtx, assets.IconWSL, unit.Dp(36))
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												l := material.Body1(a.theme, "Start on Boot / Login")
												l.TextSize = unit.Sp(13)
												l.Font.Weight = font.SemiBold
												l.Color = Palette.TextPrimary
												return l.Layout(gtx)
											}),
											layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
											layout.Rigid(func(gtx layout.Context) layout.Dimensions {
												return pillBadge(gtx, a.theme, pst.AutostartBackend, Palette.TextMuted, Palette.SurfaceHover, Palette.Border)
											}),
										)
									}),
									layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, autoSub)
										l.TextSize = unit.Sp(11)
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, autoStatus, autoDot)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return flatButton(gtx, a.theme, &a.btnAutostart, autoBtnLbl, false)
							}),
						)
					})
				}),
			}

			if msg != "" {
				msgCol := Palette.StatusGreen
				if isErr {
					msgCol = Palette.StatusRed
				}
				rows = append(rows,
					layout.Rigid(divider),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, msg)
							l.TextSize = unit.Sp(11.5)
							l.Color = msgCol
							return l.Layout(gtx)
						})
					}),
				)
			}

			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	return items
}
