//go:build windows

package probe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/alphacfter/iomux/internal/model"
)

const (
	maxSubprocessOutputBytes = 4 * 1024 * 1024 // 4 MiB cap on subprocess stdout/stderr
	maxInventoryFileBytes    = 1 * 1024 * 1024 // 1 MiB cap on VMware inventory.vmls
)

// system32Binary resolves a Windows system executable strictly inside %SystemRoot%\System32
// (never from CWD or user-modifiable PATH) to prevent binary planting when elevated.
func system32Binary(relPath string) (string, error) {
	sysDir, err := windows.GetSystemDirectory()
	if err != nil || sysDir == "" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		sysDir = filepath.Join(root, "System32")
	}
	full := filepath.Clean(filepath.Join(sysDir, relPath))
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return "", fmt.Errorf("trusted system binary not found: %s", full)
	}
	return full, nil
}

// isTrustedProgramFilesPath verifies a third-party executable resides inside
// %ProgramFiles% or %ProgramFiles(x86)% (or System32) rather than a user-writable folder.
func isTrustedProgramFilesPath(exePath string) bool {
	cleaned := strings.ToLower(filepath.Clean(exePath))
	var trustedRoots []string
	for _, envKey := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			trustedRoots = append(trustedRoots, strings.ToLower(filepath.Clean(v))+string(filepath.Separator))
		}
	}
	if sysDir, err := windows.GetSystemDirectory(); err == nil && sysDir != "" {
		trustedRoots = append(trustedRoots, strings.ToLower(filepath.Clean(sysDir))+string(filepath.Separator))
	}
	for _, r := range trustedRoots {
		if strings.HasPrefix(cleaned, r) {
			return true
		}
	}
	return false
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	rem := l.max - l.buf.Len()
	if rem <= 0 {
		return origLen, nil
	}
	if len(p) > rem {
		p = p[:rem]
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

type psBatchPayload struct {
	FirmwareType      string                 `json:"firmware_type"`
	DeviceGuard       *psDeviceGuard         `json:"device_guard"`
	OptionalFeatures  []psOptionalFeature    `json:"optional_features"`
	VideoControllers  []psVideoController    `json:"video_controllers"`
	PnpDisplays       []psPnpDisplay         `json:"pnp_displays"`
	PartitionableGPUs []psPartitionableGPU   `json:"partitionable_gpus"`
	HyperVVMs         []psHyperVVM           `json:"hyperv_vms"`
	HyperVVMError     string                 `json:"hyperv_vm_error"`
	GPUPCheckError    string                 `json:"gpup_check_error"`
	IsLaptop          bool                   `json:"is_laptop"`
	HasDMUXAcpi       bool                   `json:"has_dmux_acpi"`
	HasOEMMux         bool                   `json:"has_oem_mux"`
	InternalPanels    int                    `json:"internal_panels"`
}

type psDeviceGuard struct {
	VirtualizationBasedSecurityStatus int   `json:"vbs_status"`
	SecurityServicesConfigured        []int `json:"services_configured"`
	SecurityServicesRunning           []int `json:"services_running"`
	AvailableSecurityProperties       []int `json:"available_properties"`
}

type psOptionalFeature struct {
	Name        string `json:"name"`
	Caption     string `json:"caption"`
	InstallState int   `json:"install_state"` // 1=Enabled, 2=Disabled, 3=Absent
}

type psVideoController struct {
	Name                string `json:"name"`
	PNPDeviceID         string `json:"pnp_device_id"`
	AdapterRAM          uint64 `json:"adapter_ram"`
	DriverVersion       string `json:"driver_version"`
	Status              string `json:"status"`
	AdapterCompatibility string `json:"adapter_compatibility"`
	CurrentWidth        uint32 `json:"current_width"`
	CurrentHeight       uint32 `json:"current_height"`
}

type psPnpDisplay struct {
	FriendlyName  string   `json:"friendly_name"`
	InstanceId    string   `json:"instance_id"`
	Status        string   `json:"status"`
	LocationPaths []string `json:"location_paths"`
}

type psPartitionableGPU struct {
	Name          string `json:"name"`
	TotalVRAM     uint64 `json:"total_vram"`
	AvailableVRAM uint64 `json:"available_vram"`
}

type psHyperVVM struct {
	Name        string `json:"name"`
	ID          string `json:"id"`
	State       string `json:"state"`
	Generation  int    `json:"generation"`
	Version     string `json:"version"`
	MemoryMB    uint64 `json:"memory_mb"`
	HasGPUP     bool   `json:"has_gpup"`
	HasDDA      bool   `json:"has_dda"`
}

const windowsBatchProbeScript = `
$ErrorActionPreference = 'SilentlyContinue'
$ProgressPreference = 'SilentlyContinue'

$result = [ordered]@{
    firmware_type      = $env:firmware_type
    device_guard       = $null
    optional_features  = @()
    video_controllers  = @()
    pnp_displays       = @()
    partitionable_gpus = @()
    hyperv_vms         = @()
    hyperv_vm_error    = ''
    gpup_check_error   = ''
    is_laptop          = $false
    has_dmux_acpi      = $false
    has_oem_mux        = $false
    internal_panels    = 0
}

try {
    $bat = Get-CimInstance -ClassName Win32_Battery -ErrorAction Stop | Select-Object -First 1
    if ($bat) { $result.is_laptop = $true }
} catch {}

try {
    $mons = Get-CimInstance -Namespace root\wmi -ClassName WmiMonitorConnectionParams -ErrorAction Stop
    foreach ($m in $mons) {
        if ($m.VideoOutputTechnology -eq 11 -or $m.VideoOutputTechnology -eq 2147483648) {
            $result.internal_panels++
            $result.is_laptop = $true
        }
    }
} catch {}

try {
    $wmiReg = Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\WmiAcpi' -ErrorAction SilentlyContinue
    $nvDmux = Get-ChildItem -Path 'HKLM:\SYSTEM\CurrentControlSet\Enum\ACPI' -Recurse -Depth 2 -ErrorAction SilentlyContinue | Where-Object { $_.Name -match 'NVDA0820|NPCF|VPC2004|ASUS' }
    if ($nvDmux) { $result.has_oem_mux = $true }
    $dmuxWmi = Get-CimClass -Namespace root\wmi -ErrorAction SilentlyContinue | Where-Object { $_.CimClassName -match '603E9613|AcpiMux|DisplayMux|NV_' }
    if ($dmuxWmi) { $result.has_dmux_acpi = $true }
} catch {}

if (-not $result.firmware_type) {
    try {
        $sb = Confirm-SecureBootUEFI -ErrorAction Stop
        $result.firmware_type = 'UEFI'
    } catch {
        if ($_.Exception.Message -match 'not supported') {
            $result.firmware_type = 'Legacy BIOS'
        } else {
            $result.firmware_type = 'UEFI'
        }
    }
}

try {
    $dg = Get-CimInstance -Namespace root\Microsoft\Windows\DeviceGuard -ClassName Win32_DeviceGuard -ErrorAction Stop | Select-Object -First 1
    if ($dg) {
        $result.device_guard = [ordered]@{
            vbs_status           = [int]$dg.VirtualizationBasedSecurityStatus
            services_configured  = @($dg.SecurityServicesConfigured | ForEach-Object { [int]$_ })
            services_running     = @($dg.SecurityServicesRunning | ForEach-Object { [int]$_ })
            available_properties = @($dg.AvailableSecurityProperties | ForEach-Object { [int]$_ })
        }
    }
} catch {}

try {
    $wanted = @(
        'Microsoft-Hyper-V-All',
        'Microsoft-Hyper-V',
        'Microsoft-Hyper-V-Hypervisor',
        'Microsoft-Hyper-V-Management-PowerShell',
        'VirtualMachinePlatform',
        'HypervisorPlatform',
        'Containers-DisposableClientVM'
    )
    $feats = Get-CimInstance -ClassName Win32_OptionalFeature -ErrorAction Stop | Where-Object { $wanted -contains $_.Name }
    $result.optional_features = @($feats | ForEach-Object {
        [ordered]@{
            name          = [string]$_.Name
            caption       = [string]$_.Caption
            install_state = [int]$_.InstallState
        }
    })
} catch {}

try {
    $vcs = Get-CimInstance -ClassName Win32_VideoController -ErrorAction Stop
    $result.video_controllers = @($vcs | ForEach-Object {
        [ordered]@{
            name                  = [string]$_.Name
            pnp_device_id         = [string]$_.PNPDeviceID
            adapter_ram           = if ($_.AdapterRAM) { [uint64]$_.AdapterRAM } else { [uint64]0 }
            driver_version        = [string]$_.DriverVersion
            status                = [string]$_.Status
            adapter_compatibility = [string]$_.AdapterCompatibility
            current_width         = if ($_.CurrentHorizontalResolution) { [uint32]$_.CurrentHorizontalResolution } else { [uint32]0 }
            current_height        = if ($_.CurrentVerticalResolution) { [uint32]$_.CurrentVerticalResolution } else { [uint32]0 }
        }
    })
} catch {}

try {
    $pnp = Get-PnpDevice -Class Display -ErrorAction Stop
    $result.pnp_displays = @($pnp | ForEach-Object {
        $loc = @()
        try {
            $prop = Get-PnpDeviceProperty -InstanceId $_.InstanceId -KeyName 'DEVPKEY_Device_LocationPaths' -ErrorAction Stop
            if ($prop -and $prop.Data) { $loc = @($prop.Data | ForEach-Object { [string]$_ }) }
        } catch {}
        [ordered]@{
            friendly_name  = [string]$_.FriendlyName
            instance_id    = [string]$_.InstanceId
            status         = [string]$_.Status
            location_paths = $loc
        }
    })
} catch {}

if (Get-Command Get-VMHostPartitionableGpu -ErrorAction SilentlyContinue) {
    try {
        $pgpus = Get-VMHostPartitionableGpu -ErrorAction Stop
        $result.partitionable_gpus = @($pgpus | ForEach-Object {
            [ordered]@{
                name           = [string]$_.Name
                total_vram     = if ($_.TotalVRAM) { [uint64]$_.TotalVRAM } else { [uint64]0 }
                available_vram = if ($_.AvailableVRAM) { [uint64]$_.AvailableVRAM } else { [uint64]0 }
            }
        })
    } catch {
        $result.gpup_check_error = $_.Exception.Message
    }
}

if (Get-Command Get-VM -ErrorAction SilentlyContinue) {
    try {
        $vms = Get-VM -ErrorAction Stop
        $result.hyperv_vms = @($vms | ForEach-Object {
            $hasGpup = $false
            $hasDda = $false
            try {
                $ga = Get-VMGpuPartitionAdapter -VM $_ -ErrorAction SilentlyContinue
                if ($ga) { $hasGpup = $true }
            } catch {}
            try {
                $da = Get-VMAssignableDevice -VM $_ -ErrorAction SilentlyContinue
                if ($da) { $hasDda = $true }
            } catch {}
            $memBytes = if ($_.MemoryAssigned -gt 0) { [uint64]$_.MemoryAssigned } else { [uint64]$_.MemoryStartup }
            [ordered]@{
                name       = [string]$_.Name
                id         = [string]$_.Id
                state      = [string]$_.State
                generation = [int]$_.Generation
                version    = [string]$_.Version
                memory_mb  = [uint64]($memBytes / 1MB)
                has_gpup   = $hasGpup
                has_dda    = $hasDda
            }
        })
    } catch {
        $result.hyperv_vm_error = $_.Exception.Message
    }
}

$result | ConvertTo-Json -Depth 6 -Compress
`

func runPowerShellBatchProbe(ctx context.Context) (*psBatchPayload, error) {
	psExe, err := system32Binary(`WindowsPowerShell\v1.0\powershell.exe`)
	if err != nil {
		return nil, err
	}

	tctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tctx, psExe,
		"-NoLogo",
		"-NoProfile",
		"-NonInteractive",
		"-Command", windowsBatchProbeScript,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	stdout := &limitedBuffer{max: maxSubprocessOutputBytes}
	stderr := &limitedBuffer{max: 64 * 1024}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if stdout.buf.Len() == 0 {
			return nil, fmt.Errorf("powershell batch probe failed: %w (%s)", err, strings.TrimSpace(stderr.buf.String()))
		}
	}

	raw := strings.TrimSpace(stdout.buf.String())
	if raw == "" {
		return nil, fmt.Errorf("powershell batch probe returned empty output")
	}

	// Trim any unexpected prefix lines before the JSON object.
	if idx := strings.IndexByte(raw, '{'); idx > 0 {
		raw = raw[idx:]
	}

	var payload psBatchPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("parse powershell JSON: %w", err)
	}
	return &payload, nil
}

func probeBCDLaunchType(ctx context.Context, isElevated bool) string {
	if !isElevated {
		return "Requires Administrator"
	}
	bcdExe, err := system32Binary("bcdedit.exe")
	if err != nil {
		return "Unknown"
	}
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tctx, bcdExe, "/enum", "{current}")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	outBuf := &limitedBuffer{max: 256 * 1024}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	if err := cmd.Run(); err != nil {
		return "Unknown"
	}
	out := outBuf.buf.Bytes()

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "hypervisorlaunchtype") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return fields[1]
			}
		}
	}
	return "Not Explicitly Set (Default)"
}

func probeWSL(ctx context.Context) model.WSLInfo {
	info := model.WSLInfo{}

	// First check Registry Lxss key (works even if wsl.exe isn't on PATH or sandboxed)
	regDefaultVer, regDistros := probeRegistryWSLDistros()
	if regDefaultVer > 0 {
		info.DefaultVersion = regDefaultVer
	}
	if len(regDistros) > 0 {
		info.Installed = true
		info.Distros = regDistros
	}

	wslPath := ""
	var wslCandidates []string
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		wslCandidates = append(wslCandidates, filepath.Join(pf, "WSL", "wsl.exe"))
	} else {
		wslCandidates = append(wslCandidates, `C:\Program Files\WSL\wsl.exe`)
	}
	if sysWSL, err := system32Binary("wsl.exe"); err == nil {
		wslCandidates = append(wslCandidates, sysWSL)
	}
	for _, cand := range wslCandidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && isTrustedProgramFilesPath(cand) {
			wslPath = cand
			info.Installed = true
			break
		}
	}
	if wslPath == "" {
		return info
	}

	// Check wsl --status
	{
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(tctx, wslPath, "--status")
		cmd.Env = append(os.Environ(), "WSL_UTF8=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		out, err := cmd.CombinedOutput()
		cancel()
		text := decodeWindowsConsoleOutput(out)
		if err == nil || strings.Contains(strings.ToLower(text), "default version") || strings.Contains(strings.ToLower(text), "kernel version") {
			info.Installed = true
			parseWSLStatusText(text, &info)
		}
	}

	// Check wsl --list --verbose (enriches live Running/Stopped states)
	{
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(tctx, wslPath, "--list", "--verbose")
		cmd.Env = append(os.Environ(), "WSL_UTF8=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		out, err := cmd.CombinedOutput()
		cancel()
		text := decodeWindowsConsoleOutput(out)
		if err == nil {
			parsed := parseWSLDistros(text)
			if len(parsed) > 0 {
				info.Installed = true
				info.Distros = parsed
			}
		}
	}

	return info
}

func decodeWindowsConsoleOutput(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	// Detect UTF-16LE BOM or null-interleaved ASCII (common with wsl.exe)
	isUTF16LE := false
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		isUTF16LE = true
		b = b[2:]
	} else if len(b) >= 4 {
		nullCount := 0
		sampleLen := len(b)
		if sampleLen > 64 {
			sampleLen = 64
		}
		for i := 1; i < sampleLen; i += 2 {
			if b[i] == 0 {
				nullCount++
			}
		}
		if nullCount >= sampleLen/4 {
			isUTF16LE = true
		}
	}

	if isUTF16LE {
		u16 := make([]uint16, len(b)/2)
		for i := 0; i < len(u16); i++ {
			u16[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
		}
		return strings.TrimPrefix(string(utf16.Decode(u16)), "\ufeff")
	}
	return strings.TrimPrefix(string(b), "\ufeff")
}

func parseWSLStatusText(text string, info *model.WSLInfo) {
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(lower, "default version"):
			if idx := strings.LastIndex(line, ":"); idx >= 0 {
				if v, err := strconv.Atoi(strings.TrimSpace(line[idx+1:])); err == nil {
					info.DefaultVersion = v
				}
			}
		case strings.Contains(lower, "kernel version"):
			if idx := strings.LastIndex(line, ":"); idx >= 0 {
				info.KernelVersion = strings.TrimSpace(line[idx+1:])
			}
		case strings.Contains(lower, "wslg version"):
			if idx := strings.LastIndex(line, ":"); idx >= 0 {
				info.WSLgVersion = strings.TrimSpace(line[idx+1:])
			}
		}
	}
}

func parseWSLDistros(text string) []model.WSLDistro {
	var distros []model.WSLDistro
	scanner := bufio.NewScanner(strings.NewReader(text))
	firstLine := true
	for scanner.Scan() {
		rawLine := strings.TrimRight(scanner.Text(), "\r\n")
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		if firstLine {
			firstLine = false
			// Header line is usually "NAME STATE VERSION"
			if strings.Contains(strings.ToUpper(trimmed), "NAME") && strings.Contains(strings.ToUpper(trimmed), "STATE") {
				continue
			}
		}

		isDefault := false
		if strings.HasPrefix(trimmed, "*") {
			isDefault = true
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "*"))
		}

		fields := strings.Fields(trimmed)
		if len(fields) < 3 {
			continue
		}
		ver, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil {
			continue
		}
		state := fields[len(fields)-2]
		name := strings.Join(fields[:len(fields)-2], " ")

		distros = append(distros, model.WSLDistro{
			Name:      name,
			State:     state,
			Version:   ver,
			IsDefault: isDefault,
		})
	}
	return distros
}

// probeVirtualBoxVMs queries VBoxManage only from trusted Program Files directories.
func probeVirtualBoxVMs(ctx context.Context, installDir string) []model.VirtualMachine {
	var candidates []string
	if installDir != "" {
		cand := filepath.Join(installDir, "VBoxManage.exe")
		if isTrustedProgramFilesPath(cand) {
			candidates = append(candidates, cand)
		}
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		candidates = append(candidates, filepath.Join(pf, "Oracle", "VirtualBox", "VBoxManage.exe"))
	} else {
		candidates = append(candidates, `C:\Program Files\Oracle\VirtualBox\VBoxManage.exe`)
	}

	var vboxManage string
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && isTrustedProgramFilesPath(c) {
			vboxManage = c
			break
		}
	}
	if vboxManage == "" {
		return nil
	}

	running := map[string]bool{}
	{
		tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		cmd := exec.CommandContext(tctx, vboxManage, "list", "runningvms")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if out, err := cmd.Output(); err == nil {
			for _, id := range parseVBoxVMList(string(out)) {
				running[id.ID] = true
			}
		}
		cancel()
	}

	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, vboxManage, "list", "vms")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}

	vms := parseVBoxVMList(string(out))
	for i := range vms {
		if running[vms[i].ID] {
			vms[i].State = "Running"
		} else {
			vms[i].State = "Powered Off"
		}
	}
	return vms
}

var vboxLineRe = regexp.MustCompile(`^"(.+)"\s+\{([^}]+)\}$`)

func parseVBoxVMList(text string) []model.VirtualMachine {
	var vms []model.VirtualMachine
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		m := vboxLineRe.FindStringSubmatch(line)
		if len(m) == 3 {
			vms = append(vms, model.VirtualMachine{
				Name:         m[1],
				ID:           m[2],
				Hypervisor:   "Oracle VirtualBox",
				HypervisorID: "vbox",
				Type:         "Type-2 / WHPX VM",
			})
		}
	}
	return vms
}

// probeVMwareVMs inspects the current user's VMware inventory.vmls cleanly without launching VMware.
func probeVMwareVMs() []model.VirtualMachine {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return nil
	}
	invPath := filepath.Join(appData, "VMware", "inventory.vmls")
	st, err := os.Stat(invPath)
	if err != nil || st.IsDir() || st.Size() > maxInventoryFileBytes {
		return nil
	}
	b, err := os.ReadFile(invPath)
	if err != nil {
		return nil
	}

	names := map[string]string{}
	configs := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(b))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.Trim(strings.TrimSpace(parts[1]), `"`)
		if val == "" {
			continue
		}
		if strings.HasSuffix(key, ".DisplayName") {
			prefix := strings.TrimSuffix(key, ".DisplayName")
			names[prefix] = val
		} else if strings.HasSuffix(key, ".config") {
			prefix := strings.TrimSuffix(key, ".config")
			configs[prefix] = val
		}
	}

	var vms []model.VirtualMachine
	for prefix, cfg := range configs {
		name := names[prefix]
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(cfg), filepath.Ext(cfg))
		}
		vms = append(vms, model.VirtualMachine{
			Name:         name,
			ID:           cfg,
			Hypervisor:   "VMware Workstation",
			HypervisorID: "vmware",
			Type:         "Type-2 / WHPX VM",
			State:        "Registered",
			Notes:        cfg,
		})
	}
	return vms
}
