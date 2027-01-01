//go:build windows

package probe

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/tech-house-blr/iomux/internal/model"
)

type regGPUEntry struct {
	DriverDesc       string
	DriverVersion    string
	ProviderName     string
	MatchingDeviceID string
	VRAMBytes        uint64
}

func probeWindowsHostInfo() model.HostInfo {
	hostname, _ := os.Hostname()
	info := model.HostInfo{
		Hostname:   hostname,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		IsElevated: isProcessElevated(),
	}

	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE)
	if err != nil {
		info.ProductName = "Windows"
		return info
	}
	defer k.Close()

	productName, _, _ := k.GetStringValue("ProductName")
	editionID, _, _ := k.GetStringValue("EditionID")
	displayVer, _, _ := k.GetStringValue("DisplayVersion")
	if displayVer == "" {
		displayVer, _, _ = k.GetStringValue("ReleaseId")
	}
	buildStr, _, _ := k.GetStringValue("CurrentBuildNumber")
	if buildStr == "" {
		buildStr, _, _ = k.GetStringValue("CurrentBuild")
	}
	installType, _, _ := k.GetStringValue("InstallationType")
	ubr, _, ubrErr := k.GetIntegerValue("UBR")

	// Windows 11 keeps "Windows 10" in Registry ProductName for app-compat;
	// normalize cleanly when Build >= 22000 on client editions.
	buildNum, _ := strconv.Atoi(buildStr)
	if buildNum >= 22000 && strings.Contains(productName, "Windows 10") && !strings.Contains(strings.ToLower(installType), "server") {
		productName = strings.Replace(productName, "Windows 10", "Windows 11", 1)
	}

	if ubrErr == nil && buildStr != "" {
		buildStr = fmt.Sprintf("%s.%d", buildStr, ubr)
	}

	info.ProductName = productName
	info.EditionID = editionID
	info.DisplayVersion = displayVer
	info.BuildNumber = buildStr
	info.InstallationType = installType
	info.IsServerSKU = strings.Contains(strings.ToLower(installType), "server") ||
		strings.Contains(strings.ToLower(productName), "server") ||
		strings.Contains(strings.ToLower(editionID), "server")
	info.BootManager = "Windows Boot Manager"
	info.BootManagerConfig = "BCD Store"
	info.SecureBootState = probeRegistrySecureBoot()

	return info
}

func probeRegistrySecureBoot() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\SecureBoot\State`, registry.QUERY_VALUE)
	if err != nil {
		return "Unavailable"
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("UEFISecureBootEnabled")
	if err != nil {
		return "Unavailable"
	}
	if v != 0 {
		return "Enabled"
	}
	return "Disabled"
}

func isProcessElevated() bool {
	var token windows.Token
	err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token)
	if err != nil {
		return false
	}
	defer token.Close()
	return token.IsElevated()
}

// probeRegistryGPUs reads the Windows Display Adapter class registry entries
// to capture exact 64-bit VRAM (HardwareInformation.qwMemorySize), avoiding
// Win32_VideoController.AdapterRAM's 4 GiB 32-bit overflow cap.
func probeRegistryGPUs() []regGPUEntry {
	const displayClassPath = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`
	parent, err := registry.OpenKey(registry.LOCAL_MACHINE, displayClassPath, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil
	}
	defer parent.Close()

	subkeys, err := parent.ReadSubKeyNames(-1)
	if err != nil {
		return nil
	}

	var entries []regGPUEntry
	for _, sub := range subkeys {
		if len(sub) != 4 {
			continue
		}
		if _, err := strconv.Atoi(sub); err != nil {
			continue
		}
		k, err := registry.OpenKey(parent, sub, registry.QUERY_VALUE)
		if err != nil {
			continue
		}

		desc, _, _ := k.GetStringValue("DriverDesc")
		ver, _, _ := k.GetStringValue("DriverVersion")
		prov, _, _ := k.GetStringValue("ProviderName")
		matchID, _, _ := k.GetStringValue("MatchingDeviceId")
		vram := readRegVRAM(k)
		k.Close()

		if desc == "" && matchID == "" {
			continue
		}
		entries = append(entries, regGPUEntry{
			DriverDesc:       strings.TrimSpace(desc),
			DriverVersion:    strings.TrimSpace(ver),
			ProviderName:     strings.TrimSpace(prov),
			MatchingDeviceID: strings.ToUpper(strings.TrimSpace(matchID)),
			VRAMBytes:        vram,
		})
	}
	return entries
}

func readRegVRAM(k registry.Key) uint64 {
	if qv, _, err := k.GetIntegerValue("HardwareInformation.qwMemorySize"); err == nil && qv > 0 {
		return qv
	}
	if b, _, err := k.GetBinaryValue("HardwareInformation.qwMemorySize"); err == nil && len(b) >= 8 {
		return binary.LittleEndian.Uint64(b[:8])
	}
	if dv, _, err := k.GetIntegerValue("HardwareInformation.MemorySize"); err == nil && dv > 0 {
		return dv
	}
	if b, _, err := k.GetBinaryValue("HardwareInformation.MemorySize"); err == nil {
		if len(b) >= 8 {
			return binary.LittleEndian.Uint64(b[:8])
		}
		if len(b) >= 4 {
			return uint64(binary.LittleEndian.Uint32(b[:4]))
		}
	}
	return 0
}

func probeRegistryVBS() (vbsEnabled bool, hvciEnabled bool) {
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\DeviceGuard`, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetIntegerValue("EnableVirtualizationBasedSecurity"); err == nil && v != 0 {
			vbsEnabled = true
		}
		k.Close()
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\DeviceGuard\Scenarios\HypervisorEnforcedCodeIntegrity`, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetIntegerValue("Enabled"); err == nil && v != 0 {
			hvciEnabled = true
		}
		k.Close()
	}
	return vbsEnabled, hvciEnabled
}

func registryKeyExists(root registry.Key, path string) bool {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	k.Close()
	return true
}

func probeInstalledSoftwarePaths() (vmwareInstalled bool, vboxInstalled bool, vboxInstallDir string) {
	vmwarePaths := []string{
		`SOFTWARE\VMware, Inc.\VMware Workstation`,
		`SOFTWARE\WOW6432Node\VMware, Inc.\VMware Workstation`,
		`SOFTWARE\VMware, Inc.\VMware Player`,
		`SOFTWARE\WOW6432Node\VMware, Inc.\VMware Player`,
	}
	for _, p := range vmwarePaths {
		if registryKeyExists(registry.LOCAL_MACHINE, p) {
			vmwareInstalled = true
			break
		}
	}

	vboxPaths := []string{
		`SOFTWARE\Oracle\VirtualBox`,
		`SOFTWARE\WOW6432Node\Oracle\VirtualBox`,
	}
	for _, p := range vboxPaths {
		if k, err := registry.OpenKey(registry.LOCAL_MACHINE, p, registry.QUERY_VALUE); err == nil {
			vboxInstalled = true
			if dir, _, err := k.GetStringValue("InstallDir"); err == nil && dir != "" {
				vboxInstallDir = dir
			}
			k.Close()
			break
		}
	}
	return vmwareInstalled, vboxInstalled, vboxInstallDir
}

// probeRegistryDeviceLocation reads LocationInformation from the PnP Enum key
// as a native fallback when Get-PnpDeviceProperty LocationPaths is unavailable.
func probeRegistryDeviceLocation(pnpInstanceID string) string {
	pnpInstanceID = strings.TrimSpace(pnpInstanceID)
	if pnpInstanceID == "" || strings.Contains(pnpInstanceID, "..") || strings.ContainsRune(pnpInstanceID, '/') {
		return ""
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\`+pnpInstanceID, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	if loc, _, err := k.GetStringValue("LocationInformation"); err == nil {
		return strings.TrimSpace(loc)
	}
	return ""
}

// probeRegistryWSLDistros reads HKCU\Software\Microsoft\Windows\CurrentVersion\Lxss
// to enumerate registered WSL 1 / WSL 2 distributions directly from the Registry.
func probeRegistryWSLDistros() (defaultVersion int, distros []model.WSLDistro) {
	parent, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return 0, nil
	}
	defer parent.Close()

	defaultGUID, _, _ := parent.GetStringValue("DefaultDistribution")
	if dv, _, err := parent.GetIntegerValue("DefaultVersion"); err == nil {
		defaultVersion = int(dv)
	}

	subkeys, err := parent.ReadSubKeyNames(-1)
	if err != nil {
		return defaultVersion, nil
	}
	for _, sub := range subkeys {
		if !strings.HasPrefix(sub, "{") {
			continue
		}
		k, err := registry.OpenKey(parent, sub, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		name, _, _ := k.GetStringValue("DistributionName")
		ver, _, _ := k.GetIntegerValue("Version")
		k.Close()
		if name == "" {
			continue
		}
		if ver == 0 {
			ver = 1
		}
		distros = append(distros, model.WSLDistro{
			Name:      name,
			State:     "Registered",
			Version:   int(ver),
			IsDefault: strings.EqualFold(sub, defaultGUID),
		})
	}
	return defaultVersion, distros
}
