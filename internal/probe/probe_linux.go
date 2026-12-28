//go:build linux

package probe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/tech-house-blr/iomux/internal/analyzer"
	"github.com/tech-house-blr/iomux/internal/model"
)

func probePlatform(ctx context.Context) (*model.SystemReport, error) {
	rawCmdline := readTrimmedFile("/proc/cmdline")
	hostInfo := probeLinuxHostInfo(rawCmdline)
	cpuInfo, cpuidInfo := ProbeCPUID()
	enrichLinuxCPUAndIOMMU(&cpuInfo, rawCmdline)

	mods := readLoadedKernelModules()
	procs := scanLinuxProcesses()

	gpus := probeLinuxGPUs(ctx, hostInfo.KernelVersion)
	markStagedVFIOGPUs(gpus, hostInfo.BootManagerConfig)
	monitors := probeLinuxMonitors(gpus, mods, procs)
	muxInfo := probeLinuxDisplayMux(gpus, mods)
	iommuInfo := probeLinuxIOMMUInfo(hostInfo, cpuInfo, rawCmdline)
	type1VMs, otherVMs := probeLinuxVMs(ctx, procs)
	assignGPUOwners(gpus, type1VMs, otherVMs)
	hvEntries := buildLinuxHypervisors(cpuidInfo, cpuInfo, mods, procs, gpus, type1VMs)

	report := &model.SystemReport{
		SchemaVersion: model.SchemaVersion,
		Timestamp:     time.Now().UTC(),
		Host:          hostInfo,
		CPU:           cpuInfo,
		CPUID:         cpuidInfo,
		Hypervisors:   hvEntries,
		Type1VMs:      type1VMs,
		OtherVMs:      otherVMs,
		GPUs:          gpus,
		Monitors:      monitors,
		DisplayMux:    muxInfo,
		IOMMU:         iommuInfo,
	}

	analyzer.Analyze(report)
	return report, nil
}

var vfioIDsParamRe = regexp.MustCompile(`(?i)(?:vfio[-_]pci\.ids=|options\s+vfio[-_]pci\s+ids=)([0-9a-f:,]+)`)

func collectVFIOIDs(text string, into map[string]bool) {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, m := range vfioIDsParamRe.FindAllStringSubmatch(trimmed, -1) {
			if len(m) < 2 {
				continue
			}
			for _, part := range strings.Split(m[1], ",") {
				id := strings.ToLower(strings.TrimSpace(part))
				if id != "" {
					into[id] = true
				}
			}
		}
	}
}

func markStagedVFIOGPUs(gpus []model.GPUDevice, bootCfgPath string) {
	if len(gpus) == 0 {
		return
	}
	staged := make(map[string]bool)
	const maxCandidates = 64
	candidates := []string{"/etc/modprobe.d/iomux-vfio.conf"}
	// Also honor manual VFIO setups in any modprobe.d drop-in.
	if m, _ := filepath.Glob("/etc/modprobe.d/*.conf"); len(m) > 0 {
		candidates = append(candidates, m...)
	}
	if bootCfgPath != "" {
		if strings.Contains(bootCfgPath, "*") {
			if m, _ := filepath.Glob(bootCfgPath); len(m) > 0 {
				candidates = append(candidates, m...)
			}
		} else {
			candidates = append(candidates, bootCfgPath)
		}
	}
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}
	for _, p := range candidates {
		raw, err := readBoundedFile(p, 128*1024)
		if err != nil {
			continue
		}
		collectVFIOIDs(string(raw), staged)
	}
	if len(staged) == 0 {
		return
	}
	for i := range gpus {
		v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(gpus[i].VendorID)), "0x")
		d := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(gpus[i].DeviceID)), "0x")
		if v != "" && d != "" && staged[v+":"+d] {
			gpus[i].VFIOBootStaged = true
		}
	}
}

func probeLinuxHostInfo(rawCmdline string) model.HostInfo {
	hostname, _ := os.Hostname()
	kernelVer := readTrimmedFile("/proc/sys/kernel/osrelease")
	safeCmdline := sanitizeKernelCmdline(rawCmdline)

	osRel := parseOSRelease("/etc/os-release")
	productName := osRel["PRETTY_NAME"]
	if productName == "" {
		productName = osRel["NAME"]
	}
	if productName == "" {
		productName = "Linux"
	}
	versionID := osRel["VERSION_ID"]
	editionID := osRel["ID"]

	isProxmox := dirExists("/etc/pve") || fileExists("/usr/bin/pveversion")
	if isProxmox && !strings.Contains(strings.ToLower(productName), "proxmox") {
		productName = "Proxmox VE (" + productName + ")"
	}

	firmware := "BIOS / Legacy"
	if dirExists("/sys/firmware/efi") || procMountsHas("efivarfs") {
		firmware = "UEFI"
	}

	bootMgr, bootCfg := probeLinuxBootManager(isProxmox)

	return model.HostInfo{
		Hostname:          hostname,
		OS:                "linux",
		Arch:              "amd64",
		ProductName:       productName,
		EditionID:         editionID,
		DisplayVersion:    versionID,
		BuildNumber:       kernelVer,
		KernelVersion:     kernelVer,
		KernelCmdline:     safeCmdline,
		InstallationType:  map[bool]string{true: "Hypervisor Host", false: "Desktop / Workstation"}[isProxmox],
		IsServerSKU:       isProxmox,
		IsElevated:        os.Geteuid() == 0,
		FirmwareType:      firmware,
		BootManager:       bootMgr,
		BootManagerConfig: bootCfg,
	}
}

// probeLinuxBootManager identifies the active Linux boot manager using UEFI
// runtime variables (LoaderInfo, BootCurrent -> BootXXXX) first, then falling
// back to bootloader config files and installed tooling.
func probeLinuxBootManager(isProxmox bool) (name string, configPath string) {
	// 1. Check systemd Boot Loader Interface LoaderInfo EFI variable
	if loader := readEFIVarUTF16("/sys/firmware/efi/efivars/LoaderInfo-4a67b082-0a4c-41cf-b6c7-440b29bb8c4f"); loader != "" {
		if m, cfg := classifyBootManagerToken(loader, isProxmox); m != "" {
			return m, cfg
		}
	}

	// 2. Check UEFI BootCurrent -> BootXXXX entry description & EFI binary path
	if curBytes, err := readBoundedFile("/sys/firmware/efi/efivars/BootCurrent-8be4df61-93ca-11d2-aa0d-00e098032b8c", 16); err == nil && len(curBytes) >= 6 {
		bootNum := binary.LittleEndian.Uint16(curBytes[4:6])
		entryPath := fmt.Sprintf("/sys/firmware/efi/efivars/Boot%04X-8be4df61-93ca-11d2-aa0d-00e098032b8c", bootNum)
		if raw, err := readBoundedFile(entryPath, 4096); err == nil && len(raw) > 10 {
			decoded := decodeUTF16LEBestEffort(raw[10:])
			if m, cfg := classifyBootManagerToken(decoded, isProxmox); m != "" {
				return m, cfg
			}
		}
	}

	// 3. Filesystem / config / installed tool detection
	// Proxmox VE ZFS/ESP boot tool
	if isProxmox && (fileExists("/etc/kernel/cmdline") || commandExists("proxmox-boot-tool")) {
		return "Proxmox Boot Tool", "/etc/kernel/cmdline"
	}

	// Limine (CachyOS, Arch, EndeavourOS, etc.)
	for _, p := range []string{
		"/etc/default/limine",
		"/etc/limine-entry-tool.conf",
		"/etc/limine-snapper-sync.conf",
		"/boot/limine.conf",
		"/boot/limine/limine.conf",
		"/efi/limine.conf",
		"/boot/efi/limine.conf",
	} {
		if fileExists(p) {
			return "Limine", limineConfigPath()
		}
	}
	if commandExists("limine") || commandExists("limine-mkinitcpio") {
		return "Limine", limineConfigPath()
	}

	// rEFInd
	for _, p := range []string{
		"/boot/refind_linux.conf",
		"/boot/EFI/refind/refind.conf",
		"/boot/efi/EFI/refind/refind.conf",
		"/efi/EFI/refind/refind.conf",
	} {
		if fileExists(p) {
			return "rEFInd", "/boot/refind_linux.conf"
		}
	}
	if commandExists("refind-install") {
		return "rEFInd", "/boot/refind_linux.conf"
	}

	// systemd-boot (check loader.conf or sdboot-manage, NOT bootctl binary alone)
	for _, p := range []string{
		"/etc/sdboot-manage.conf",
		"/boot/loader/loader.conf",
		"/efi/loader/loader.conf",
		"/boot/efi/loader/loader.conf",
	} {
		if fileExists(p) {
			return "systemd boot", systemdBootConfigPath()
		}
	}

	// GRUB / GRUB 2
	for _, p := range []string{
		"/etc/default/grub",
		"/boot/grub/grub.cfg",
		"/boot/grub2/grub.cfg",
		"/boot/efi/EFI/grub/grub.cfg",
	} {
		if fileExists(p) {
			return "GRUB", "/etc/default/grub"
		}
	}
	if commandExists("grub-mkconfig") || commandExists("grub2-mkconfig") {
		return "GRUB", "/etc/default/grub"
	}

	// UKI / EFISTUB direct kernel boot
	if fileExists("/etc/kernel/cmdline") {
		return "EFISTUB / UKI", "/etc/kernel/cmdline"
	}

	// Syslinux / EXTLINUX
	for _, p := range []string{"/boot/syslinux/syslinux.cfg", "/boot/extlinux/extlinux.conf"} {
		if fileExists(p) {
			return "Syslinux", p
		}
	}

	return "Unknown", ""
}

func classifyBootManagerToken(s string, isProxmox bool) (string, string) {
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "limine"):
		return "Limine", limineConfigPath()
	case strings.Contains(lower, "systemd-boot") || strings.Contains(lower, "systemd boot") || strings.Contains(lower, "gummiboot"):
		if isProxmox {
			return "Proxmox Boot Tool", "/etc/kernel/cmdline"
		}
		return "systemd boot", systemdBootConfigPath()
	case strings.Contains(lower, "refind"):
		return "rEFInd", "/boot/refind_linux.conf"
	case strings.Contains(lower, "grub"):
		return "GRUB", "/etc/default/grub"
	case strings.Contains(lower, "syslinux") || strings.Contains(lower, "extlinux"):
		return "Syslinux", "/boot/syslinux/syslinux.cfg"
	case strings.Contains(lower, "vmlinuz") || strings.Contains(lower, "linux.efi"):
		return "EFISTUB / UKI", "/etc/kernel/cmdline"
	}
	return "", ""
}

func limineConfigPath() string {
	if fileExists("/etc/default/limine") || fileExists("/etc/limine-entry-tool.conf") || commandExists("limine-mkinitcpio") {
		return "/etc/default/limine"
	}
	for _, p := range []string{"/boot/limine.conf", "/boot/limine/limine.conf", "/efi/limine.conf"} {
		if fileExists(p) {
			return p
		}
	}
	return "/boot/limine.conf"
}

func systemdBootConfigPath() string {
	if fileExists("/etc/sdboot-manage.conf") {
		return "/etc/sdboot-manage.conf"
	}
	return "/boot/loader/entries/*.conf"
}

func readEFIVarUTF16(path string) string {
	raw, err := readBoundedFile(path, 4096)
	if err != nil || len(raw) <= 4 {
		return ""
	}
	return decodeUTF16LEBestEffort(raw[4:])
}

func decodeUTF16LEBestEffort(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	u16 := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		v := binary.LittleEndian.Uint16(b[i : i+2])
		if v == 0 {
			u16 = append(u16, ' ')
			continue
		}
		if v >= 0x20 && v <= 0x7E {
			u16 = append(u16, v)
		}
	}
	return strings.TrimSpace(string(utf16.Decode(u16)))
}

func enrichLinuxCPUAndIOMMU(cpu *model.CPUInfo, cmdline string) {
	// Fallback check via /proc/cpuinfo if CPUID virtualization flag was masked
	if !cpu.VirtualizationCapable {
		if data, err := readBoundedFile("/proc/cpuinfo", 512*1024); err == nil {
			text := string(data)
			if strings.Contains(text, " vmx ") || strings.Contains(text, " vmx\n") {
				cpu.VirtualizationCapable = true
				cpu.VirtualizationTech = "Intel VT-x (VMX)"
			} else if strings.Contains(text, " svm ") || strings.Contains(text, " svm\n") {
				cpu.VirtualizationCapable = true
				cpu.VirtualizationTech = "AMD-V (SVM)"
			}
		}
	}

	groups, _ := os.ReadDir("/sys/kernel/iommu_groups")
	iommuUnits, _ := os.ReadDir("/sys/class/iommu")
	groupCount := len(groups)

	if groupCount > 0 {
		cpu.IOMMUAvailable = true
		mode := ""
		if strings.Contains(cmdline, "iommu=pt") {
			mode = ", passthrough DMA"
		}
		cpu.IOMMUDetail = fmt.Sprintf("Active (%d IOMMU groups%s)", groupCount, mode)
		return
	}

	cpu.IOMMUAvailable = false
	switch cpu.Vendor {
	case "GenuineIntel":
		if strings.Contains(cmdline, "intel_iommu=on") {
			cpu.IOMMUDetail = "Disabled in UEFI BIOS (enable Intel VT-d)"
		} else if len(iommuUnits) > 0 {
			cpu.IOMMUDetail = "Inactive — add 'intel_iommu=on iommu=pt' to kernel cmdline"
		} else {
			cpu.IOMMUDetail = "Inactive — enable VT-d in BIOS and add 'intel_iommu=on iommu=pt'"
		}
	case "AuthenticAMD":
		if strings.Contains(cmdline, "amd_iommu=off") {
			cpu.IOMMUDetail = "Disabled via amd_iommu=off kernel parameter"
		} else {
			cpu.IOMMUDetail = "Inactive — enable IOMMU in UEFI BIOS and add 'iommu=pt'"
		}
	default:
		cpu.IOMMUDetail = "No active IOMMU groups in /sys/kernel/iommu_groups"
	}
}

type linuxProcInfo struct {
	names    map[string]bool
	cmdlines [][]string
}

func scanLinuxProcesses() linuxProcInfo {
	info := linuxProcInfo{names: make(map[string]bool)}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return info
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid := e.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		comm := readTrimmedFile(filepath.Join("/proc", pid, "comm"))
		if comm != "" {
			info.names[strings.ToLower(comm)] = true
		}
		if strings.HasPrefix(comm, "qemu-system-") || comm == "kvm" {
			if raw, err := readBoundedFile(filepath.Join("/proc", pid, "cmdline"), 64*1024); err == nil && len(raw) > 0 {
				parts := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
				info.cmdlines = append(info.cmdlines, parts)
			}
		}
	}
	return info
}

func readLoadedKernelModules() map[string]bool {
	mods := make(map[string]bool)
	f, err := os.Open("/proc/modules")
	if err != nil {
		return mods
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 0 {
			mods[fields[0]] = true
		}
	}
	if sc.Err() != nil {
		return mods
	}
	return mods
}

func buildLinuxHypervisors(
	cpuidInfo model.CPUIDHypervisorInfo,
	cpuInfo model.CPUInfo,
	mods map[string]bool,
	procs linuxProcInfo,
	gpus []model.GPUDevice,
	type1VMs []model.VirtualMachine,
) []model.HypervisorEntry {
	var list []model.HypervisorEntry

	// 1. Linux KVM (In-Kernel Type-1 Hypervisor)
	kvmBase := mods["kvm"]
	kvmVendorName := "kvm_intel"
	if cpuInfo.Vendor == "AuthenticAMD" {
		kvmVendorName = "kvm_amd"
	}
	kvmVendor := mods["kvm_intel"] || mods["kvm_amd"]
	devKVM := fileExists("/dev/kvm")
	qemuBin := commandExists("qemu-system-x86_64") || commandExists("virsh") || commandExists("qm")

	var kvmDrivers []model.DriverStatus
	kvmDrivers = append(kvmDrivers, model.DriverStatus{
		Name:      "kvm",
		Installed: kvmBase || devKVM,
		Running:   kvmBase,
		State:     boolState(kvmBase, "Loaded", "Not Loaded"),
	})
	kvmDrivers = append(kvmDrivers, model.DriverStatus{
		Name:      kvmVendorName,
		Installed: kvmVendor || devKVM,
		Running:   kvmVendor,
		State:     boolState(kvmVendor, "Loaded", "Not Loaded"),
	})
	if nested := readTrimmedFile("/sys/module/" + kvmVendorName + "/parameters/nested"); nested != "" {
		nestedOn := nested == "Y" || nested == "1"
		kvmDrivers = append(kvmDrivers, model.DriverStatus{
			Name:      "nested",
			Installed: true,
			Running:   nestedOn,
			State:     boolState(nestedOn, "On", "Off"),
		})
	}

	var kvmProcs []string
	for _, p := range []string{"libvirtd", "virtqemud", "qemu-system-x86", "pvedaemon"} {
		if procs.names[p] {
			kvmProcs = append(kvmProcs, p)
		}
	}

	list = append(list, model.HypervisorEntry{
		ID:               "kvm",
		Name:             "Linux KVM",
		Category:         "In-Kernel Type-1 Hypervisor",
		Installed:        kvmBase || devKVM || qemuBin,
		Active:           kvmVendor && devKVM,
		OwnsRingMinus1:   kvmVendor && !cpuidInfo.HypervisorPresent,
		Drivers:          kvmDrivers,
		RunningProcesses: kvmProcs,
	})

	// 2. VFIO Passthrough Stack
	devVFIO := fileExists("/dev/vfio/vfio")
	vfioMod := mods["vfio"] || devVFIO
	vfioPCI := mods["vfio_pci"]
	vfioBound := 0
	for _, g := range gpus {
		if g.KernelDriver == "vfio-pci" {
			vfioBound++
		}
	}

	vfioDrivers := []model.DriverStatus{
		{
			Name:      "vfio",
			Installed: vfioMod,
			Running:   vfioMod,
			State:     boolState(vfioMod, "Available", "Not Loaded"),
		},
		{
			Name:      "vfio-pci",
			Installed: vfioPCI || vfioBound > 0 || vfioMod,
			Running:   vfioPCI || vfioBound > 0,
			State:     boolState(vfioPCI || vfioBound > 0, "Loaded", "Standby (modprobe on bind)"),
		},
	}

	list = append(list, model.HypervisorEntry{
		ID:        "vfio",
		Name:      "VFIO PCIe Passthrough",
		Category:  "Kernel IOMMU Driver",
		Installed: vfioMod,
		Active:    (vfioPCI || vfioBound > 0) && cpuInfo.IOMMUAvailable,
		Drivers:   vfioDrivers,
	})

	// 2b. Virt Manager (Libvirt / QEMU)
	hasVirtMgr := commandExists("virt-manager")
	hasVirsh := commandExists("virsh")
	hasLibvirtd := commandExists("libvirtd") || commandExists("virtqemud") || dirExists("/etc/libvirt/qemu")
	if hasVirtMgr || hasVirsh || hasLibvirtd {
		sockActive := pathExists("/run/libvirt/libvirt-sock") ||
			pathExists("/run/libvirt/virtqemud-sock") ||
			pathExists("/var/run/libvirt/libvirt-sock") ||
			pathExists("/var/run/libvirt/virtqemud-sock")
		daemonRunning := sockActive || procs.names["libvirtd"] || procs.names["virtqemud"]
		virtVMs := 0
		for _, vm := range type1VMs {
			if vm.HypervisorID == "virtmgr" || vm.HypervisorID == "kvm" {
				virtVMs++
			}
		}
		var vmDrivers []model.DriverStatus
		if hasVirtMgr {
			vmDrivers = append(vmDrivers, model.DriverStatus{
				Name:      "virt_manager",
				Installed: true,
				Running:   true,
				State:     "Installed",
			})
		}
		if hasLibvirtd || hasVirsh {
			vmDrivers = append(vmDrivers, model.DriverStatus{
				Name:      "libvirt",
				Installed: true,
				Running:   daemonRunning || virtVMs > 0,
				State:     boolState(daemonRunning || virtVMs > 0, "Active", "Stopped"),
			})
		}
		if qemuBin {
			vmDrivers = append(vmDrivers, model.DriverStatus{
				Name:      "qemu",
				Installed: true,
				Running:   true,
				State:     "Installed",
			})
		}
		note := "Libvirt & QEMU VM manager."
		if virtVMs == 1 {
			note = "1 virtual machine managed via Libvirt (qemu:///system)."
		} else if virtVMs > 1 {
			note = fmt.Sprintf("%d virtual machines managed via Libvirt.", virtVMs)
		}
		list = append(list, model.HypervisorEntry{
			ID:               "virtmgr",
			Name:             "Virt Manager",
			Category:         "Libvirt / QEMU Front End",
			Installed:        true,
			Active:           daemonRunning || virtVMs > 0,
			ConflictNote:     note,
			Drivers:          vmDrivers,
			RunningProcesses: kvmProcs,
		})
	}

	// 3. Optional Competing Type-2 Hypervisors — ONLY include when installed or loaded
	vboxLoaded := mods["vboxdrv"]
	vboxInstalled := vboxLoaded || commandExists("VBoxManage") || commandExists("vboxmanage")
	if vboxInstalled {
		list = append(list, model.HypervisorEntry{
			ID:        "vbox",
			Name:      "Oracle VirtualBox",
			Category:  "Type-2 Hypervisor",
			Installed: true,
			Active:    vboxLoaded || procs.names["virtualboxvm"] || procs.names["vboxheadless"],
			Drivers: []model.DriverStatus{
				{Name: "vboxdrv", Installed: true, Running: vboxLoaded, State: boolState(vboxLoaded, "Loaded", "Stopped")},
			},
		})
	}

	vmwLoaded := mods["vmmon"]
	vmwInstalled := vmwLoaded || commandExists("vmware") || commandExists("vmrun")
	if vmwInstalled {
		list = append(list, model.HypervisorEntry{
			ID:        "vmware",
			Name:      "VMware Workstation",
			Category:  "Type-2 Hypervisor",
			Installed: true,
			Active:    vmwLoaded || procs.names["vmware-vmx"],
			Drivers: []model.DriverStatus{
				{Name: "vmmon", Installed: true, Running: vmwLoaded, State: boolState(vmwLoaded, "Loaded", "Stopped")},
			},
		})
	}

	return list
}

type nvidiaSMIInfo struct {
	name      string
	vramBytes uint64
	driverVer string
}

func queryNvidiaSMI(ctx context.Context) map[string]nvidiaSMIInfo {
	out := make(map[string]nvidiaSMIInfo)
	nvBin, ok := trustedLinuxBinary("nvidia-smi")
	if !ok {
		return out
	}
	raw, err := runBoundedCommand(ctx, 2*time.Second, nvBin,
		"--query-gpu=pci.bus_id,name,memory.total,driver_version",
		"--format=csv,noheader,nounits",
	)
	if err != nil {
		return out
	}

	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		parts := strings.Split(sc.Text(), ",")
		if len(parts) < 4 {
			continue
		}
		bdf := normalizeBDF(strings.TrimSpace(parts[0]))
		mib, _ := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
		out[bdf] = nvidiaSMIInfo{
			name:      strings.TrimSpace(parts[1]),
			vramBytes: mib * 1024 * 1024,
			driverVer: strings.TrimSpace(parts[3]),
		}
	}
	return out
}

func normalizeBDF(bdf string) string {
	bdf = strings.ToLower(strings.TrimSpace(bdf))
	// nvidia-smi often emits 8-digit domain 00000000:01:00.0 -> normalize to 0000:01:00.0
	if idx := strings.IndexByte(bdf, ':'); idx > 4 {
		dom := strings.TrimLeft(bdf[:idx], "0")
		if dom == "" {
			dom = "0"
		}
		bdf = fmt.Sprintf("%04s%s", dom, bdf[idx:])
		bdf = strings.ReplaceAll(bdf, " ", "0")
	}
	return bdf
}

func probeLinuxGPUs(ctx context.Context, kernelVer string) []model.GPUDevice {
	entries, err := os.ReadDir("/sys/bus/pci/devices")
	if err != nil {
		return nil
	}

	type rawPCIGPU struct {
		bdf    string
		dir    string
		venHex string
		devHex string
		subVen string
		subDev string
		class  string
	}

	var candidates []rawPCIGPU
	neededVendors := make(map[string]bool)

	for _, e := range entries {
		bdf := e.Name()
		dir := filepath.Join("/sys/bus/pci/devices", bdf)
		cls := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(dir, "class"))), "0x")
		// PCI base class 03 = Display controller (0300 VGA, 0302 3D controller, 0380 Display)
		if !strings.HasPrefix(cls, "03") {
			continue
		}
		ven := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(dir, "vendor"))), "0x")
		dev := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(dir, "device"))), "0x")
		subVen := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(dir, "subsystem_vendor"))), "0x")
		subDev := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(dir, "subsystem_device"))), "0x")
		neededVendors[ven] = true

		candidates = append(candidates, rawPCIGPU{
			bdf:    strings.ToLower(bdf),
			dir:    dir,
			venHex: ven,
			devHex: dev,
			subVen: subVen,
			subDev: subDev,
			class:  cls,
		})
	}

	if len(candidates) == 0 {
		return nil
	}

	pciNames := lookupPCIDeviceNames(neededVendors)
	nvSMI := queryNvidiaSMI(ctx)
	nvProcVer := parseNvidiaProcVersion()

	var gpus []model.GPUDevice
	anyEnabledOutput := false

	for _, c := range candidates {
		venUpper := strings.ToUpper(c.venHex)
		devUpper := strings.ToUpper(c.devHex)
		vendor, vendorKey := classifyGPUVendor(venUpper, "", "")

		// 1. Model Name resolution: NVIDIA procfs/smi -> pci.ids -> fallback
		name := ""
		if smi, ok := nvSMI[c.bdf]; ok && smi.name != "" {
			name = smi.name
		}
		if name == "" {
			name = readNvidiaProcModel(c.bdf)
		}
		if name == "" {
			rawName := pciNames[c.venHex+":"+c.devHex]
			name = cleanPCIGPUName(vendor, rawName)
		}
		if name == "" {
			name = fmt.Sprintf("%s Graphics [%s:%s]", vendor, venUpper, devUpper)
		}

		// 2. Kernel driver & version
		driver := ""
		if link, err := os.Readlink(filepath.Join(c.dir, "driver")); err == nil {
			driver = filepath.Base(link)
		}
		driverVer := ""
		if smi, ok := nvSMI[c.bdf]; ok && smi.driverVer != "" {
			driverVer = smi.driverVer
		}
		if driverVer == "" && (driver == "nvidia" || vendorKey == "nvidia") && nvProcVer != "" {
			driverVer = nvProcVer
		}
		if driverVer == "" && driver != "" {
			driverVer = readTrimmedFile(filepath.Join("/sys/module", strings.ReplaceAll(driver, "-", "_"), "version"))
		}
		if driverVer == "" && driver != "" {
			shortKernel := kernelVer
			if idx := strings.IndexByte(shortKernel, '-'); idx > 0 {
				shortKernel = shortKernel[:idx]
			}
			if shortKernel != "" {
				driverVer = "kernel " + shortKernel
			}
		}

		// 3. DRM render node, internal panel link, & external outputs
		drmInfo := probeDRMForPCI(c.dir)
		if drmInfo.anyEnabled {
			anyEnabledOutput = true
		}
		bootVGA := readTrimmedFile(filepath.Join(c.dir, "boot_vga")) == "1"

		// 4. VRAM detection
		var vram uint64
		if rawVRAM := readTrimmedFile(filepath.Join(c.dir, "mem_info_vram_total")); rawVRAM != "" {
			vram, _ = strconv.ParseUint(rawVRAM, 10, 64)
		}
		if vram == 0 {
			if smi, ok := nvSMI[c.bdf]; ok && smi.vramBytes > 0 {
				vram = smi.vramBytes
			}
		}
		isDiscrete := isLikelyDiscreteGPU(vendorKey, name, vram)
		// On Linux, an Intel GPU on root bus 0000:00:* (e.g. 0000:00:02.0) is always integrated.
		if vendorKey == "intel" && strings.HasPrefix(c.bdf, "0000:00:") {
			isDiscrete = false
		}
		if vram == 0 && isDiscrete {
			vram = estimateDiscreteBARBytes(filepath.Join(c.dir, "resource"))
		}

		// 5. Companion functions on the same PCI slot (e.g. 0000:01:00.1 Audio) & IOMMU group
		companions := findCompanionFunctions(c.bdf)
		iommuGroup, isolated, peers := inspectIOMMUGroup(c.dir, c.bdf)

		gpus = append(gpus, model.GPUDevice{
			Name:               name,
			Vendor:             vendor,
			VendorKey:          vendorKey,
			VendorID:           venUpper,
			DeviceID:           devUpper,
			InstanceID:         c.bdf,
			LocationPath:       c.bdf,
			VRAMBytes:          vram,
			VRAMDisplay:        formatVRAM(vram),
			KernelDriver:       driver,
			DriverVersion:      driverVer,
			DriverProvider:     vendor,
			IOMMUGroup:         iommuGroup,
			IOMMUGroupIsolated: isolated,
			IOMMUGroupPeers:    peers,
			CompanionDevices:   companions,
			RenderNode:         drmInfo.renderNode,
			ConnectedOutputs:   drmInfo.connected,
			AttachedDisplays:   drmInfo.displays,
			ExternalPorts:      drmInfo.externalPorts,
			HasInternalPanel:   drmInfo.hasInternalPanel,
			Status:             "OK",
			IsPrimaryDisplay:   drmInfo.anyEnabled || bootVGA,
			IsDiscrete:         isDiscrete,
		})
	}

	// If one GPU has a live enabled panel, refine IsPrimaryDisplay so an idle boot_vga isn't mislabeled
	if anyEnabledOutput {
		for i := range gpus {
			if len(gpus[i].ConnectedOutputs) == 0 && gpus[i].IsDiscrete {
				// Keep boot_vga if it actually has outputs, otherwise non-connected discrete GPU is secondary
				bootVGA := readTrimmedFile(filepath.Join("/sys/bus/pci/devices", gpus[i].LocationPath, "boot_vga")) == "1"
				if !bootVGA {
					gpus[i].IsPrimaryDisplay = false
				}
			}
		}
	}

	// Sort discrete GPUs first so passthrough targets lead the list
	sort.SliceStable(gpus, func(i, j int) bool {
		if gpus[i].IsDiscrete != gpus[j].IsDiscrete {
			return gpus[i].IsDiscrete
		}
		if gpus[i].IsPrimaryDisplay != gpus[j].IsPrimaryDisplay {
			return !gpus[i].IsPrimaryDisplay
		}
		return gpus[i].LocationPath < gpus[j].LocationPath
	})
	for i := range gpus {
		gpus[i].Index = i
	}

	return gpus
}

type pciDRMInfo struct {
	renderNode       string
	connected        []string
	displays         []model.AttachedDisplay
	externalPorts    []string
	hasInternalPanel bool
	anyEnabled       bool
}

func probeDRMForPCI(pciDir string) pciDRMInfo {
	var out pciDRMInfo
	drmDir := filepath.Join(pciDir, "drm")
	entries, err := os.ReadDir(drmDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "renderD") {
			out.renderNode = "/dev/dri/" + n
			continue
		}
		if strings.HasPrefix(n, "card") && !strings.Contains(n, "-") {
			cardDir := filepath.Join(drmDir, n)
			sub, _ := os.ReadDir(cardDir)
			for _, s := range sub {
				sn := s.Name()
				if !strings.HasPrefix(sn, n+"-") {
					continue
				}
				connDir := filepath.Join(cardDir, sn)
				rawPort := strings.TrimPrefix(sn, n+"-")
				cleanPort := strings.ReplaceAll(rawPort, "-", " ")
				upperPort := strings.ToUpper(rawPort)
				isInternal := strings.HasPrefix(upperPort, "EDP") || strings.HasPrefix(upperPort, "LVDS") || strings.HasPrefix(upperPort, "DSI")
				if isInternal {
					out.hasInternalPanel = true
				} else {
					out.externalPorts = append(out.externalPorts, cleanPort)
				}
				status := readTrimmedFile(filepath.Join(connDir, "status"))
				enabled := readTrimmedFile(filepath.Join(connDir, "enabled"))
				dpms := readTrimmedFile(filepath.Join(connDir, "dpms"))
				if enabled == "enabled" {
					out.anyEnabled = true
				}
				if status == "connected" {
					out.connected = append(out.connected, cleanPort)
					dispStatus := "Connected"
					if enabled == "enabled" && (dpms == "" || strings.EqualFold(dpms, "On")) {
						dispStatus = "Active"
					} else if enabled == "enabled" || strings.EqualFold(dpms, "Standby") || strings.EqualFold(dpms, "Suspend") || strings.EqualFold(dpms, "Off") {
						dispStatus = "Standby"
					}
					monName := parseEDIDMonitorName(filepath.Join(connDir, "edid"))
					if monName == "" {
						if isInternal {
							monName = "Internal Panel"
						} else {
							monName = "External Monitor"
						}
					}
					res := firstLineOfFile(filepath.Join(connDir, "modes"))
					out.displays = append(out.displays, model.AttachedDisplay{
						Port:       cleanPort,
						Name:       monName,
						Resolution: res,
						Status:     dispStatus,
						IsInternal: isInternal,
					})
				}
			}
		}
	}
	return out
}

func firstLineOfFile(path string) string {
	b, err := readBoundedFile(path, 2048)
	if err != nil || len(b) == 0 {
		return ""
	}
	line := string(b)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	return stripControlChars(strings.TrimSpace(line))
}

func probeLinuxIOMMUInfo(host model.HostInfo, cpu model.CPUInfo, rawCmdline string) model.IOMMUInfo {
	groups, _ := os.ReadDir("/sys/kernel/iommu_groups")
	groupCount := len(groups)

	platform := "IOMMU"
	recFlags := "iommu=pt"
	switch cpu.Vendor {
	case "GenuineIntel":
		platform = "Intel VT d"
		recFlags = "intel_iommu=on iommu=pt"
	case "AuthenticAMD":
		platform = "AMD Vi / IOMMU"
		recFlags = "amd_iommu=on iommu=pt"
	}

	runtimeFlags := extractIOMMUFlags(rawCmdline)
	cfgPath := host.BootManagerConfig
	updateCmd := ""
	canModify := false

	switch host.BootManager {
	case "Limine":
		if cfgPath == "" {
			cfgPath = "/etc/default/limine"
		}
		if commandExists("limine-update") {
			updateCmd = "limine-update"
		} else if commandExists("limine-mkinitcpio") {
			updateCmd = "limine-mkinitcpio"
		}
		canModify = true
	case "GRUB":
		if cfgPath == "" {
			cfgPath = "/etc/default/grub"
		}
		if commandExists("update-grub") {
			updateCmd = "update-grub"
		} else if commandExists("grub-mkconfig") {
			updateCmd = "grub-mkconfig -o /boot/grub/grub.cfg"
		} else if commandExists("grub2-mkconfig") {
			updateCmd = "grub2-mkconfig -o /boot/grub2/grub.cfg"
			if raw, err := readBoundedFile(cfgPath, 256*1024); err == nil && grubConfigUsesBLS(string(raw)) {
				updateCmd += " --update-bls-cmdline"
			}
		}
		canModify = true
	case "Proxmox Boot Tool":
		cfgPath = "/etc/kernel/cmdline"
		updateCmd = "proxmox-boot-tool refresh"
		canModify = true
	case "systemd boot":
		if fileExists("/etc/sdboot-manage.conf") {
			cfgPath = "/etc/sdboot-manage.conf"
			updateCmd = "sdboot-manage gen"
			canModify = true
		} else {
			cfgPath = "/boot/loader/entries/*.conf"
			canModify = false
		}
	case "rEFInd":
		cfgPath = "/boot/refind_linux.conf"
		updateCmd = "Direct file update"
		canModify = true
	}

	globalCmdline, perKernelCmdlines := readBootloaderKernelCmdlines(host.BootManager, cfgPath)
	globalIOMMUFlags := extractIOMMUFlags(globalCmdline)
	globalConfigured := hasIOMMUEnabled(globalCmdline, cpu.Vendor)
	globalDisabled := hasIOMMUExplicitlyDisabled(globalCmdline)
	defaultOn := isKernelIOMMUDefaultOn(host.KernelVersion, cpu.Vendor, cpu.IOMMUAvailable, runtimeFlags)

	kernels := buildKernelIOMMUEntries(host, cpu, globalConfigured, globalDisabled, defaultOn, globalIOMMUFlags, perKernelCmdlines, runtimeFlags, cfgPath)

	needsReboot := (globalConfigured && !cpu.IOMMUAvailable) ||
		(globalDisabled && cpu.IOMMUAvailable) ||
		(!globalConfigured && cpu.IOMMUAvailable && runtimeFlags != "")

	return model.IOMMUInfo{
		Applicable:         true,
		RuntimeActive:      cpu.IOMMUAvailable,
		DefaultOn:          defaultOn,
		ExplicitlyDisabled: globalDisabled,
		GroupCount:         groupCount,
		CPUPlatform:        platform,
		RecommendedFlags:   recFlags,
		RuntimeFlags:       runtimeFlags,
		BootManager:        host.BootManager,
		ConfigPath:         cfgPath,
		UpdateCommand:      updateCmd,
		ConfiguredGlobal:   globalConfigured,
		CanModify:          canModify,
		NeedsReboot:        needsReboot,
		Kernels:            kernels,
	}
}

func isKernelIOMMUDefaultOn(kernelVer, cpuVendor string, runtimeActive bool, runtimeFlags string) bool {
	if runtimeActive && runtimeFlags == "" {
		return true
	}
	if kernelVer != "" {
		for _, p := range []string{"/boot/config-" + kernelVer, "/usr/lib/modules/" + kernelVer + "/config"} {
			if cfg, err := readBoundedFile(p, 512*1024); err == nil {
				text := string(cfg)
				if cpuVendor == "GenuineIntel" {
					return strings.Contains(text, "\nCONFIG_INTEL_IOMMU_DEFAULT_ON=y\n") || strings.HasPrefix(text, "CONFIG_INTEL_IOMMU_DEFAULT_ON=y\n")
				}
				if cpuVendor == "AuthenticAMD" {
					return strings.Contains(text, "\nCONFIG_AMD_IOMMU=y\n") || strings.HasPrefix(text, "CONFIG_AMD_IOMMU=y\n")
				}
			}
		}
	}
	return cpuVendor == "AuthenticAMD"
}

func grubConfigUsesBLS(grubDefaultContent string) bool {
	enabled := false
	for _, line := range strings.Split(grubDefaultContent, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if idx := strings.IndexByte(trimmed, '#'); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok || strings.TrimSpace(k) != "GRUB_ENABLE_BLSCFG" {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		enabled = strings.EqualFold(val, "true")
	}
	return enabled
}

func readBootloaderKernelCmdlines(bootMgr, cfgPath string) (globalCmdline string, perKernel map[string]string) {
	perKernel = make(map[string]string)

	switch bootMgr {
	case "Limine":
		if data, err := readBoundedFile("/etc/default/limine", 128*1024); err == nil {
			limineLineRe := regexp.MustCompile(`^\s*KERNEL_CMDLINE\[\s*([^\]]+?)\s*\]\s*\+?=\s*(?:"([^"]*)"|'([^']*)')`)
			sc := bufio.NewScanner(bytes.NewReader(data))
			for sc.Scan() {
				if m := limineLineRe.FindStringSubmatch(sc.Text()); len(m) == 4 {
					key := strings.Trim(strings.TrimSpace(m[1]), `"'`)
					val := m[2]
					if val == "" {
						val = m[3]
					}
					if strings.EqualFold(key, "default") {
						if globalCmdline != "" {
							globalCmdline += " "
						}
						globalCmdline += val
					} else {
						perKernel[strings.ToLower(key)] = val
					}
				}
			}
		}
		// Also inspect /boot/limine.conf if readable
		for _, p := range []string{"/boot/limine.conf", "/boot/limine/limine.conf", "/efi/limine.conf"} {
			if data, err := readBoundedFile(p, 256*1024); err == nil {
				curTitle := ""
				sc := bufio.NewScanner(bytes.NewReader(data))
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/+") {
						curTitle = strings.TrimLeft(line, "/+ ")
					} else if strings.HasPrefix(strings.ToLower(line), "cmdline:") && curTitle != "" {
						perKernel[strings.ToLower(curTitle)] = strings.TrimSpace(line[len("cmdline:"):])
					}
				}
				break
			}
		}

	case "GRUB":
		if data, err := readBoundedFile("/etc/default/grub", 128*1024); err == nil {
			re := regexp.MustCompile(`^\s*GRUB_CMDLINE_LINUX(?:_DEFAULT)?\s*=\s*(?:"([^"]*)"|'([^']*)')`)
			sc := bufio.NewScanner(bytes.NewReader(data))
			for sc.Scan() {
				if m := re.FindStringSubmatch(sc.Text()); len(m) == 3 {
					val := m[1]
					if val == "" {
						val = m[2]
					}
					if globalCmdline != "" && val != "" {
						globalCmdline += " "
					}
					globalCmdline += val
				}
			}
		}

	case "systemd boot":
		if data, err := readBoundedFile("/etc/sdboot-manage.conf", 128*1024); err == nil {
			re := regexp.MustCompile(`^\s*LINUX_OPTIONS\s*=\s*(?:"([^"]*)"|'([^']*)')`)
			sc := bufio.NewScanner(bytes.NewReader(data))
			for sc.Scan() {
				if m := re.FindStringSubmatch(sc.Text()); len(m) == 3 {
					if m[1] != "" {
						globalCmdline = m[1]
					} else {
						globalCmdline = m[2]
					}
				}
			}
		}
		for _, glob := range []string{"/boot/loader/entries/*.conf", "/efi/loader/entries/*.conf", "/boot/efi/loader/entries/*.conf"} {
			matches, _ := filepath.Glob(glob)
			for _, m := range matches {
				data, err := readBoundedFile(m, 32*1024)
				if err != nil {
					continue
				}
				title := strings.TrimSuffix(filepath.Base(m), ".conf")
				opts := ""
				sc := bufio.NewScanner(bytes.NewReader(data))
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if strings.HasPrefix(line, "title ") {
						title = strings.TrimSpace(strings.TrimPrefix(line, "title "))
					} else if strings.HasPrefix(line, "options ") {
						opts = strings.TrimSpace(strings.TrimPrefix(line, "options "))
					}
				}
				if opts != "" {
					perKernel[strings.ToLower(title)] = opts
				}
			}
		}

	case "Proxmox Boot Tool", "EFISTUB / UKI":
		globalCmdline = readTrimmedFile("/etc/kernel/cmdline")

	case "rEFInd":
		if data, err := readBoundedFile("/boot/refind_linux.conf", 64*1024); err == nil {
			re := regexp.MustCompile(`^\s*"([^"]+)"\s+"([^"]*)"`)
			sc := bufio.NewScanner(bytes.NewReader(data))
			for sc.Scan() {
				if m := re.FindStringSubmatch(sc.Text()); len(m) == 3 {
					if globalCmdline == "" {
						globalCmdline = m[2]
					}
					perKernel[strings.ToLower(m[1])] = m[2]
				}
			}
		}
	default:
		if cfgPath != "" {
			globalCmdline = readTrimmedFile(cfgPath)
		}
	}

	return globalCmdline, perKernel
}

func buildKernelIOMMUEntries(
	host model.HostInfo,
	cpu model.CPUInfo,
	globalConfigured bool,
	globalDisabled bool,
	defaultOn bool,
	globalFlags string,
	perKernel map[string]string,
	runtimeFlags string,
	cfgPath string,
) []model.KernelBootEntry {
	var entries []model.KernelBootEntry
	seen := make(map[string]bool)

	// Enumerate all installed kernels in /usr/lib/modules
	modDirs, _ := os.ReadDir("/usr/lib/modules")
	var versions []string
	for _, d := range modDirs {
		if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			versions = append(versions, d.Name())
		}
	}
	if host.KernelVersion != "" {
		foundCur := false
		for _, v := range versions {
			if v == host.KernelVersion {
				foundCur = true
				break
			}
		}
		if !foundCur {
			versions = append(versions, host.KernelVersion)
		}
	}

	// Sort currently running kernel first, then newest versions first
	sort.Slice(versions, func(i, j int) bool {
		if versions[i] == host.KernelVersion {
			return true
		}
		if versions[j] == host.KernelVersion {
			return false
		}
		return versions[i] > versions[j]
	})

	for _, ver := range versions {
		seen[ver] = true
		isRunning := ver == host.KernelVersion

		// Match per-kernel bootloader override if present, otherwise inherit global config
		configured := globalConfigured
		disabled := globalDisabled
		flags := globalFlags
		for k, cmd := range perKernel {
			if strings.Contains(strings.ToLower(ver), k) || strings.Contains(k, strings.ToLower(ver)) {
				configured = hasIOMMUEnabled(cmd, cpu.Vendor)
				disabled = hasIOMMUExplicitlyDisabled(cmd)
				flags = extractIOMMUFlags(cmd)
				break
			}
		}

		active := isRunning && cpu.IOMMUAvailable
		status := classifyKernelIOMMUStatus(isRunning, active, configured, disabled, defaultOn, runtimeFlags)

		if flags == "" && isRunning && runtimeFlags != "" {
			flags = runtimeFlags
		}

		entries = append(entries, model.KernelBootEntry{
			Name:            formatKernelDisplayName(ver),
			Version:         ver,
			IsRunning:       isRunning,
			BootManager:     host.BootManager,
			ConfigSource:    cfgPath,
			IOMMUConfigured: configured,
			IOMMUActive:     active,
			IOMMUStatus:     status,
			IOMMUFlags:      flags,
		})
	}

	return entries
}

func classifyKernelIOMMUStatus(isRunning, active, configured, disabled, defaultOn bool, runtimeFlags string) string {
	switch {
	case disabled && active:
		return "Disabled (Reboot Required)"
	case disabled:
		return "Disabled"
	case active && configured:
		return "Active"
	case active && !configured && runtimeFlags != "":
		if defaultOn {
			return "Default Mode (Reboot Required)"
		}
		return "Disabled (Reboot Required)"
	case active:
		return "Active (Default)"
	case configured && isRunning:
		return "Configured (Reboot Required)"
	case configured:
		return "Enabled"
	case defaultOn:
		return "Default (No Boot Flags)"
	default:
		return "Disabled"
	}
}

func formatKernelDisplayName(ver string) string {
	lower := strings.ToLower(ver)
	switch {
	case strings.Contains(lower, "cachyos-lts"):
		return "Linux CachyOS LTS"
	case strings.Contains(lower, "cachyos"):
		return "Linux CachyOS"
	case strings.Contains(lower, "zen"):
		return "Linux Zen"
	case strings.Contains(lower, "hardened"):
		return "Linux Hardened"
	case strings.Contains(lower, "lts"):
		return "Linux LTS"
	case strings.Contains(lower, "pve"):
		return "Proxmox VE Kernel"
	default:
		return "Linux Kernel"
	}
}

func extractIOMMUFlags(cmdline string) string {
	var flags []string
	for _, tok := range strings.Fields(cmdline) {
		lower := strings.ToLower(tok)
		if strings.HasPrefix(lower, "intel_iommu=") ||
			strings.HasPrefix(lower, "amd_iommu=") ||
			strings.HasPrefix(lower, "iommu=") {
			flags = append(flags, tok)
		}
	}
	return strings.Join(flags, " ")
}

func hasIOMMUExplicitlyDisabled(cmdline string) bool {
	lower := " " + strings.ToLower(cmdline) + " "
	return strings.Contains(lower, " intel_iommu=off ") ||
		strings.Contains(lower, " amd_iommu=off ") ||
		strings.Contains(lower, " iommu=off ")
}

func hasIOMMUEnabled(cmdline, cpuVendor string) bool {
	if hasIOMMUExplicitlyDisabled(cmdline) {
		return false
	}
	lower := " " + strings.ToLower(cmdline) + " "
	if cpuVendor == "GenuineIntel" {
		return strings.Contains(lower, " intel_iommu=on ")
	}
	return strings.Contains(lower, " amd_iommu=on ") || strings.Contains(lower, " iommu=pt ") || strings.Contains(lower, " iommu=on ")
}

func isSafeVMName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7F {
			return false
		}
	}
	return true
}

func stripControlChars(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x20 && s[i] != 0x7F {
			sb.WriteByte(s[i])
		}
	}
	return strings.TrimSpace(sb.String())
}

// parseEDIDMonitorName extracts the ASCII Monitor Name descriptor (tag 0xFC)
// from a 128+ byte VESA EDID block in sysfs.
func parseEDIDMonitorName(path string) string {
	edid, err := readBoundedFile(path, 512)
	if err != nil || len(edid) < 128 {
		return ""
	}
	// Verify standard EDID header: 00 FF FF FF FF FF FF 00
	if edid[0] != 0x00 || edid[1] != 0xFF || edid[7] != 0x00 {
		return ""
	}
	// Four 18-byte descriptor blocks start at byte 54
	for offset := 54; offset <= 108; offset += 18 {
		// Display descriptor has bytes [0..2] == 0, tag at byte [3] == 0xFC (Monitor Name)
		if edid[offset] == 0 && edid[offset+1] == 0 && edid[offset+2] == 0 && edid[offset+3] == 0xFC {
			raw := edid[offset+5 : offset+18]
			var sb strings.Builder
			for _, c := range raw {
				if c == 0x0A || c == 0x00 {
					break
				}
				if c >= 0x20 && c <= 0x7E {
					sb.WriteByte(c)
				}
			}
			name := strings.TrimSpace(strings.ReplaceAll(sb.String(), "-", " "))
			if name != "" {
				return name
			}
		}
	}
	return ""
}

func probeLinuxMonitors(gpus []model.GPUDevice, mods map[string]bool, procs linuxProcInfo) []model.MonitorEntry {
	var monitors []model.MonitorEntry

	// 1. Physical monitors wired directly to each detected PCI GPU
	for _, g := range gpus {
		for _, d := range g.AttachedDisplays {
			monitors = append(monitors, model.MonitorEntry{
				Name:           d.Name,
				ConnectionType: "Physical",
				Port:           d.Port,
				Resolution:     d.Resolution,
				Status:         d.Status,
				GPUName:        strings.ReplaceAll(g.Name, "-", " "),
				GPUVendorKey:   g.VendorKey,
				GPUBDF:         g.LocationPath,
				CanGPUSwitch:   true,
				SwitchNote:     fmt.Sprintf("Wired to %s (%s)", strings.ReplaceAll(g.Name, "-", " "), g.LocationPath),
			})
		}
	}

	// 2. Virtual kernel DRM displays (VKMS / EVDI / DisplayLink) not wired to a PCIe GPU
	if drmEntries, err := os.ReadDir("/sys/class/drm"); err == nil {
		for _, e := range drmEntries {
			n := e.Name()
			if !strings.HasPrefix(n, "card") || strings.Contains(n, "-") {
				continue
			}
			devLink, err := os.Readlink(filepath.Join("/sys/class/drm", n, "device"))
			if err != nil {
				continue
			}
			lowerLink := strings.ToLower(devLink)
			isVirtualDRM := strings.Contains(lowerLink, "vkms") || strings.Contains(lowerLink, "evdi")
			if !isVirtualDRM {
				continue
			}
			kind := "VKMS Virtual Display"
			port := "VKMS"
			if strings.Contains(lowerLink, "evdi") {
				kind = "EVDI / DisplayLink Monitor"
				port = "EVDI (USB / Virtual)"
			}
			monitors = append(monitors, model.MonitorEntry{
				Name:           kind,
				ConnectionType: "Virtual",
				Port:           port,
				Status:         "Active",
				GPUName:        "Software DRM Framebuffer",
				GPUVendorKey:   "generic",
				CanGPUSwitch:   false,
				SwitchNote:     "GPU switch not possible (virtual display is not physically wired to a PCIe GPU)",
			})
		}
	}

	// 3. Network / Remote display streams (Sunshine/Moonlight, KRFB, Deskreen, Weylus, WayVNC, Parsec, RustDesk)
	netServers := []struct {
		proc string
		name string
		port string
	}{
		{"sunshine", "Sunshine / Moonlight Stream", "Network Stream"},
		{"krfb-virtualmon", "KDE Virtual Monitor (krfb)", "PipeWire / Network"},
		{"krfb", "KDE Remote Desktop (krfb)", "VNC / Network"},
		{"deskreen", "Deskreen Network Monitor", "WiFi / Browser"},
		{"weylus", "Weylus Network Screen", "WiFi / Browser"},
		{"wayvnc", "WayVNC Virtual Output", "VNC / Network"},
		{"x11vnc", "X11VNC Network Display", "VNC / Network"},
		{"gnome-remote-de", "GNOME Remote Desktop", "RDP / Network"},
		{"parsecd", "Parsec Network Display", "Network Stream"},
		{"rustdesk", "RustDesk Remote Display", "Network Stream"},
	}
	for _, ns := range netServers {
		if procs.names[ns.proc] {
			monitors = append(monitors, model.MonitorEntry{
				Name:           ns.name,
				ConnectionType: "Network",
				Port:           ns.port,
				Status:         "Streaming",
				GPUName:        "Network / Compositor",
				GPUVendorKey:   "generic",
				CanGPUSwitch:   false,
				SwitchNote:     "GPU switch not possible (network monitor has no physical PCIe display wire)",
			})
		}
	}

	return monitors
}

func probeLinuxDisplayMux(gpus []model.GPUDevice, mods map[string]bool) model.DisplayMuxInfo {
	var igpu, dgpu *model.GPUDevice
	var panelOwner string
	anyInternalPanel := false

	for i := range gpus {
		g := &gpus[i]
		if g.HasInternalPanel {
			anyInternalPanel = true
		}
		if g.IsDiscrete && dgpu == nil {
			dgpu = g
		}
		if !g.IsDiscrete && g.VendorID != "" && igpu == nil {
			igpu = g
		}
		for _, conn := range g.ConnectedOutputs {
			u := strings.ToUpper(conn)
			if strings.HasPrefix(u, "EDP") || strings.HasPrefix(u, "LVDS") || strings.HasPrefix(u, "DSI") {
				panelOwner = fmt.Sprintf("%s (%s)", g.Vendor, conn)
			}
		}
	}

	bats, _ := filepath.Glob("/sys/class/power_supply/BAT*")
	chassis := readTrimmedFile("/sys/class/dmi/id/chassis_type")
	isLaptop := anyInternalPanel || len(bats) > 0 || chassis == "8" || chassis == "9" || chassis == "10" || chassis == "14"

	info := model.DisplayMuxInfo{
		Applicable:         len(gpus) > 0,
		IsLaptop:           isLaptop,
		InternalPanelOwner: panelOwner,
	}
	if dgpu != nil && len(dgpu.ExternalPorts) > 0 {
		info.DGPUWiredPorts = dgpu.ExternalPorts
	} else if dgpu != nil && (dgpu.KernelDriver == "vfio-pci" || dgpu.KernelDriver == "vfio_pci") {
		// vfio-pci exposes no DRM connectors, so wired ports cannot be read from sysfs.
		info.DGPUOnVFIO = true
	}

	var signals []string
	dualEDP := igpu != nil && dgpu != nil && igpu.HasInternalPanel && dgpu.HasInternalPanel
	if dualEDP {
		signals = append(signals, "Dual eDP panel links")
	}

	nvWMIEC := mods["nvidia_wmi_ec_backlight"] ||
		dirExists("/sys/bus/wmi/drivers/nvidia-wmi-ec-backlight") ||
		dirExists("/sys/class/backlight/nvidia_wmi_ec_backlight") ||
		wmiGUIDExists("603E9613-EF25-4338-A3D0-C46177516DB7")
	if nvWMIEC {
		signals = append(signals, "NVIDIA WMI EC Backlight")
	}

	asusMuxPath := "/sys/devices/platform/asus-nb-wmi/gpu_mux_mode"
	asusMux := fileExists(asusMuxPath)
	if asusMux {
		signals = append(signals, "ASUS WMI MUX")
	}

	legionMux := (dirExists("/sys/bus/wmi/drivers/lenovo_wmi_gamezone") || dirExists("/sys/kernel/legion_laptop")) && dgpu != nil
	if legionMux {
		signals = append(signals, "Lenovo Legion WMI")
	}

	msiMux := fileExists("/sys/devices/platform/msi-ec/gpu_mode")
	if msiMux {
		signals = append(signals, "MSI EC GPU MUX")
	}

	vgaSwitcheroo := fileExists("/sys/kernel/debug/vgaswitcheroo/switch") || dirExists("/sys/bus/pnp/drivers/apple-gmux")
	if vgaSwitcheroo {
		signals = append(signals, "Kernel VGA Switcheroo")
	}

	info.Signals = signals
	info.DMUXSupported = dualEDP || nvWMIEC
	info.MUXSupported = info.DMUXSupported || asusMux || legionMux || msiMux || vgaSwitcheroo ||
		(isLaptop && igpu == nil && dgpu != nil && dgpu.HasInternalPanel)

	if !isLaptop {
		info.MUXStatus = "Not Needed (Desktop)"
		info.DMUXStatus = "Not Needed (Desktop)"
		info.ActiveRoute = "Direct PCIe"
		return info
	}

	if info.MUXSupported {
		info.MUXStatus = "Supported"
	} else {
		info.MUXStatus = "Not Detected (MUXless)"
	}

	if info.DMUXSupported {
		info.DMUXStatus = "Supported (Advanced Optimus)"
	} else {
		info.DMUXStatus = "Not Detected"
	}

	switch {
	case dgpu != nil && dgpu.IsPrimaryDisplay && dgpu.HasInternalPanel && (igpu == nil || !igpu.IsPrimaryDisplay):
		info.ActiveRoute = "Discrete Mode (dGPU Panel)"
	case igpu != nil && dgpu != nil:
		info.ActiveRoute = "Hybrid Mode (iGPU Panel)"
	case igpu != nil:
		info.ActiveRoute = "Integrated Only"
	default:
		info.ActiveRoute = "Single GPU"
	}

	return info
}

func wmiGUIDExists(targetGUID string) bool {
	entries, err := os.ReadDir("/sys/bus/wmi/devices")
	if err != nil {
		return false
	}
	upper := strings.ToUpper(targetGUID)
	for _, e := range entries {
		if strings.HasPrefix(strings.ToUpper(e.Name()), upper) {
			return true
		}
	}
	return false
}

func findCompanionFunctions(bdf string) []string {
	dotIdx := strings.LastIndexByte(bdf, '.')
	if dotIdx <= 0 {
		return nil
	}
	slotPrefix := bdf[:dotIdx+1]
	matches, _ := filepath.Glob("/sys/bus/pci/devices/" + slotPrefix + "*")
	var out []string
	for _, m := range matches {
		peerBDF := strings.ToLower(filepath.Base(m))
		if peerBDF == bdf {
			continue
		}
		ven := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(m, "vendor"))), "0x")
		dev := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(m, "device"))), "0x")
		cls := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(m, "class"))), "0x")
		drv := ""
		if link, err := os.Readlink(filepath.Join(m, "driver")); err == nil {
			drv = filepath.Base(link)
		}
		kind := pciClassShortLabel(cls)
		shortBDF := strings.TrimPrefix(peerBDF, "0000:")
		desc := fmt.Sprintf("%s %s [%s:%s]", shortBDF, kind, ven, dev)
		if drv != "" {
			desc += " (" + drv + ")"
		}
		out = append(out, desc)
	}
	return out
}

func inspectIOMMUGroup(pciDir, bdf string) (groupNum int, isolated bool, peers []string) {
	link, err := os.Readlink(filepath.Join(pciDir, "iommu_group"))
	if err != nil {
		return -1, false, nil
	}
	g, err := strconv.Atoi(filepath.Base(link))
	if err != nil {
		return -1, false, nil
	}

	slotPrefix := bdf
	if dot := strings.LastIndexByte(bdf, '.'); dot > 0 {
		slotPrefix = bdf[:dot+1]
	}

	devEntries, err := os.ReadDir(filepath.Join("/sys/kernel/iommu_groups", strconv.Itoa(g), "devices"))
	if err != nil {
		return g, true, nil
	}

	for _, e := range devEntries {
		peerBDF := strings.ToLower(e.Name())
		if peerBDF == bdf || strings.HasPrefix(peerBDF, slotPrefix) {
			continue
		}
		peerDir := filepath.Join("/sys/bus/pci/devices", peerBDF)
		cls := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(peerDir, "class"))), "0x")
		// Ignore PCIe root ports / bridges (0604xx) when checking endpoint isolation
		if strings.HasPrefix(cls, "0604") {
			continue
		}
		ven := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(peerDir, "vendor"))), "0x")
		dev := strings.TrimPrefix(strings.ToLower(readTrimmedFile(filepath.Join(peerDir, "device"))), "0x")
		peers = append(peers, fmt.Sprintf("%s %s [%s:%s]", strings.TrimPrefix(peerBDF, "0000:"), pciClassShortLabel(cls), ven, dev))
	}
	return g, len(peers) == 0, peers
}

func pciClassShortLabel(cls string) string {
	switch {
	case strings.HasPrefix(cls, "0403"):
		return "Audio"
	case strings.HasPrefix(cls, "0c03"):
		return "USB"
	case strings.HasPrefix(cls, "0c80"):
		return "USB-C UCSI"
	case strings.HasPrefix(cls, "0108"):
		return "NVMe"
	case strings.HasPrefix(cls, "0200"):
		return "Ethernet"
	case strings.HasPrefix(cls, "0280"):
		return "Wi-Fi"
	default:
		return "PCI Device"
	}
}

func estimateDiscreteBARBytes(resourcePath string) uint64 {
	f, err := os.Open(resourcePath)
	if err != nil {
		return 0
	}
	defer f.Close()

	var maxPrefetch uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}
		start, err1 := strconv.ParseUint(strings.TrimPrefix(fields[0], "0x"), 16, 64)
		end, err2 := strconv.ParseUint(strings.TrimPrefix(fields[1], "0x"), 16, 64)
		flags, err3 := strconv.ParseUint(strings.TrimPrefix(fields[2], "0x"), 16, 64)
		if err1 != nil || err2 != nil || err3 != nil || end <= start {
			continue
		}
		// IORESOURCE_PREFETCH = 0x00002000
		if (flags & 0x2000) != 0 {
			sz := (end - start) + 1
			if sz > maxPrefetch {
				maxPrefetch = sz
			}
		}
	}
	if sc.Err() != nil {
		return 0
	}
	// Only trust BAR size when >= 512 MiB (ignores 256 MiB ReBAR-disabled apertures)
	if maxPrefetch >= 512*1024*1024 {
		return maxPrefetch
	}
	return 0
}

func lookupPCIDeviceNames(neededVendors map[string]bool) map[string]string {
	result := make(map[string]string)
	paths := []string{
		"/usr/share/hwdata/pci.ids",
		"/usr/share/misc/pci.ids",
		"/usr/share/pci.ids",
	}
	var f *os.File
	for _, p := range paths {
		if fh, err := os.Open(p); err == nil {
			f = fh
			break
		}
	}
	if f == nil {
		return result
	}
	defer f.Close()

	currentVendor := ""
	activeVendor := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		// Stop once PCI device classes section starts ("C 00 ...")
		if len(line) > 2 && line[0] == 'C' && line[1] == ' ' {
			break
		}
		if line[0] != '\t' {
			if len(line) >= 6 {
				v := strings.ToLower(line[:4])
				currentVendor = v
				activeVendor = neededVendors[v]
			}
			continue
		}
		if !activeVendor {
			continue
		}
		// Single tab = device line ("\t28e0  AD107M [GeForce RTX 4060 Max-Q / Mobile]")
		if len(line) >= 7 && line[0] == '\t' && line[1] != '\t' {
			dev := strings.ToLower(line[1:5])
			desc := strings.TrimSpace(line[5:])
			result[currentVendor+":"+dev] = desc
		}
	}
	if sc.Err() != nil {
		return result
	}
	return result
}

var bracketModelRe = regexp.MustCompile(`\[([^\]]+)\]`)

func cleanPCIGPUName(vendor, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// If pci.ids has e.g. "AD107M [GeForce RTX 4060 Max-Q / Mobile]", prefer bracketed marketing name
	if m := bracketModelRe.FindStringSubmatch(raw); len(m) == 2 {
		inner := strings.TrimSpace(m[1])
		if len(inner) >= 6 {
			raw = inner
		}
	}
	if vendor != "" && vendor != "Virtual / Other" && !strings.HasPrefix(strings.ToLower(raw), strings.ToLower(vendor)) {
		return vendor + " " + raw
	}
	return raw
}

func readNvidiaProcModel(bdf string) string {
	// /proc/driver/nvidia/gpus/0000:01:00.0/information
	paths, _ := filepath.Glob("/proc/driver/nvidia/gpus/*/information")
	for _, p := range paths {
		dirBDF := normalizeBDF(filepath.Base(filepath.Dir(p)))
		if dirBDF != bdf {
			continue
		}
		data, err := readBoundedFile(p, 32*1024)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "Model:") {
				return strings.TrimSpace(strings.TrimPrefix(line, "Model:"))
			}
		}
	}
	return ""
}

func parseNvidiaProcVersion() string {
	raw := readTrimmedFile("/proc/driver/nvidia/version")
	if raw == "" {
		return ""
	}
	re := regexp.MustCompile(`\b(\d{3}\.\d+(?:\.\d+)?)\b`)
	if m := re.FindStringSubmatch(raw); len(m) == 2 {
		return m[1]
	}
	return ""
}

func probeLinuxVMs(ctx context.Context, procs linuxProcInfo) (type1 []model.VirtualMachine, other []model.VirtualMachine) {
	seenNames := make(map[string]bool)

	// 1. Proxmox VE QEMU VMs (qm list)
	if qmBin, ok := trustedLinuxBinary("qm"); ok {
		out, err := runBoundedCommand(ctx, 2*time.Second, qmBin, "list")
		if err == nil {
			sc := bufio.NewScanner(bytes.NewReader(out))
			first := true
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if first || line == "" {
					first = false
					continue
				}
				fields := strings.Fields(line)
				if len(fields) >= 4 {
					vmid, name, status := fields[0], fields[1], fields[2]
					mem, _ := strconv.ParseUint(fields[3], 10, 64)
					seenNames[name] = true
					type1 = append(type1, model.VirtualMachine{
						ID:           vmid,
						Name:         name,
						Hypervisor:   "Proxmox KVM",
						HypervisorID: "kvm",
						Type:         "KVM Virtual Machine",
						State:        capitalizeWord(status),
						MemoryMB:     mem,
					})
				}
			}
		}
	}

	// 2. Virt Manager / Libvirt VMs (query both qemu:///system and qemu:///session)
	if virshBin, ok := trustedLinuxBinary("virsh"); ok {
		xmlCtx, xmlCancel := context.WithTimeout(ctx, 6*time.Second)
		defer xmlCancel()
		for _, uri := range []string{"qemu:///system", "qemu:///session"} {
			out, err := runBoundedCommand(xmlCtx, 2*time.Second, virshBin, "-c", uri, "list", "--all")
			if err != nil {
				continue
			}
			for _, row := range parseVirshList(out) {
				if !isSafeVMName(row.name) || seenNames[row.name] {
					continue
				}
				seenNames[row.name] = true
				vm := model.VirtualMachine{
					Name:              stripControlChars(row.name),
					Hypervisor:        "Virt Manager (Libvirt)",
					HypervisorID:      "virtmgr",
					Type:              "KVM Virtual Machine",
					State:             capitalizeWord(row.state),
					ConnectionURI:     uri,
					GPUAttachmentMode: "Virtual Display",
				}
				// Use "--" terminator before domain name to prevent virsh argument injection (CWE-88)
				if xmlCtx.Err() == nil {
					if xmlBytes, err := runBoundedCommand(xmlCtx, 2*time.Second, virshBin, "-c", uri, "dumpxml", "--", row.name); err == nil {
						enrichVMFromLibvirtXML(&vm, xmlBytes)
					}
					// If the VM is running and live XML has no PCIe hostdev yet, also check
					// --inactive XML so newly attached GPUs awaiting a cold boot are detected.
					if strings.EqualFold(vm.State, "Running") && len(vm.PCIDevices) == 0 && xmlCtx.Err() == nil {
						if inactBytes, err := runBoundedCommand(xmlCtx, 2*time.Second, virshBin, "-c", uri, "dumpxml", "--inactive", "--", row.name); err == nil {
							var tmpVM model.VirtualMachine
							enrichVMFromLibvirtXML(&tmpVM, inactBytes)
							if len(tmpVM.PCIDevices) > 0 {
								vm.PCIDevices = tmpVM.PCIDevices
								vm.GPUAttached = true
								vm.GPUAttachmentMode = "VFIO PCIe (" + strings.Join(tmpVM.PCIDevices, ", ") + " · Pending VM Cold Boot)"
							}
						}
					}
				}
				if uri == "qemu:///system" && fileExists(filepath.Join("/etc/libvirt/qemu/autostart", row.name+".xml")) {
					vm.Autostart = true
				}
				type1 = append(type1, vm)
			}
		}
	}

	// Pre-index running QEMU guest names so the XML fallback does not mislabel a running VM as Shut Off.
	runningQEMUNames := make(map[string]bool, len(procs.cmdlines))
	for _, argv := range procs.cmdlines {
		for idx := 0; idx < len(argv); idx++ {
			if argv[idx] == "-name" && idx+1 < len(argv) {
				raw := strings.Split(argv[idx+1], ",")[0]
				raw = strings.TrimPrefix(raw, "guest=")
				if raw != "" {
					runningQEMUNames[raw] = true
				}
			}
		}
	}

	// 2b. Fallback: scan readable libvirt XML files directly if daemon socket was unreachable (capped at 128)
	const maxLibvirtXMLFiles = 128
	matches, _ := filepath.Glob("/etc/libvirt/qemu/*.xml")
	for i, path := range matches {
		if i >= maxLibvirtXMLFiles {
			break
		}
		raw, err := readBoundedFile(path, 512*1024)
		if err != nil || len(raw) == 0 {
			continue
		}
		vm := model.VirtualMachine{
			Hypervisor:        "Virt Manager (Libvirt)",
			HypervisorID:      "virtmgr",
			Type:              "KVM Virtual Machine",
			State:             "Shut Off",
			ConnectionURI:     "qemu:///system",
			GPUAttachmentMode: "Virtual Display",
		}
		enrichVMFromLibvirtXML(&vm, raw)
		if vm.Name == "" || !isSafeVMName(vm.Name) || seenNames[vm.Name] {
			continue
		}
		if runningQEMUNames[vm.Name] {
			vm.State = "Running"
		}
		seenNames[vm.Name] = true
		type1 = append(type1, vm)
	}

	// 3. Direct running QEMU processes (catches VMs started without libvirt or unprivileged)
	for i, argv := range procs.cmdlines {
		name := fmt.Sprintf("qemu-vm-%d", i+1)
		hasVFIO := false
		for idx := 0; idx < len(argv); idx++ {
			if argv[idx] == "-name" && idx+1 < len(argv) {
				raw := strings.Split(argv[idx+1], ",")[0]
				raw = strings.TrimPrefix(raw, "guest=")
				if raw != "" {
					name = raw
				}
			}
			if strings.Contains(argv[idx], "vfio-pci") {
				hasVFIO = true
			}
		}
		if seenNames[name] {
			continue
		}
		seenNames[name] = true
		gpuMode := "None"
		if hasVFIO {
			gpuMode = "VFIO PCIe Passthrough"
		}
		type1 = append(type1, model.VirtualMachine{
			Name:              name,
			Hypervisor:        "QEMU / KVM",
			HypervisorID:      "kvm",
			Type:              "KVM Virtual Machine",
			State:             "Running",
			GPUAttached:       hasVFIO,
			GPUAttachmentMode: gpuMode,
		})
	}

	// 4. VirtualBox VMs (if installed)
	vboxBin, ok := trustedLinuxBinary("VBoxManage")
	if !ok {
		vboxBin, ok = trustedLinuxBinary("vboxmanage")
	}
	if ok {
		out, err := runBoundedCommand(ctx, 2*time.Second, vboxBin, "list", "vms")
		if err == nil {
			re := regexp.MustCompile(`^"([^"]+)"\s+\{([^}]+)\}`)
			sc := bufio.NewScanner(bytes.NewReader(out))
			for sc.Scan() {
				if m := re.FindStringSubmatch(strings.TrimSpace(sc.Text())); len(m) == 3 {
					other = append(other, model.VirtualMachine{
						Name:         m[1],
						ID:           m[2],
						Hypervisor:   "VirtualBox",
						HypervisorID: "vbox",
						Type:         "Type-2 VM",
						State:        "Registered",
					})
				}
			}
		}
	}

	return type1, other
}

func assignGPUOwners(gpus []model.GPUDevice, type1VMs, otherVMs []model.VirtualMachine) {
	allVMs := make([]model.VirtualMachine, 0, len(type1VMs)+len(otherVMs))
	allVMs = append(allVMs, type1VMs...)
	allVMs = append(allVMs, otherVMs...)
	if len(gpus) == 0 || len(allVMs) == 0 {
		return
	}
	for i := range gpus {
		bdf := strings.ToLower(strings.TrimSpace(gpus[i].LocationPath))
		if bdf == "" {
			continue
		}
		for _, vm := range allVMs {
			matched := false
			for _, dev := range vm.PCIDevices {
				if strings.ToLower(strings.TrimSpace(dev)) == bdf {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			// Prefer a Running VM if multiple VMs reference the same PCIe GPU
			if gpus[i].AssignedVM == "" || strings.EqualFold(vm.State, "Running") {
				gpus[i].AssignedVM = vm.Name
				gpus[i].AssignedVMState = vm.State
			}
		}
	}
}

func parseOSRelease(path string) map[string]string {
	m := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = strings.Trim(v, `"'`)
		}
	}
	if sc.Err() != nil {
		return m
	}
	return m
}

func procMountsHas(fsType string) bool {
	data, err := readBoundedFile("/proc/mounts", 256*1024)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), " "+fsType+" ")
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func readTrimmedFile(path string) string {
	b, err := readBoundedFile(path, 64*1024)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type virshListRow struct {
	name  string
	state string
}

func parseVirshList(out []byte) []virshListRow {
	knownStates := []string{
		"in shutdown", "shut off", "pmsuspended", "running", "paused", "idle", "crashed", "dying", "no state",
	}
	var rows []virshListRow
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "Id") || strings.HasPrefix(line, "---") {
			continue
		}
		// Strip leading Id column (either numeric ID or "-")
		idx := strings.IndexAny(line, " \t")
		if idx <= 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx:])
		lowerRest := strings.ToLower(rest)

		matchedState := ""
		matchedName := ""
		for _, st := range knownStates {
			if strings.HasSuffix(lowerRest, " "+st) || strings.HasSuffix(lowerRest, "\t"+st) {
				matchedState = st
				matchedName = strings.TrimSpace(rest[:len(rest)-len(st)])
				break
			}
		}
		if matchedName == "" {
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				matchedName = fields[0]
				matchedState = strings.Join(fields[1:], " ")
			}
		}
		if matchedName != "" {
			rows = append(rows, virshListRow{name: matchedName, state: matchedState})
		}
	}
	return rows
}

type libvirtDomainXML struct {
	Name   string `xml:"name"`
	UUID   string `xml:"uuid"`
	Memory struct {
		Unit  string `xml:"unit,attr"`
		Value uint64 `xml:",chardata"`
	} `xml:"memory"`
	VCPU struct {
		Value int `xml:",chardata"`
	} `xml:"vcpu"`
	OS struct {
		Firmware string `xml:"firmware,attr"`
		Type     struct {
			Arch    string `xml:"arch,attr"`
			Machine string `xml:"machine,attr"`
		} `xml:"type"`
		Loader struct {
			Type string `xml:"type,attr"`
			Path string `xml:",chardata"`
		} `xml:"loader"`
	} `xml:"os"`
	CPU struct {
		Mode  string `xml:"mode,attr"`
		Model string `xml:"model"`
	} `xml:"cpu"`
	Devices struct {
		Disks []struct {
			Device string `xml:"device,attr"`
			Driver struct {
				Type string `xml:"type,attr"`
			} `xml:"driver"`
			Source struct {
				File string `xml:"file,attr"`
				Dev  string `xml:"dev,attr"`
			} `xml:"source"`
			Target struct {
				Dev string `xml:"dev,attr"`
				Bus string `xml:"bus,attr"`
			} `xml:"target"`
		} `xml:"disk"`
		Interfaces []struct {
			Type   string `xml:"type,attr"`
			Source struct {
				Network string `xml:"network,attr"`
				Bridge  string `xml:"bridge,attr"`
			} `xml:"source"`
			Model struct {
				Type string `xml:"type,attr"`
			} `xml:"model"`
		} `xml:"interface"`
		Videos []struct {
			Model struct {
				Type string `xml:"type,attr"`
			} `xml:"model"`
		} `xml:"video"`
		HostDevs []struct {
			Mode   string `xml:"mode,attr"`
			Type   string `xml:"type,attr"`
			Source struct {
				Address struct {
					Domain   string `xml:"domain,attr"`
					Bus      string `xml:"bus,attr"`
					Slot     string `xml:"slot,attr"`
					Function string `xml:"function,attr"`
				} `xml:"address"`
			} `xml:"source"`
		} `xml:"hostdev"`
	} `xml:"devices"`
}

func enrichVMFromLibvirtXML(vm *model.VirtualMachine, raw []byte) {
	var dom libvirtDomainXML
	if err := xml.Unmarshal(raw, &dom); err != nil {
		return
	}
	if vm.Name == "" && dom.Name != "" {
		vm.Name = stripControlChars(dom.Name)
	}
	if dom.UUID != "" {
		vm.ID = stripControlChars(dom.UUID)
	}
	if dom.VCPU.Value > 0 {
		vm.VCPUs = dom.VCPU.Value
	}
	if dom.Memory.Value > 0 {
		switch strings.ToLower(dom.Memory.Unit) {
		case "b", "bytes":
			vm.MemoryMB = dom.Memory.Value / (1024 * 1024)
		case "mib", "m", "mb":
			vm.MemoryMB = dom.Memory.Value
		case "gib", "g", "gb":
			vm.MemoryMB = dom.Memory.Value * 1024
		default: // libvirt default is KiB
			vm.MemoryMB = dom.Memory.Value / 1024
		}
	}
	if dom.OS.Type.Arch != "" {
		vm.Arch = dom.OS.Type.Arch
	}
	if dom.OS.Type.Machine != "" {
		vm.Machine = strings.ReplaceAll(dom.OS.Type.Machine, "-", " ")
	}
	if strings.EqualFold(dom.OS.Firmware, "efi") || strings.EqualFold(dom.OS.Loader.Type, "pflash") || strings.Contains(strings.ToUpper(dom.OS.Loader.Path), "OVMF") {
		vm.Firmware = "UEFI (OVMF)"
	} else {
		vm.Firmware = "BIOS"
	}

	if dom.CPU.Model != "" {
		vm.CPUModel = strings.ReplaceAll(strings.TrimSpace(dom.CPU.Model), "-", " ")
	} else if dom.CPU.Mode != "" {
		vm.CPUModel = strings.ReplaceAll(strings.TrimSpace(dom.CPU.Mode), "-", " ")
	}

	for _, d := range dom.Devices.Disks {
		src := d.Source.File
		if src == "" {
			src = d.Source.Dev
		}
		label := filepath.Base(src)
		if label == "" || label == "." {
			label = d.Target.Dev
		}
		var meta []string
		if d.Target.Bus != "" {
			meta = append(meta, d.Target.Bus)
		}
		if d.Driver.Type != "" {
			meta = append(meta, d.Driver.Type)
		}
		if d.Device == "cdrom" {
			meta = append(meta, "cdrom")
		}
		if len(meta) > 0 {
			label = fmt.Sprintf("%s (%s)", label, strings.Join(meta, " · "))
		}
		vm.Disks = append(vm.Disks, label)
	}

	for _, nic := range dom.Devices.Interfaces {
		netName := nic.Source.Network
		if netName == "" {
			netName = nic.Source.Bridge
		}
		if netName == "" {
			netName = nic.Type
		}
		if nic.Model.Type != "" {
			netName = fmt.Sprintf("%s (%s)", netName, nic.Model.Type)
		}
		if netName != "" {
			vm.Networks = append(vm.Networks, netName)
		}
	}

	for _, v := range dom.Devices.Videos {
		if v.Model.Type != "" && v.Model.Type != "none" {
			vm.VideoModel = v.Model.Type
			break
		}
	}

	for _, hd := range dom.Devices.HostDevs {
		if hd.Mode == "subsystem" && hd.Type == "pci" {
			domHex := strings.TrimPrefix(strings.ToLower(hd.Source.Address.Domain), "0x")
			busHex := strings.TrimPrefix(strings.ToLower(hd.Source.Address.Bus), "0x")
			slotHex := strings.TrimPrefix(strings.ToLower(hd.Source.Address.Slot), "0x")
			fnHex := strings.TrimPrefix(strings.ToLower(hd.Source.Address.Function), "0x")
			if busHex != "" && slotHex != "" {
				if domHex == "" {
					domHex = "0000"
				}
				if fnHex == "" {
					fnHex = "0"
				}
				bdf := fmt.Sprintf("%04s:%02s:%02s.%s", domHex, busHex, slotHex, fnHex)
				vm.PCIDevices = append(vm.PCIDevices, bdf)
			}
		}
	}

	if len(vm.PCIDevices) > 0 {
		vm.GPUAttached = true
		vm.GPUAttachmentMode = "VFIO PCIe (" + strings.Join(vm.PCIDevices, ", ") + ")"
	} else if vm.VideoModel != "" {
		vm.GPUAttachmentMode = "Virtual (" + vm.VideoModel + ")"
	} else {
		vm.GPUAttachmentMode = "None"
	}
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// trustedLinuxBinary resolves an executable strictly inside standard root-owned
// system directories (never from CWD or user-modifiable $PATH) and verifies file
// ownership and permissions to prevent privilege escalation when run via sudo/root.
func trustedLinuxBinary(name string) (string, bool) {
	if name == "" || strings.ContainsRune(name, '/') {
		return "", false
	}
	isRoot := os.Geteuid() == 0
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		cand := filepath.Join(dir, name)
		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			continue
		}
		st, err := os.Stat(resolved)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		// Reject group-writable or world-writable binaries
		if st.Mode().Perm()&0o022 != 0 {
			continue
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			// Must be owned by root (or unmapped nobody 65534 only inside unprivileged userns)
			if sys.Uid != 0 && (isRoot || sys.Uid != 65534) {
				continue
			}
		}
		return resolved, true
	}
	return "", false
}

func commandExists(name string) bool {
	_, ok := trustedLinuxBinary(name)
	return ok
}

type capBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	rem := c.max - c.buf.Len()
	if rem <= 0 {
		return orig, nil
	}
	if len(p) > rem {
		p = p[:rem]
	}
	_, _ = c.buf.Write(p)
	return orig, nil
}

func runBoundedCommand(ctx context.Context, timeout time.Duration, binPath string, args ...string) ([]byte, error) {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(tctx, binPath, args...)
	cmd.Env = sanitizedExecEnv()
	out := &capBuffer{max: 2 * 1024 * 1024}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

func sanitizedExecEnv() []string {
	var clean []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "PATH=") {
			continue
		}
		clean = append(clean, kv)
	}
	clean = append(clean, "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C")
	return clean
}

// sanitizeKernelCmdline strips disk UUIDs, LUKS keys, and unrelated boot secrets
// before storing kernel_cmdline in exported JSON reports, keeping only GPU,
// IOMMU, PCIe, and hypervisor parameters.
func sanitizeKernelCmdline(raw string) string {
	allowedPrefixes := []string{
		"intel_iommu", "amd_iommu", "iommu",
		"vfio", "kvm", "pcie_acs_override",
		"nvidia", "nouveau", "amdgpu", "radeon", "i915", "xe.",
		"video=", "nomodeset", "efifb", "simpledrm",
		"rd.driver.pre", "module_blacklist", "modprobe.blacklist",
	}
	var kept []string
	for _, tok := range strings.Fields(raw) {
		lower := strings.ToLower(tok)
		for _, pref := range allowedPrefixes {
			if lower == pref || strings.HasPrefix(lower, pref+"=") || strings.HasPrefix(lower, pref+".") || strings.HasPrefix(lower, pref) {
				kept = append(kept, tok)
				break
			}
		}
	}
	return strings.Join(kept, " ")
}

func boolState(cond bool, t, f string) string {
	if cond {
		return t
	}
	return f
}

func capitalizeWord(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
