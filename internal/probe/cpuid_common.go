package probe

import (
	"encoding/binary"
	"strings"

	"github.com/tech-house-blr/iomux/internal/model"
)

// ProbeCPUID queries raw x86 CPUID leaves to inspect CPU virtualization
// extensions (VT-x / AMD-V) and Ring -1 hypervisor presence/privileges.
func ProbeCPUID() (model.CPUInfo, model.CPUIDHypervisorInfo) {
	cpuInfo := model.CPUInfo{
		Vendor:             "Unknown",
		BrandName:          "Unknown CPU",
		VirtualizationTech: "Unknown",
	}
	hvInfo := model.CPUIDHypervisorInfo{
		Supported: cpuidSupported,
	}
	if !cpuidSupported {
		return cpuInfo, hvInfo
	}

	// Leaf 0x0: Basic CPUID Information (Vendor ID & max basic leaf)
	maxBasic, ebx, ecx, edx := cpuid(0x0, 0)
	cpuInfo.Vendor = regsToString(ebx, edx, ecx)

	// Leaf 0x1: Feature Flags
	if maxBasic >= 1 {
		_, _, ecx1, _ := cpuid(0x1, 0)
		// ECX bit 5 = Intel VMX (VT-x)
		if (ecx1 & (1 << 5)) != 0 {
			cpuInfo.VirtualizationCapable = true
			cpuInfo.VirtualizationTech = "Intel VT-x (VMX)"
		}
		// ECX bit 31 = Hypervisor Present bit (Ring -1 active)
		hvInfo.HypervisorPresent = (ecx1 & (1 << 31)) != 0
	}

	// Extended leaves 0x80000000+
	maxExt, _, _, _ := cpuid(0x80000000, 0)
	if maxExt >= 0x80000001 {
		_, _, ecxExt, _ := cpuid(0x80000001, 0)
		// ECX bit 2 = AMD SVM (AMD-V)
		if (ecxExt & (1 << 2)) != 0 {
			cpuInfo.VirtualizationCapable = true
			cpuInfo.VirtualizationTech = "AMD-V (SVM)"
		}
	}

	// Processor Brand String (0x80000002 - 0x80000004)
	if maxExt >= 0x80000004 {
		var sb strings.Builder
		for leaf := uint32(0x80000002); leaf <= 0x80000004; leaf++ {
			a, b, c, d := cpuid(leaf, 0)
			sb.WriteString(regsToString4(a, b, c, d))
		}
		brand := strings.TrimSpace(strings.ReplaceAll(sb.String(), "\x00", ""))
		if brand != "" {
			cpuInfo.BrandName = strings.Join(strings.Fields(brand), " ")
		}
	}

	// Infer expected virtualization technology name even when masked by Ring -1 hypervisor
	if !cpuInfo.VirtualizationCapable {
		switch cpuInfo.Vendor {
		case "GenuineIntel":
			cpuInfo.VirtualizationTech = "Intel VT-x (masked by active hypervisor or disabled in BIOS)"
		case "AuthenticAMD":
			cpuInfo.VirtualizationTech = "AMD-V / SVM (masked by active hypervisor or disabled in BIOS)"
		}
	}

	// Hypervisor Leaves (0x40000000+)
	if hvInfo.HypervisorPresent {
		maxHvLeaf, hEbx, hEcx, hEdx := cpuid(0x40000000, 0)
		hvInfo.MaxHypervisorLeaf = maxHvLeaf
		hvInfo.VendorID = strings.TrimRight(regsToString(hEbx, hEcx, hEdx), "\x00")

		// Hyper-V TLFS Leaf 0x40000003: Partition Feature Identification
		// EAX = lower 32 bits, EBX = upper 32 bits of HV_PARTITION_PRIVILEGE_MASK
		// EBX bit 0  (bit 32 overall) = CreatePartitions (exclusive to Root/Host partition)
		// EBX bit 12 (bit 44 overall) = CpuManagement    (Root/Host partition privilege)
		if hvInfo.VendorID == "Microsoft Hv" && maxHvLeaf >= 0x40000003 {
			fEax, fEbx, _, _ := cpuid(0x40000003, 0)
			hvInfo.Leaf40000003EAX = fEax
			hvInfo.Leaf40000003EBX = fEbx
			hvInfo.HyperVCreatePartitions = (fEbx & (1 << 0)) != 0
			hvInfo.HyperVCpuManagement = (fEbx & (1 << 12)) != 0
			hvInfo.HyperVRootPartition = hvInfo.HyperVCreatePartitions || hvInfo.HyperVCpuManagement
		}
	}

	return cpuInfo, hvInfo
}

func regsToString(r1, r2, r3 uint32) string {
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], r1)
	binary.LittleEndian.PutUint32(buf[4:8], r2)
	binary.LittleEndian.PutUint32(buf[8:12], r3)
	return string(buf[:])
}

func regsToString4(r1, r2, r3, r4 uint32) string {
	var buf [16]byte
	binary.LittleEndian.PutUint32(buf[0:4], r1)
	binary.LittleEndian.PutUint32(buf[4:8], r2)
	binary.LittleEndian.PutUint32(buf[8:12], r3)
	binary.LittleEndian.PutUint32(buf[12:16], r4)
	return string(buf[:])
}
