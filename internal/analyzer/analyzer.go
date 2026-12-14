package analyzer

import (
	"fmt"
	"strings"

	"github.com/tech-house-blr/iomux/internal/model"
)

// Analyze evaluates raw hardware, CPUID, driver, MUX/dMUX, VM, and GPU probe outputs
// into a clear hypervisor control summary, readiness checks, and findings.
func Analyze(r *model.SystemReport) {
	switch strings.ToLower(r.Host.OS) {
	case "linux":
		analyzeLinux(r)
	case "", "windows":
		analyzeWindows(r)
	default:
		analyzeGeneric(r)
	}
}

// ============================================================================
// Linux & Proxmox VE Analysis
// ============================================================================

func analyzeLinux(r *model.SystemReport) {
	analyzeDisplayMux(r)
	analyzeLinuxControl(r)
	analyzeLinuxHypervisors(r)
	analyzeLinuxGPUs(r)
	buildLinuxFindings(r)
}

func analyzeDisplayMux(r *model.SystemReport) {
	m := &r.DisplayMux
	if !m.Applicable && len(r.GPUs) == 0 {
		return
	}
	m.Applicable = true

	if !m.IsLaptop {
		if m.MUXStatus == "" {
			m.MUXStatus = "Direct PCIe"
		}
		if m.DMUXStatus == "" {
			m.DMUXStatus = "Direct PCIe"
		}
		if m.ActiveRoute == "" {
			m.ActiveRoute = "Desktop PCIe"
		}
		m.Notes = "Desktop PCIe topology routes monitor outputs directly to each graphics card without a laptop panel multiplexer."
		return
	}

	isLinux := strings.EqualFold(r.Host.OS, "linux")
	portsNote := ""
	if len(m.DGPUWiredPorts) > 0 {
		portsNote = fmt.Sprintf(" Direct dGPU external outputs: %s.", strings.Join(m.DGPUWiredPorts, ", "))
	}

	switch {
	case strings.HasPrefix(m.ActiveRoute, "Discrete"):
		m.Notes = "Internal laptop panel is currently routed to the discrete GPU via MUX. Switch MUX to Hybrid mode in UEFI BIOS before passing the discrete GPU to a VM." + portsNote
	case m.MUXSupported && m.DMUXSupported:
		if isLinux {
			m.Notes = "Hardware MUX and Dynamic Display MUX (Advanced Optimus) detected. Hybrid mode keeps the internal panel on the integrated GPU so the discrete GPU stays free for VM passthrough." + portsNote
		} else {
			m.Notes = "Hardware MUX and Advanced Optimus dMUX detected with runtime display switching." + portsNote
		}
	case m.MUXSupported:
		m.Notes = "Hardware MUX switch detected. Keep Hybrid mode active so the integrated GPU drives the internal screen during passthrough." + portsNote
	default:
		m.Notes = "MUXless hybrid laptop topology. Internal screen is wired permanently to the integrated GPU; use Looking Glass or an external dGPU port for VM display." + portsNote
	}
}

func analyzeLinuxControl(r *model.SystemReport) {
	cpuid := r.CPUID
	kvmActive := false

	for _, h := range r.Hypervisors {
		if h.ID == "kvm" && h.Active {
			kvmActive = true
		}
	}

	switch {
	case cpuid.HypervisorPresent:
		r.Control.RingMinus1Active = true
		r.Control.ControllerID = "nested"
		r.Control.StatusBadge = "Guest VM"
		r.Control.ExecutionModel = "Inside Virtual Machine"
		vendor := fallbackStr(cpuid.VendorID, "Unknown")
		r.Control.PrimaryController = fmt.Sprintf("Guest VM (%s)", friendlyHvVendor(vendor))
		r.Control.Summary = "Linux is running inside a virtual machine. Configure PCIe passthrough on the bare metal host."

	case kvmActive:
		r.Control.RingMinus1Active = true
		r.Control.ControllerID = "kvm"
		r.Control.StatusBadge = "KVM Ready"
		r.Control.ExecutionModel = "In Kernel Type 1 Hypervisor"
		r.Control.PrimaryController = "Linux KVM (Kernel Hypervisor)"
		if r.CPU.IOMMUAvailable {
			r.Control.Summary = "KVM controls hardware virtualization in the kernel and IOMMU groups are ready for VFIO GPU passthrough."
		} else {
			r.Control.Summary = "KVM is active for virtual machines. Enable IOMMU in BIOS and kernel boot parameters before binding a GPU to VFIO."
		}

	default:
		r.Control.RingMinus1Active = false
		r.Control.ControllerID = "baremetal"
		r.Control.StatusBadge = "Bare Metal"
		r.Control.ExecutionModel = "Bare Metal Host"
		r.Control.PrimaryController = "Bare Metal (KVM Inactive)"
		if r.CPU.VirtualizationCapable {
			r.Control.Summary = "Hardware virtualization is supported, though KVM kernel modules (kvm_intel or kvm_amd) are currently unloaded."
		} else {
			r.Control.Summary = "CPU virtualization extensions appear disabled in UEFI BIOS."
		}
	}

	osType := "Linux"
	if r.Host.ProductName != "" && !strings.EqualFold(r.Host.ProductName, "linux") {
		osType = "Linux (" + r.Host.ProductName + ")"
	}
	kern := fallbackStr(r.Host.KernelVersion, r.Host.BuildNumber)
	if kern == "" {
		kern = "Unknown"
	}

	iommuShort := "Inactive"
	if r.CPU.IOMMUAvailable {
		iommuShort = r.CPU.IOMMUDetail
	}

	bootMgr := fallbackStr(r.Host.BootManager, "Unknown")

	r.Control.Facts = []model.SummaryFact{
		{Label: "OS Type", Value: osType},
		{Label: "Kernel", Value: kern},
		{Label: "Boot Manager", Value: bootMgr},
		{Label: "Virtualization", Value: cleanVirtLabel(r.CPU.VirtualizationTech)},
		{Label: "IOMMU Groups", Value: iommuShort},
	}
}

func analyzeLinuxHypervisors(r *model.SystemReport) {
	kvmActive := r.Control.ControllerID == "kvm"

	for i := range r.Hypervisors {
		h := &r.Hypervisors[i]
		h.Category = strings.ReplaceAll(h.Category, "-", " ")
		h.ConflictLevel = "none"

		switch h.ID {
		case "kvm":
			switch {
			case h.Active:
				h.Mode = "Running (/dev/kvm)"
				h.ConflictNote = "In kernel Type 1 hypervisor ready for QEMU, Libvirt, and Proxmox virtual machines."
			case h.Installed:
				h.Mode = "Modules Unloaded"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Load kvm_intel or kvm_amd and verify virtualization is enabled in UEFI BIOS."
			default:
				h.Mode = "Unavailable"
				h.ConflictLevel = "warning"
				h.ConflictNote = "/dev/kvm is not present on this kernel."
			}

		case "vfio":
			switch {
			case h.Active && r.CPU.IOMMUAvailable:
				h.Mode = "Active"
				h.ConflictNote = "VFIO PCIe driver and IOMMU groups are active for direct GPU passthrough."
			case h.Installed && r.CPU.IOMMUAvailable:
				h.Mode = "Standby (IOMMU Ready)"
				h.ConflictNote = "IOMMU is active; bind a discrete GPU to vfio_pci when assigning it to a VM."
			case h.Installed && !r.CPU.IOMMUAvailable:
				h.Mode = "Needs IOMMU"
				h.ConflictLevel = "warning"
				h.ConflictNote = linuxIOMMUBootHint(r.CPU.Vendor, r.Host.BootManager, r.Host.BootManagerConfig)
			default:
				h.Mode = "Not Loaded"
				h.ConflictLevel = "info"
				h.ConflictNote = "Load the vfio_pci kernel module to use PCIe passthrough."
			}

		case "virtmgr":
			if h.Active {
				h.Mode = "Running (Libvirt)"
				if h.ConflictNote == "" {
					h.ConflictNote = "Virt Manager & Libvirt daemon active for QEMU/KVM virtual machines."
				}
			} else {
				h.Mode = "Installed (Daemon Off)"
				h.ConflictLevel = "info"
				h.ConflictNote = "Virt Manager is installed; start libvirtd or virtqemud to manage VMs."
			}

		case "vbox":
			if kvmActive && h.Active {
				h.Mode = "Hardware Conflict"
				h.ConflictLevel = "conflict"
				h.ConflictNote = "KVM holds hardware virtualization in Linux 6.12+; unload kvm_intel/kvm_amd or boot with kvm.enable_virt_at_load=0."
			} else {
				h.Mode = "Installed"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Cannot share hardware virtualization simultaneously with active KVM VMs."
			}

		case "vmware":
			if kvmActive && h.Active {
				h.Mode = "Hardware Conflict"
				h.ConflictLevel = "conflict"
				h.ConflictNote = "VMware vmmon conflicts with active KVM hardware virtualization."
			} else {
				h.Mode = "Installed"
				h.ConflictLevel = "info"
				h.ConflictNote = "Type 2 workstation hypervisor."
			}
		}
	}
}

func analyzeLinuxGPUs(r *model.SystemReport) {
	gpuCount := len(r.GPUs)
	iommuBootHint := linuxIOMMUBootHint(r.CPU.Vendor, r.Host.BootManager, r.Host.BootManagerConfig)

	for i := range r.GPUs {
		g := &r.GPUs[i]
		isVFIO := g.KernelDriver == "vfio-pci" || g.KernelDriver == "vfio_pci"

		// 1. VFIO PCIe Passthrough check
		var vfioCheck model.PassthroughCheck
		vfioCheck.Label = "VFIO Passthrough"
		switch {
		case isVFIO && r.CPU.IOMMUAvailable && g.IOMMUGroupIsolated:
			vfioCheck.Status = "Ready"
			vfioCheck.Reason = "Bound to vfio_pci in an isolated IOMMU group."
		case !r.CPU.IOMMUAvailable:
			if g.IsPrimaryDisplay && !g.IsDiscrete && gpuCount > 1 {
				vfioCheck.Status = "Keep on Host"
				vfioCheck.Reason = "Drives host screen while discrete GPU is used for passthrough."
			} else {
				vfioCheck.Status = "Needs IOMMU"
				vfioCheck.Reason = iommuBootHint
			}
		case !g.IOMMUGroupIsolated:
			vfioCheck.Status = "Shared Group"
			vfioCheck.Reason = fmt.Sprintf("Shares IOMMU group #%d with %s.", g.IOMMUGroup, strings.Join(g.IOMMUGroupPeers, ", "))
		case g.IsPrimaryDisplay && gpuCount == 1:
			vfioCheck.Status = "Single GPU Host"
			vfioCheck.Reason = "Passing the sole display GPU stops the local desktop session."
		case g.IsPrimaryDisplay:
			vfioCheck.Status = "Host Display"
			vfioCheck.Reason = "Active desktop GPU; prefer passing the secondary discrete GPU."
		default:
			ids := strings.ToLower(g.VendorID + ":" + g.DeviceID)
			vfioCheck.Status = "Eligible"
			vfioCheck.Reason = fmt.Sprintf("Active on %s; bind %s to vfio_pci for VM passthrough.", fallbackStr(g.KernelDriver, "host"), ids)
		}

		// 2. IOMMU Isolation check
		var iommuCheck model.PassthroughCheck
		iommuCheck.Label = "IOMMU Group"
		switch {
		case !r.CPU.IOMMUAvailable || g.IOMMUGroup < 0:
			iommuCheck.Status = "Inactive"
			iommuCheck.Reason = "No IOMMU groups active in sysfs yet."
		case g.IOMMUGroupIsolated:
			iommuCheck.Status = fmt.Sprintf("Group #%d · Isolated", g.IOMMUGroup)
			if len(g.CompanionDevices) > 0 {
				iommuCheck.Reason = "Clean slot (pass GPU and companion audio together)."
			} else {
				iommuCheck.Reason = "Clean PCIe slot with no unrelated devices."
			}
		default:
			iommuCheck.Status = fmt.Sprintf("Group #%d · Shared", g.IOMMUGroup)
			iommuCheck.Reason = fmt.Sprintf("Grouped with %d other device(s).", len(g.IOMMUGroupPeers))
		}

		// 3. Host / Container Compute sharing check
		var computeCheck model.PassthroughCheck
		computeCheck.Label = "Host & Containers"
		switch {
		case isVFIO:
			computeCheck.Status = "Detached"
			computeCheck.Reason = "Reserved for VM via vfio_pci."
		case g.RenderNode != "":
			node := strings.TrimPrefix(g.RenderNode, "/dev/dri/")
			computeCheck.Status = "Ready"
			computeCheck.Reason = fmt.Sprintf("Active via %s (%s) for host & containers.", fallbackStr(g.KernelDriver, "DRM"), node)
		default:
			computeCheck.Status = "Check Driver"
			computeCheck.Reason = "No /dev/dri/renderD* node exposed."
		}

		g.Readiness.Checks = []model.PassthroughCheck{vfioCheck, iommuCheck, computeCheck}
	}
}

func buildLinuxFindings(r *model.SystemReport) {
	var findings []model.DiagnosticFinding

	if r.Control.ControllerID == "kvm" {
		findings = append(findings, model.DiagnosticFinding{
			Severity: "ok",
			Title:    "KVM Kernel Hypervisor Ready",
			Detail:   "Hardware virtualization and /dev/kvm are active in the Linux kernel.",
		})
	} else if r.Control.ControllerID == "baremetal" {
		findings = append(findings, model.DiagnosticFinding{
			Severity:   "warn",
			Title:      "KVM Kernel Modules Not Loaded",
			Detail:     r.Control.Summary,
			ActionHint: "Enable virtualization in BIOS and load kvm_intel or kvm_amd.",
		})
	}

	if !r.CPU.IOMMUAvailable {
		findings = append(findings, model.DiagnosticFinding{
			Severity:   "warn",
			Title:      "IOMMU Is Not Active for VFIO Passthrough",
			Detail:     r.CPU.IOMMUDetail,
			ActionHint: linuxIOMMUBootHint(r.CPU.Vendor, r.Host.BootManager, r.Host.BootManagerConfig),
		})
	}

	if r.DisplayMux.IsLaptop && strings.HasPrefix(r.DisplayMux.ActiveRoute, "Discrete") {
		findings = append(findings, model.DiagnosticFinding{
			Severity:   "warn",
			Title:      "MUX Switch Set to Discrete GPU Mode",
			Detail:     "Internal laptop panel is currently driven by the discrete GPU.",
			ActionHint: "Switch MUX to Hybrid mode in UEFI BIOS so the integrated GPU keeps the host display alive during passthrough.",
		})
	}

	r.Findings = findings
}

func linuxIOMMUBootHint(cpuVendor, bootMgr, bootCfg string) string {
	param := "iommu=pt"
	bios := "IOMMU"
	switch cpuVendor {
	case "GenuineIntel":
		param = "intel_iommu=on iommu=pt"
		bios = "Intel VT d"
	case "AuthenticAMD":
		param = "iommu=pt"
		bios = "AMD IOMMU"
	}

	switch bootMgr {
	case "Limine":
		cfg := fallbackStr(bootCfg, "/etc/default/limine")
		return fmt.Sprintf("Enable %s in BIOS, add '%s' to %s, and regenerate Limine entries.", bios, param, cfg)
	case "systemd boot":
		cfg := fallbackStr(bootCfg, "/boot/loader/entries/*.conf")
		return fmt.Sprintf("Enable %s in BIOS and add '%s' to %s.", bios, param, cfg)
	case "Proxmox Boot Tool":
		return fmt.Sprintf("Enable %s in BIOS, add '%s' to /etc/kernel/cmdline, and run proxmox boot tool refresh.", bios, param)
	case "GRUB":
		return fmt.Sprintf("Enable %s in BIOS, add '%s' to /etc/default/grub, and regenerate grub.cfg.", bios, param)
	case "rEFInd":
		return fmt.Sprintf("Enable %s in BIOS and add '%s' to /boot/refind_linux.conf.", bios, param)
	case "EFISTUB / UKI":
		return fmt.Sprintf("Enable %s in BIOS, add '%s' to /etc/kernel/cmdline, and rebuild your UKI.", bios, param)
	default:
		return fmt.Sprintf("Enable %s in BIOS and boot with '%s'.", bios, param)
	}
}

func cleanVirtLabel(v string) string {
	v = strings.ReplaceAll(v, "Intel VT-x", "Intel VT x")
	v = strings.ReplaceAll(v, "AMD-V", "AMD V")
	return fallbackStr(v, "Unknown")
}

func friendlyHvVendor(v string) string {
	switch v {
	case "KVMKVMKVM":
		return "KVM / Proxmox"
	case "Microsoft Hv":
		return "Microsoft Hyper V"
	case "VMwareVMware":
		return "VMware"
	case "VBoxVBoxVBox":
		return "VirtualBox"
	default:
		return v
	}
}

// ============================================================================
// Windows Analysis
// ============================================================================

func analyzeWindows(r *model.SystemReport) {
	analyzeDisplayMux(r)
	analyzeWindowsControl(r)
	analyzeWindowsHypervisorConflicts(r)
	analyzeWSLReadiness(r)
	analyzeWindowsGPUReadiness(r)
	buildWindowsFindings(r)
}

func analyzeWindowsControl(r *model.SystemReport) {
	cpuid := r.CPUID
	vbsRunning := r.Control.VBS.StatusCode == 2
	hypervFeatureEnabled := isFeatureEnabled(r.Control.OptionalFeatures, "Microsoft-Hyper-V", "Microsoft-Hyper-V-All", "Microsoft-Hyper-V-Hypervisor")
	vmpEnabled := isFeatureEnabled(r.Control.OptionalFeatures, "VirtualMachinePlatform")

	if cpuid.HypervisorPresent {
		r.Control.RingMinus1Active = true
		r.Control.StatusBadge = "Hypervisor Active"
		switch cpuid.VendorID {
		case "Microsoft Hv":
			if cpuid.HyperVRootPartition {
				switch {
				case hypervFeatureEnabled:
					r.Control.PrimaryController = "Microsoft Hyper V (Root Partition)"
					r.Control.ControllerID = "hyperv"
					r.Control.ExecutionModel = "Type 1 Hypervisor Root Partition"
					r.Control.Summary = "Hyper V controls hardware virtualization natively for VMs, GPU partitioning, and WSL 2."
				case vbsRunning && !vmpEnabled:
					r.Control.PrimaryController = "VBS / Core Isolation"
					r.Control.ControllerID = "vbs"
					r.Control.StatusBadge = "Held by VBS"
					r.Control.ExecutionModel = "Type 1 Security Hypervisor Only"
					r.Control.Summary = "Core Isolation holds the hypervisor layer even though full Hyper V management is disabled."
				case vmpEnabled:
					r.Control.PrimaryController = "Windows Hypervisor Platform (WSL 2)"
					r.Control.ControllerID = "wsl2"
					r.Control.ExecutionModel = "Type 1 Lightweight Hypervisor"
					r.Control.Summary = "Windows Hypervisor is active via Virtual Machine Platform for WSL 2 GPU sharing."
				default:
					r.Control.PrimaryController = "Windows Hypervisor (Root Partition)"
					r.Control.ControllerID = "hyperv"
					r.Control.ExecutionModel = "Type 1 Hypervisor Root Partition"
					r.Control.Summary = "Windows Hypervisor owns hardware virtualization as the host root partition."
				}
			} else {
				r.Control.PrimaryController = "Nested Guest VM (Microsoft Hyper V)"
				r.Control.ControllerID = "nested"
				r.Control.StatusBadge = "Guest VM"
				r.Control.ExecutionModel = "Inside Guest Virtual Machine"
				r.Control.Summary = "Running inside a Hyper V guest virtual machine."
			}
		default:
			vendor := friendlyHvVendor(fallbackStr(cpuid.VendorID, "Unknown Hypervisor"))
			r.Control.PrimaryController = fmt.Sprintf("Nested Guest VM (%s)", vendor)
			r.Control.ControllerID = "nested"
			if cpuid.VendorID == "VMwareVMware" {
				r.Control.ControllerID = "vmware"
			} else if cpuid.VendorID == "VBoxVBoxVBox" {
				r.Control.ControllerID = "vbox"
			}
			r.Control.StatusBadge = "Guest VM"
			r.Control.ExecutionModel = "Inside Guest Virtual Machine"
			r.Control.Summary = fmt.Sprintf("Running inside a %s virtual machine.", vendor)
		}
	} else {
		r.Control.RingMinus1Active = false
		r.Control.PrimaryController = "Bare Metal (Hypervisor Off)"
		r.Control.ControllerID = "baremetal"
		r.Control.StatusBadge = "Bare Metal"
		r.Control.ExecutionModel = "Bare Metal / Native Type 2 Eligible"
		if r.CPU.VirtualizationCapable {
			r.Control.Summary = fmt.Sprintf("%s is free for native Type 2 hypervisors; enable Hyper V for GPU partitioning and WSL 2.", cleanVirtLabel(r.CPU.VirtualizationTech))
		} else {
			r.Control.Summary = "No Type 1 hypervisor is loaded and CPU virtualization appears disabled in UEFI BIOS."
		}
	}

	osType := "Windows Client"
	if r.Host.IsServerSKU {
		osType = "Windows Server"
	} else if r.Host.ProductName != "" {
		osType = r.Host.ProductName
	}
	kern := "Windows NT"
	if r.Host.BuildNumber != "" {
		kern = "NT Build " + r.Host.BuildNumber
	}

	facts := []model.SummaryFact{
		{Label: "OS Type", Value: osType},
		{Label: "Kernel", Value: kern},
		{Label: "Boot Manager", Value: fallbackStr(r.Host.BootManager, "Windows Boot Manager")},
		{Label: "Virtualization", Value: cleanVirtLabel(r.CPU.VirtualizationTech)},
	}
	if r.Control.VBS.StatusLabel != "" {
		facts = append(facts, model.SummaryFact{Label: "VBS / Core Isolation", Value: r.Control.VBS.StatusLabel})
	}
	r.Control.Facts = facts
}

func isHyperVRootActive(r *model.SystemReport) bool {
	return r.CPUID.HypervisorPresent && r.CPUID.VendorID == "Microsoft Hv" && r.CPUID.HyperVRootPartition
}

func analyzeWindowsHypervisorConflicts(r *model.SystemReport) {
	ringMinus1HyperV := isHyperVRootActive(r)
	whpxEnabled := isFeatureEnabled(r.Control.OptionalFeatures, "HypervisorPlatform")

	for i := range r.Hypervisors {
		h := &r.Hypervisors[i]
		h.Name = strings.ReplaceAll(h.Name, "Hyper-V", "Hyper V")
		h.Category = strings.ReplaceAll(h.Category, "-", " ")
		h.ConflictLevel = "none"

		switch h.ID {
		case "hyperv":
			switch {
			case ringMinus1HyperV && h.Active:
				h.Mode = "Active"
				h.ConflictNote = "Controls hardware virtualization natively for Hyper V VMs and GPU partitioning."
			case ringMinus1HyperV && !h.Installed:
				h.Mode = "Engine Only"
				h.ConflictLevel = "info"
				h.ConflictNote = "Hypervisor loaded by VBS or WSL 2; full Hyper V management is disabled."
			case h.Installed && !ringMinus1HyperV:
				h.Mode = "Hypervisor Off"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Installed, though hypervisor launch is currently off."
			default:
				h.Mode = "Not Installed"
			}

		case "vbs":
			switch {
			case h.Active:
				h.Mode = "Running"
				if r.Control.ControllerID == "vbs" {
					h.ConflictLevel = "warning"
					h.ConflictNote = "Core Isolation holds hardware virtualization and moves VMware/VirtualBox to WHPX mode."
				} else {
					h.ConflictLevel = "info"
					h.ConflictNote = "Shares the Windows Hypervisor cleanly with Hyper V and WSL 2."
				}
			case h.Installed:
				h.Mode = "Configured (Off)"
				h.ConflictLevel = "info"
				h.ConflictNote = "Policy configured but not currently active."
			default:
				h.Mode = "Disabled"
			}

		case "wsl2":
			switch {
			case h.Active && ringMinus1HyperV:
				h.Mode = "Active"
				h.ConflictNote = "Shares Windows Hypervisor with automatic GPU paravirtualization (/dev/dxg)."
			case h.Installed && ringMinus1HyperV:
				h.Mode = "Ready"
				h.ConflictNote = "Ready to launch WSL 2 utility VMs with GPU acceleration."
			case h.Installed && !ringMinus1HyperV:
				h.Mode = "Blocked"
				h.ConflictLevel = "conflict"
				h.ConflictNote = "Requires Windows Hypervisor (Virtual Machine Platform and hypervisorlaunchtype Auto)."
			default:
				h.Mode = "Not Installed"
			}

		case "vmware":
			switch {
			case !h.Installed:
				h.Mode = "Not Installed"
			case ringMinus1HyperV:
				h.Category = "Type 2 (WHPX Mode)"
				if h.Active {
					h.Mode = "Running (WHPX)"
				} else {
					h.Mode = "WHPX Fallback"
				}
				h.ConflictLevel = "warning"
				if whpxEnabled {
					h.ConflictNote = "Runs via WHPX alongside Hyper V with reduced nested virtualization speed."
				} else {
					h.ConflictNote = "Hardware virtualization is owned by Hyper V; enable WHPX or disable Hyper V for native vmx86."
				}
			case h.Active:
				h.Mode = "Active (Native)"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Uses native vmx86 driver; enabling Hyper V switches VMware to WHPX mode."
			default:
				h.Mode = "Native Ready"
				h.ConflictLevel = "info"
				h.ConflictNote = "Installed on bare metal; switches to WHPX if Hyper V is enabled."
			}

		case "vbox":
			switch {
			case !h.Installed:
				h.Mode = "Not Installed"
			case ringMinus1HyperV:
				h.Category = "Type 2 (NEM Mode)"
				if h.Active {
					h.Mode = "Running (NEM)"
				} else {
					h.Mode = "NEM Fallback"
				}
				h.ConflictLevel = "warning"
				h.ConflictNote = "Runs in slower NEM fallback while Windows Hypervisor is active."
			case h.Active:
				h.Mode = "Active (Native)"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Native VBoxSup active; enabling Hyper V moves VirtualBox to NEM fallback."
			default:
				h.Mode = "Native Ready"
				h.ConflictLevel = "info"
				h.ConflictNote = "Installed on bare metal."
			}

		case "emulator":
			switch {
			case !h.Installed:
				h.Mode = "Not Installed"
			case ringMinus1HyperV && h.Active:
				h.Mode = "Driver Conflict"
				h.ConflictLevel = "conflict"
				h.ConflictNote = "Legacy emulator kernel driver conflicts with Hyper V."
			case ringMinus1HyperV:
				h.Mode = "Superseded"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Prefer WHPX compatible emulator builds when Hyper V is active."
			case h.Active:
				h.Mode = "Active"
				h.ConflictLevel = "warning"
				h.ConflictNote = "Emulator driver is actively using hardware virtualization."
			default:
				h.Mode = "Stopped"
			}
		}
	}
}

func analyzeWSLReadiness(r *model.SystemReport) {
	ringMinus1HyperV := isHyperVRootActive(r)
	hasModernWDDM := false
	for _, g := range r.GPUs {
		if strings.HasPrefix(g.WDDMVersion, "WDDM 3.") || g.WDDMVersion == "WDDM 2.9" {
			hasModernWDDM = true
			break
		}
	}

	if r.WSL.Installed && ringMinus1HyperV && hasModernWDDM {
		r.WSL.GPUReady = true
		r.WSL.Notes = "Ready for DirectX and CUDA GPU acceleration via /dev/dxg."
	} else if !r.WSL.Installed {
		r.WSL.Notes = "WSL is not installed."
	} else if !ringMinus1HyperV {
		r.WSL.Notes = "Inactive; enable Virtual Machine Platform and hypervisorlaunchtype Auto."
	} else {
		r.WSL.Notes = "Requires WDDM 2.9+ host GPU driver for /dev/dxg."
	}
}

func analyzeWindowsGPUReadiness(r *model.SystemReport) {
	ringMinus1HyperV := isHyperVRootActive(r)
	hypervInstalled := false
	for _, h := range r.Hypervisors {
		if h.ID == "hyperv" && h.Installed {
			hypervInstalled = true
			break
		}
	}
	edLower := strings.ToLower(r.Host.EditionID)
	isHomeSKU := edLower == "core" || edLower == "coren" || edLower == "coresinglelanguage" || strings.Contains(strings.ToLower(r.Host.ProductName), "home")
	gpuCount := len(r.GPUs)

	for i := range r.GPUs {
		g := &r.GPUs[i]
		lowerName := strings.ToLower(g.Name)
		isVirtual := (g.VendorID == "" && !strings.HasPrefix(strings.ToUpper(g.InstanceID), "PCI\\")) ||
			strings.Contains(lowerName, "microsoft basic") ||
			strings.Contains(lowerName, "virtual") ||
			strings.Contains(lowerName, "parsec") ||
			strings.Contains(lowerName, "idd")

		// 1. Hyper-V GPU-P
		switch {
		case isVirtual:
			g.Readiness.GPUPStatus = "Unsupported"
			g.Readiness.GPUPReason = "Virtual display adapter."
		case isHomeSKU:
			g.Readiness.GPUPStatus = "Unsupported"
			g.Readiness.GPUPReason = "Requires Windows Pro, Enterprise, or Server."
		case g.Partitionable && ringMinus1HyperV:
			g.Readiness.GPUPStatus = "Ready"
			g.Readiness.GPUPReason = "Partitionable GPU verified; shares safely with host."
		case !ringMinus1HyperV || !hypervInstalled:
			g.Readiness.GPUPStatus = "Needs Hyper-V"
			g.Readiness.GPUPReason = "Enable Hyper V and reboot."
		case !r.Host.IsElevated:
			g.Readiness.GPUPStatus = "Likely Ready"
			g.Readiness.GPUPReason = "Run as Administrator to verify partitionable status."
		default:
			g.Readiness.GPUPStatus = "Limited"
			g.Readiness.GPUPReason = "Not listed by Get VMHostPartitionableGpu."
		}

		// 2. Hyper-V DDA
		switch {
		case isVirtual:
			g.Readiness.DDAStatus = "Unsupported"
			g.Readiness.DDAReason = "Virtual display adapter."
		case !r.Host.IsServerSKU:
			g.Readiness.DDAStatus = "Requires Windows Server"
			g.Readiness.DDAReason = "Client Windows SKU; use GPU Partitioning or WSL 2."
		case gpuCount <= 1 || g.IsPrimaryDisplay:
			g.Readiness.DDAStatus = "Primary GPU Warning"
			g.Readiness.DDAReason = "Dismounting primary GPU blanks local host output."
		case g.LocationPath == "":
			g.Readiness.DDAStatus = "Limited"
			g.Readiness.DDAReason = "Missing PCIe Location Path."
		default:
			g.Readiness.DDAStatus = "Ready"
			g.Readiness.DDAReason = "Secondary GPU ready for Server DDA."
		}

		// 3. WSL 2 GPU-PV
		switch {
		case isVirtual:
			g.Readiness.WSL2Status = "Unsupported"
			g.Readiness.WSL2Reason = "Virtual display adapter."
		case r.WSL.GPUReady && (strings.HasPrefix(g.WDDMVersion, "WDDM 3.") || g.WDDMVersion == "WDDM 2.9"):
			g.Readiness.WSL2Status = "Ready"
			g.Readiness.WSL2Reason = fmt.Sprintf("Supported via %s (/dev/dxg).", g.WDDMVersion)
		case !r.WSL.Installed:
			g.Readiness.WSL2Status = "Needs WSL 2"
			g.Readiness.WSL2Reason = "Install WSL 2 for Linux GPU compute."
		default:
			g.Readiness.WSL2Status = "Check Drivers"
			g.Readiness.WSL2Reason = "Needs active Hypervisor and WDDM 2.9+ driver."
		}

		g.Readiness.Checks = []model.PassthroughCheck{
			{Label: "Hyper V GPU P", Status: strings.ReplaceAll(g.Readiness.GPUPStatus, "-", " "), Reason: g.Readiness.GPUPReason},
			{Label: "Hyper V DDA", Status: g.Readiness.DDAStatus, Reason: g.Readiness.DDAReason},
			{Label: "WSL 2 GPU", Status: g.Readiness.WSL2Status, Reason: g.Readiness.WSL2Reason},
		}
	}
}

func buildWindowsFindings(r *model.SystemReport) {
	var findings []model.DiagnosticFinding

	switch r.Control.ControllerID {
	case "hyperv":
		findings = append(findings, model.DiagnosticFinding{
			Severity: "ok",
			Title:    "Hyper V Active (Root Partition)",
			Detail:   "Ready for Hyper V GPU Partitioning VMs and WSL 2 GPU workloads.",
		})
	case "vbs":
		findings = append(findings, model.DiagnosticFinding{
			Severity:   "warn",
			Title:      "VBS Holds Virtualization Without Full Hyper V",
			Detail:     "Memory Integrity has loaded the Windows Hypervisor, moving VMware/VirtualBox into WHPX mode.",
			ActionHint: "Enable Hyper V for GPU Partitioning, or disable Core Isolation for native Type 2 hypervisors.",
		})
	case "baremetal":
		findings = append(findings, model.DiagnosticFinding{
			Severity:   "warn",
			Title:      "Windows Hypervisor Is Off",
			Detail:     "GPU Partitioning and WSL 2 require an active Windows Hypervisor.",
			ActionHint: "Enable Hyper V and set 'bcdedit /set hypervisorlaunchtype auto'.",
		})
	}

	for _, h := range r.Hypervisors {
		if (h.ID == "vmware" || h.ID == "vbox" || h.ID == "emulator") && h.Installed && h.ConflictLevel == "conflict" {
			findings = append(findings, model.DiagnosticFinding{
				Severity: "error",
				Title:    fmt.Sprintf("%s Conflict (%s)", h.Name, h.Mode),
				Detail:   h.ConflictNote,
			})
		}
	}

	r.Findings = findings
}

// ============================================================================
// Generic Fallback (macOS / BSD)
// ============================================================================

func analyzeGeneric(r *model.SystemReport) {
	r.Control.PrimaryController = fmt.Sprintf("%s Host", r.Host.OS)
	r.Control.ControllerID = "baremetal"
	r.Control.StatusBadge = "Unsupported OS"
	r.Control.ExecutionModel = "Host OS"
	r.Control.Summary = fmt.Sprintf("Hardware probe for %s is not implemented yet.", r.Host.OS)
	r.Control.Facts = []model.SummaryFact{
		{Label: "OS Type", Value: r.Host.OS},
		{Label: "Virtualization", Value: cleanVirtLabel(r.CPU.VirtualizationTech)},
	}
}

func isFeatureEnabled(features []model.OptionalFeature, names ...string) bool {
	for _, f := range features {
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

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
