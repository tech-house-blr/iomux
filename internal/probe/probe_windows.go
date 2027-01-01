//go:build windows

package probe

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tech-house-blr/iomux/internal/analyzer"
	"github.com/tech-house-blr/iomux/internal/model"
)

var (
	pciVenRe = regexp.MustCompile(`VEN_([0-9A-Fa-f]{4})`)
	pciDevRe = regexp.MustCompile(`DEV_([0-9A-Fa-f]{4})`)
)

func probePlatform(ctx context.Context) (*model.SystemReport, error) {
	hostInfo := probeWindowsHostInfo()
	cpuInfo, cpuidInfo := ProbeCPUID()
	regGPUs := probeRegistryGPUs()
	vbsRegEnabled, hvciRegEnabled := probeRegistryVBS()
	vmwareRegInstalled, vboxRegInstalled, vboxDir := probeInstalledSoftwarePaths()
	runningProcs := snapshotRunningProcesses()

	// Query Windows Service Control Manager (read-only; works without admin)
	hypervDrivers := queryDriversSCM([]string{"hvboot", "vid", "vmms", "vmcompute", "HvHost"})
	wslDrivers := queryDriversSCM([]string{"WSLService", "LxssManager"})
	vmwareDrivers := queryDriversSCM([]string{"vmx86", "VMAuthdService", "VMware NAT Service"})
	vboxDrivers := queryDriversSCM([]string{"VBoxSup", "VBoxDrv"})
	emuDrivers := queryDriversSCM([]string{"AEHD", "gvm", "IntelHaxm", "BstkDrv", "NoxVMHandle", "LdBoxDrv"})

	// Run batched CIM / DeviceGuard / PnP / Hyper-V PowerShell probe
	var warnings []string
	psData, psErr := runPowerShellBatchProbe(ctx)
	if psErr != nil {
		warnings = append(warnings, "PowerShell CIM/Hyper-V probe degraded: "+psErr.Error())
		psData = &psBatchPayload{}
	}
	if psData.FirmwareType != "" {
		hostInfo.FirmwareType = psData.FirmwareType
	}
	if psData.HyperVVMError != "" {
		if !hostInfo.IsElevated {
			warnings = append(warnings, "Hyper-V VM enumeration requires Administrator privileges (launch as Admin to inspect Hyper-V VMs).")
		} else {
			warnings = append(warnings, "Hyper-V VM query note: "+psData.HyperVVMError)
		}
	}
	if psData.GPUPCheckError != "" && !hostInfo.IsElevated {
		warnings = append(warnings, "GPU-P partitionable check (Get-VMHostPartitionableGpu) requires Administrator privileges for live verification.")
	}

	bcdLaunch := probeBCDLaunchType(ctx, hostInfo.IsElevated)
	if !hostInfo.IsElevated {
		warnings = append(warnings, "Running without Administrator privileges: BCD hypervisorlaunchtype and live Hyper-V VM queries are limited.")
	}

	wslInfo := probeWSL(ctx)

	// Build VBS info
	vbsInfo := model.VBSInfo{
		StatusCode:      -1,
		StatusLabel:     "Unknown",
		RegistryEnabled: vbsRegEnabled,
		HVCIEnabled:     hvciRegEnabled,
	}
	if psData.DeviceGuard != nil {
		dg := psData.DeviceGuard
		vbsInfo.StatusCode = dg.VirtualizationBasedSecurityStatus
		switch dg.VirtualizationBasedSecurityStatus {
		case 0:
			vbsInfo.StatusLabel = "Disabled"
		case 1:
			vbsInfo.StatusLabel = "Enabled (Not Running)"
		case 2:
			vbsInfo.StatusLabel = "Running"
		default:
			vbsInfo.StatusLabel = fmt.Sprintf("State %d", dg.VirtualizationBasedSecurityStatus)
		}
		vbsInfo.SecurityServicesConfigured = decodeDeviceGuardServices(dg.SecurityServicesConfigured)
		vbsInfo.SecurityServicesRunning = decodeDeviceGuardServices(dg.SecurityServicesRunning)
		vbsInfo.AvailableSecurityProperties = decodeAvailableSecurityProperties(dg.AvailableSecurityProperties)
		for _, prop := range dg.AvailableSecurityProperties {
			if prop == 2 && (hostInfo.SecureBootState == "" || hostInfo.SecureBootState == "Unavailable") {
				hostInfo.SecureBootState = "Enabled"
			}
			if prop == 3 {
				vbsInfo.DMAProtectionAvailable = true
				cpuInfo.IOMMUAvailable = true
				cpuInfo.IOMMUDetail = "Kernel DMA Protection / IOMMU reported by Win32_DeviceGuard"
			}
		}
	} else if !cpuidInfo.HypervisorPresent {
		// If CPUID confirms no Ring -1 hypervisor is loaded, VBS cannot be running.
		vbsInfo.StatusCode = 0
		if vbsRegEnabled || hvciRegEnabled {
			vbsInfo.StatusCode = 1
			vbsInfo.StatusLabel = "Configured (Not Running)"
		} else {
			vbsInfo.StatusLabel = "Disabled (Confirmed via CPUID)"
		}
	}
	if !cpuInfo.IOMMUAvailable {
		if cpuidInfo.HypervisorPresent && cpuidInfo.HyperVRootPartition {
			cpuInfo.IOMMUDetail = "IOMMU/VT-d/AMD-Vi status masked or requires elevated firmware check"
		} else {
			cpuInfo.IOMMUDetail = "Verify VT-d (Intel) or AMD-Vi / IOMMU is enabled in UEFI BIOS"
		}
	}

	// Build Optional Features
	var optFeatures []model.OptionalFeature
	for _, f := range psData.OptionalFeatures {
		state := "Unknown"
		switch f.InstallState {
		case 1:
			state = "Enabled"
		case 2:
			state = "Disabled"
		case 3:
			state = "Absent"
		}
		disp := f.Caption
		if disp == "" {
			disp = f.Name
		}
		optFeatures = append(optFeatures, model.OptionalFeature{
			Name:        f.Name,
			DisplayName: disp,
			State:       state,
		})
	}

	// Build GPUs by merging WMI Win32_VideoController, PnP LocationPaths, Registry 64-bit VRAM, and GPU-P partitionable list
	gpus := mergeWindowsGPUs(psData, regGPUs)
	monitors := probeWindowsMonitors(gpus, runningProcs)
	muxInfo := probeWindowsDisplayMux(gpus, psData, runningProcs)

	// Build Type-1 VMs (Hyper-V VMs + WSL 2 Lightweight Utility VMs) and Other VMs (VirtualBox / VMware)
	var type1VMs []model.VirtualMachine
	for _, vm := range psData.HyperVVMs {
		vmType := fmt.Sprintf("Type-1 VM (Gen %d)", vm.Generation)
		gpuAttached := vm.HasGPUP || vm.HasDDA
		attachMode := "None"
		if vm.HasDDA {
			attachMode = "DDA (PCIe Passthrough)"
		} else if vm.HasGPUP {
			attachMode = "GPU-P (Partitioned)"
		}
		type1VMs = append(type1VMs, model.VirtualMachine{
			Name:              vm.Name,
			ID:                vm.ID,
			Hypervisor:        "Hyper-V",
			HypervisorID:      "hyperv",
			Type:              vmType,
			State:             vm.State,
			MemoryMB:          vm.MemoryMB,
			Version:           fmt.Sprintf("Gen %d (v%s)", vm.Generation, vm.Version),
			GPUAttached:       gpuAttached,
			GPUAttachmentMode: attachMode,
		})
	}

	for _, d := range wslInfo.Distros {
		if d.Version == 2 {
			note := "Runs inside Hyper-V lightweight utility VM (vmmemWSL)"
			if d.IsDefault {
				note = "Default WSL distro · " + note
			}
			type1VMs = append(type1VMs, model.VirtualMachine{
				Name:              d.Name,
				Hypervisor:        "WSL 2",
				HypervisorID:      "wsl2",
				Type:              "Type-1 Utility VM (WSL 2)",
				State:             d.State,
				Version:           "WSL 2",
				GPUAttached:       true,
				GPUAttachmentMode: "GPU-PV (/dev/dxg)",
				Notes:             note,
			})
		}
	}

	var otherVMs []model.VirtualMachine
	if vboxRegInstalled || anyDriverInstalled(vboxDrivers) {
		otherVMs = append(otherVMs, probeVirtualBoxVMs(ctx, vboxDir)...)
	}
	if vmwareRegInstalled || anyDriverInstalled(vmwareDrivers) {
		otherVMs = append(otherVMs, probeVMwareVMs()...)
	}

	// Build raw Hypervisor entries for analyzer classification
	hvEntries := buildRawWindowsHypervisors(
		cpuidInfo,
		vbsInfo,
		optFeatures,
		wslInfo,
		hypervDrivers,
		wslDrivers,
		vmwareDrivers,
		vboxDrivers,
		emuDrivers,
		vmwareRegInstalled,
		vboxRegInstalled,
		runningProcs,
	)

	report := &model.SystemReport{
		SchemaVersion: model.SchemaVersion,
		Timestamp:     time.Now().UTC(),
		Host:          hostInfo,
		CPU:           cpuInfo,
		CPUID:         cpuidInfo,
		Control: model.HypervisorControlSummary{
			VBS:              vbsInfo,
			BCDLaunchType:    bcdLaunch,
			OptionalFeatures: optFeatures,
		},
		Hypervisors:   hvEntries,
		Type1VMs:      type1VMs,
		OtherVMs:      otherVMs,
		GPUs:          gpus,
		Monitors:      monitors,
		DisplayMux:    muxInfo,
		WSL:           wslInfo,
		ProbeWarnings: warnings,
	}

	analyzer.Analyze(report)

	// WSL 2 GPU paravirtualization is only attached when the host actually supports it.
	for i := range report.Type1VMs {
		vm := &report.Type1VMs[i]
		if vm.HypervisorID != "wsl2" {
			continue
		}
		if report.WSL.GPUReady {
			vm.GPUAttached = true
			vm.GPUAttachmentMode = "GPU-PV (/dev/dxg)"
		} else {
			vm.GPUAttached = false
			vm.GPUAttachmentMode = "None (GPU-PV unavailable)"
		}
	}
	return report, nil
}

func buildRawWindowsHypervisors(
	cpuidInfo model.CPUIDHypervisorInfo,
	vbsInfo model.VBSInfo,
	optFeatures []model.OptionalFeature,
	wslInfo model.WSLInfo,
	hypervDrivers, wslDrivers, vmwareDrivers, vboxDrivers, emuDrivers []model.DriverStatus,
	vmwareRegInstalled, vboxRegInstalled bool,
	procs map[string]bool,
) []model.HypervisorEntry {
	featureEnabled := func(names ...string) bool {
		for _, f := range optFeatures {
			if f.State != "Enabled" {
				continue
			}
			for _, n := range names {
				if strings.EqualFold(f.Name, n) {
					return true
				}
			}
		}
		return false
	}

	matchingProcs := func(candidates ...string) []string {
		var out []string
		for _, c := range candidates {
			if procs[strings.ToLower(c)] {
				out = append(out, c)
			}
		}
		return out
	}

	hypervFeat := featureEnabled("Microsoft-Hyper-V", "Microsoft-Hyper-V-All", "Microsoft-Hyper-V-Hypervisor")
	hypervInstalled := hypervFeat || anyDriverInstalled(hypervDrivers)
	hypervActive := (cpuidInfo.HypervisorPresent && cpuidInfo.VendorID == "Microsoft Hv" && cpuidInfo.HyperVRootPartition && (hypervFeat || isDriverRunning(hypervDrivers, "vmms"))) ||
		isDriverRunning(hypervDrivers, "vmms") || isDriverRunning(hypervDrivers, "hvboot")

	vbsActive := vbsInfo.StatusCode == 2
	vbsInstalled := vbsActive || vbsInfo.StatusCode == 1 || vbsInfo.RegistryEnabled || vbsInfo.HVCIEnabled

	wslInstalled := wslInfo.Installed || featureEnabled("VirtualMachinePlatform") || anyDriverInstalled(wslDrivers)
	wslActive := len(matchingProcs("vmmem", "vmmemwsl")) > 0 || hasRunningWSL2(wslInfo) || isDriverRunning(wslDrivers, "WSLService")

	vmwareInstalled := vmwareRegInstalled || anyDriverInstalled(vmwareDrivers)
	vmwareActive := isDriverRunning(vmwareDrivers, "vmx86") || len(matchingProcs("vmware-vmx.exe", "vmware.exe")) > 0

	vboxInstalled := vboxRegInstalled || anyDriverInstalled(vboxDrivers)
	vboxActive := isDriverRunning(vboxDrivers, "VBoxSup") || isDriverRunning(vboxDrivers, "VBoxDrv") || len(matchingProcs("VirtualBoxVM.exe", "VBoxHeadless.exe")) > 0

	emuInstalled := anyDriverInstalled(emuDrivers)
	emuActive := anyDriverRunning(emuDrivers) || len(matchingProcs("qemu-system-x86_64.exe", "HD-Player.exe")) > 0

	return []model.HypervisorEntry{
		{
			ID:               "hyperv",
			Name:             "Microsoft Hyper-V",
			Category:         "Type-1 Hypervisor",
			Installed:        hypervInstalled,
			Active:           hypervActive,
			OwnsRingMinus1:   cpuidInfo.HypervisorPresent && cpuidInfo.VendorID == "Microsoft Hv" && cpuidInfo.HyperVRootPartition,
			Drivers:          hypervDrivers,
			RunningProcesses: matchingProcs("vmwp.exe", "vmms.exe", "vmcompute.exe"),
		},
		{
			ID:               "vbs",
			Name:             "VBS / Core Isolation",
			Category:         "Type-1 Security Layer",
			Installed:        vbsInstalled,
			Active:           vbsActive,
			OwnsRingMinus1:   vbsActive && cpuidInfo.HypervisorPresent && cpuidInfo.VendorID == "Microsoft Hv",
			RunningProcesses: matchingProcs("Secure System"),
		},
		{
			ID:               "wsl2",
			Name:             "WSL 2 (Utility VM)",
			Category:         "Type-1 Utility VM",
			Installed:        wslInstalled,
			Active:           wslActive,
			Drivers:          wslDrivers,
			RunningProcesses: matchingProcs("vmmem", "vmmemWSL", "wslservice.exe"),
		},
		{
			ID:               "vmware",
			Name:             "VMware Workstation / Player",
			Category:         "Type-2 Hypervisor",
			Installed:        vmwareInstalled,
			Active:           vmwareActive,
			Drivers:          vmwareDrivers,
			RunningProcesses: matchingProcs("vmware-vmx.exe", "vmware.exe"),
		},
		{
			ID:               "vbox",
			Name:             "Oracle VirtualBox",
			Category:         "Type-2 Hypervisor",
			Installed:        vboxInstalled,
			Active:           vboxActive,
			Drivers:          vboxDrivers,
			RunningProcesses: matchingProcs("VirtualBoxVM.exe", "VBoxHeadless.exe", "VirtualBox.exe"),
		},
		{
			ID:               "emulator",
			Name:             "Android / Legacy Hypervisors",
			Category:         "Type-2 / Emulator Driver",
			Installed:        emuInstalled,
			Active:           emuActive,
			Drivers:          emuDrivers,
			RunningProcesses: matchingProcs("qemu-system-x86_64.exe", "HD-Player.exe"),
		},
	}
}

func mergeWindowsGPUs(ps *psBatchPayload, regEntries []regGPUEntry) []model.GPUDevice {
	pnpByID := map[string]psPnpDisplay{}
	for _, p := range ps.PnpDisplays {
		pnpByID[strings.ToUpper(p.InstanceId)] = p
	}

	var gpus []model.GPUDevice
	for i, vc := range ps.VideoControllers {
		pnpID := strings.ToUpper(strings.TrimSpace(vc.PNPDeviceID))
		venID := extractRegexGroup(pciVenRe, pnpID)
		devID := extractRegexGroup(pciDevRe, pnpID)

		// Match registry entry for exact 64-bit VRAM and provider
		vram := vc.AdapterRAM
		provider := vc.AdapterCompatibility
		driverVer := vc.DriverVersion
		for _, r := range regEntries {
			matched := false
			if venID != "" && devID != "" && strings.Contains(r.MatchingDeviceID, "VEN_"+venID) && strings.Contains(r.MatchingDeviceID, "DEV_"+devID) {
				matched = true
			} else if r.DriverDesc != "" && strings.EqualFold(r.DriverDesc, vc.Name) {
				matched = true
			}
			if matched {
				if r.VRAMBytes > vram {
					vram = r.VRAMBytes
				}
				if provider == "" {
					provider = r.ProviderName
				}
				if driverVer == "" {
					driverVer = r.DriverVersion
				}
				break
			}
		}

		// Match PnP location path, with native Registry LocationInformation fallback
		locationPath := ""
		if pnp, ok := pnpByID[pnpID]; ok && len(pnp.LocationPaths) > 0 {
			for _, lp := range pnp.LocationPaths {
				if strings.HasPrefix(strings.ToUpper(lp), "PCIROOT(") {
					locationPath = lp
					break
				}
			}
			if locationPath == "" {
				locationPath = pnp.LocationPaths[0]
			}
		}
		if locationPath == "" {
			locationPath = probeRegistryDeviceLocation(vc.PNPDeviceID)
		}

		// Match GPU-P partitionable GPU by VEN/DEV or instance fragment
		partitionable := false
		partitionPath := ""
		for _, pg := range ps.PartitionableGPUs {
			upperPG := strings.ToUpper(pg.Name)
			if venID != "" && devID != "" && strings.Contains(upperPG, "VEN_"+venID) && strings.Contains(upperPG, "DEV_"+devID) {
				partitionable = true
				partitionPath = pg.Name
				if pg.TotalVRAM > vram {
					vram = pg.TotalVRAM
				}
				break
			}
		}

		vendor, vendorKey := classifyGPUVendor(venID, vc.Name, provider)
		isDiscrete := isLikelyDiscreteGPU(vendorKey, vc.Name, vram)

		var attached []model.AttachedDisplay
		if vc.CurrentWidth > 0 && vc.CurrentHeight > 0 {
			attached = append(attached, model.AttachedDisplay{
				Port:       "Active Display",
				Name:       "Connected Monitor",
				Resolution: fmt.Sprintf("%dx%d", vc.CurrentWidth, vc.CurrentHeight),
				Status:     "Active",
			})
		}

		gpus = append(gpus, model.GPUDevice{
			Index:            i,
			Name:             vc.Name,
			Vendor:           vendor,
			VendorKey:        vendorKey,
			VendorID:         venID,
			DeviceID:         devID,
			InstanceID:       vc.PNPDeviceID,
			LocationPath:     locationPath,
			VRAMBytes:        vram,
			VRAMDisplay:      formatVRAM(vram),
			DriverVersion:    driverVer,
			DriverProvider:   provider,
			WDDMVersion:      inferWDDMFromDriver(driverVer),
			IOMMUGroup:       -1,
			AttachedDisplays: attached,
			Status:           vc.Status,
			IsPrimaryDisplay: len(attached) > 0 || i == 0,
			IsDiscrete:       isDiscrete,
			Partitionable:    partitionable,
			PartitionPath:    partitionPath,
		})
	}

	// Fallback if WMI returned nothing but Registry entries exist
	if len(gpus) == 0 {
		for i, r := range regEntries {
			venID := extractRegexGroup(pciVenRe, r.MatchingDeviceID)
			devID := extractRegexGroup(pciDevRe, r.MatchingDeviceID)
			vendor, vendorKey := classifyGPUVendor(venID, r.DriverDesc, r.ProviderName)
			gpus = append(gpus, model.GPUDevice{
				Index:            i,
				Name:             r.DriverDesc,
				Vendor:           vendor,
				VendorKey:        vendorKey,
				VendorID:         venID,
				DeviceID:         devID,
				VRAMBytes:        r.VRAMBytes,
				VRAMDisplay:      formatVRAM(r.VRAMBytes),
				DriverVersion:    r.DriverVersion,
				DriverProvider:   r.ProviderName,
				WDDMVersion:      inferWDDMFromDriver(r.DriverVersion),
				IOMMUGroup:       -1,
				Status:           "OK",
				IsPrimaryDisplay: i == 0,
				IsDiscrete:       isLikelyDiscreteGPU(vendorKey, r.DriverDesc, r.VRAMBytes),
			})
		}
	}

	return gpus
}

func inferWDDMFromDriver(ver string) string {
	parts := strings.Split(ver, ".")
	if len(parts) < 2 {
		return "Unknown"
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return "Unknown"
	}
	switch {
	case major >= 32:
		return "WDDM 3.2+"
	case major == 31:
		return "WDDM 3.1"
	case major == 30:
		return "WDDM 3.0"
	case major == 29:
		return "WDDM 2.9"
	case major == 27:
		return "WDDM 2.7"
	case major == 26:
		return "WDDM 2.6"
	case major >= 20:
		return fmt.Sprintf("WDDM 2.%d", major-20)
	default:
		return "Legacy / Non-WDDM 2.x"
	}
}

func decodeDeviceGuardServices(codes []int) []string {
	var out []string
	for _, c := range codes {
		switch c {
		case 0:
			continue
		case 1:
			out = append(out, "Credential Guard")
		case 2:
			out = append(out, "Memory Integrity (HVCI)")
		case 3:
			out = append(out, "System Guard Secure Launch")
		case 4:
			out = append(out, "SMM Firmware Measurement")
		case 5:
			out = append(out, "Kernel Mode Hardware Enforced Stack Protection")
		case 6:
			out = append(out, "Hypervisor Enforced Paging Translation")
		default:
			out = append(out, fmt.Sprintf("Service #%d", c))
		}
	}
	return out
}

func extractRegexGroup(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) >= 2 {
		return strings.ToUpper(m[1])
	}
	return ""
}

func anyDriverInstalled(drivers []model.DriverStatus) bool {
	for _, d := range drivers {
		if d.Installed {
			return true
		}
	}
	return false
}

func anyDriverRunning(drivers []model.DriverStatus) bool {
	for _, d := range drivers {
		if d.Running {
			return true
		}
	}
	return false
}

func isDriverRunning(drivers []model.DriverStatus, name string) bool {
	for _, d := range drivers {
		if strings.EqualFold(d.Name, name) && d.Running {
			return true
		}
	}
	return false
}

func hasRunningWSL2(w model.WSLInfo) bool {
	for _, d := range w.Distros {
		if d.Version == 2 && strings.EqualFold(d.State, "Running") {
			return true
		}
	}
	return false
}

func probeWindowsMonitors(gpus []model.GPUDevice, procs map[string]bool) []model.MonitorEntry {
	var monitors []model.MonitorEntry
	for _, g := range gpus {
		lower := strings.ToLower(g.Name)
		isVirtual := g.VendorID == "" || strings.Contains(lower, "virtual") || strings.Contains(lower, "parsec") || strings.Contains(lower, "indirect") || strings.Contains(lower, "spacedesk") || strings.Contains(lower, "idd")
		for _, d := range g.AttachedDisplays {
			if isVirtual {
				monitors = append(monitors, model.MonitorEntry{
					Name:           g.Name,
					ConnectionType: "Network",
					Port:           "Indirect Display (IDD)",
					Resolution:     d.Resolution,
					Status:         d.Status,
					GPUName:        "Virtual / Network Display",
					GPUVendorKey:   "generic",
					CanGPUSwitch:   false,
					SwitchNote:     "GPU switch not possible (virtual/network display is not wired to a PCIe GPU)",
				})
				continue
			}
			monitors = append(monitors, model.MonitorEntry{
				Name:           d.Name,
				ConnectionType: "Physical",
				Port:           d.Port,
				Resolution:     d.Resolution,
				Status:         d.Status,
				GPUName:        g.Name,
				GPUVendorKey:   g.VendorKey,
				GPUBDF:         g.LocationPath,
				CanGPUSwitch:   true,
				SwitchNote:     "Wired to " + g.Name,
			})
		}
	}
	if procs["sunshine.exe"] {
		monitors = append(monitors, model.MonitorEntry{
			Name:           "Sunshine / Moonlight Stream",
			ConnectionType: "Network",
			Port:           "Network Stream",
			Status:         "Streaming",
			GPUName:        "Network / Software",
			GPUVendorKey:   "generic",
			CanGPUSwitch:   false,
			SwitchNote:     "GPU switch not possible (network monitor has no physical PCIe display wire)",
		})
	}
	return monitors
}

func probeWindowsDisplayMux(gpus []model.GPUDevice, ps *psBatchPayload, procs map[string]bool) model.DisplayMuxInfo {
	var igpu, dgpu *model.GPUDevice
	for i := range gpus {
		g := &gpus[i]
		if g.VendorID == "" {
			continue
		}
		if g.IsDiscrete && dgpu == nil {
			dgpu = g
		} else if !g.IsDiscrete && igpu == nil {
			igpu = g
		}
	}

	isLaptop := ps.IsLaptop || (igpu != nil && dgpu != nil && strings.Contains(strings.ToLower(dgpu.Name), "laptop"))
	info := model.DisplayMuxInfo{
		Applicable: len(gpus) > 0,
		IsLaptop:   isLaptop,
	}

	if !isLaptop {
		info.MUXStatus = "Not Needed (Desktop)"
		info.DMUXStatus = "Not Needed (Desktop)"
		info.ActiveRoute = "Direct PCIe"
		return info
	}

	oemMux := ps.HasOEMMux || procs["armourycrate.service.exe"] || procs["lenovovantageservice.exe"] || procs["omencap.exe"]
	wddm31Plus := dgpu != nil && (gHasWDDM31(dgpu.WDDMVersion))
	dmux := ps.HasDMUXAcpi || (ps.InternalPanels >= 2) || (oemMux && wddm31Plus && igpu != nil && dgpu != nil)
	mux := dmux || oemMux || (isLaptop && igpu == nil && dgpu != nil)

	info.MUXSupported = mux
	info.DMUXSupported = dmux
	if mux {
		info.MUXStatus = "Supported"
	} else {
		info.MUXStatus = "Not Detected (MUXless)"
	}
	if dmux {
		info.DMUXStatus = "Supported (Advanced Optimus)"
	} else {
		info.DMUXStatus = "Not Detected"
	}

	switch {
	case igpu != nil && dgpu != nil:
		info.ActiveRoute = "Hybrid Mode"
	case dgpu != nil && igpu == nil:
		info.ActiveRoute = "Discrete Mode (dGPU Only)"
	default:
		info.ActiveRoute = "Integrated Only"
	}
	return info
}

func gHasWDDM31(w string) bool {
	return w == "WDDM 3.1" || w == "WDDM 3.2+"
}

func decodeAvailableSecurityProperties(codes []int) []string {
	var out []string
	seen := make(map[int]bool, len(codes))
	for _, c := range codes {
		if seen[c] {
			continue
		}
		seen[c] = true
		switch c {
		case 1:
			out = append(out, "Base Virtualization Support")
		case 2:
			out = append(out, "Secure Boot")
		case 3:
			out = append(out, "DMA Protection (IOMMU)")
		case 4:
			out = append(out, "Secure Memory Overwrite")
		case 5:
			out = append(out, "UEFI Code Readonly")
		case 6:
			out = append(out, "SMM Security Mitigations")
		case 7:
			out = append(out, "Mode Based Execution Control (MBEC)")
		case 8:
			out = append(out, "APIC Virtualization")
		}
	}
	return out
}
