//go:build windows

package probe

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"

	"github.com/tech-house-blr/iomux/internal/model"
)

// queryDriversSCM inspects Windows kernel driver and service states using
// read-only SCM permissions with a Registry fallback (Services key) so
// standard or restricted users always detect installed hypervisor drivers.
func queryDriversSCM(names []string) []model.DriverStatus {
	results := make([]model.DriverStatus, 0, len(names))

	scm, scmErr := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if scmErr == nil {
		defer windows.CloseServiceHandle(scm)
	}

	for _, name := range names {
		ds := model.DriverStatus{
			Name:  name,
			State: "Not Installed",
		}

		if scmErr == nil {
			if namePtr, err := windows.UTF16PtrFromString(name); err == nil {
				sh, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
				if err != nil {
					sh, err = windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS)
				}
				if err == nil {
					ds.Installed = true
					var status windows.SERVICE_STATUS
					if err := windows.QueryServiceStatus(sh, &status); err == nil {
						ds.State = serviceStateString(svc.State(status.CurrentState))
						ds.Running = svc.State(status.CurrentState) == svc.Running
					}
					if displayName, startType, ok := queryServiceConfigReadOnly(sh); ok {
						ds.DisplayName = displayName
						ds.StartType = startType
					}
					windows.CloseServiceHandle(sh)
					results = append(results, ds)
					continue
				}
			}
		}

		// Fallback: read HKLM\SYSTEM\CurrentControlSet\Services\<name> directly
		if regDS, ok := queryDriverFromRegistry(name); ok {
			results = append(results, regDS)
			continue
		}

		results = append(results, ds)
	}
	return results
}

func queryDriverFromRegistry(name string) (model.DriverStatus, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+name, registry.QUERY_VALUE)
	if err != nil {
		return model.DriverStatus{}, false
	}
	defer k.Close()

	disp, _, _ := k.GetStringValue("DisplayName")
	startVal, _, err := k.GetIntegerValue("Start")
	startType := "Unknown"
	state := "Installed (State Unverified)"
	if err == nil {
		switch startVal {
		case 0:
			startType = "Boot"
		case 1:
			startType = "System"
		case 2:
			startType = "Auto"
		case 3:
			startType = "Manual"
		case 4:
			startType = "Disabled"
			state = "Disabled"
		}
	}
	return model.DriverStatus{
		Name:        name,
		DisplayName: disp,
		Installed:   true,
		Running:     false,
		State:       state,
		StartType:   startType,
	}, true
}

func queryServiceConfigReadOnly(sh windows.Handle) (displayName string, startType string, ok bool) {
	var needed uint32
	_ = windows.QueryServiceConfig(sh, nil, 0, &needed)
	if needed == 0 || needed > 64*1024 {
		return "", "", false
	}
	// Allocate uint64 slice to guarantee 8-byte alignment for QUERY_SERVICE_CONFIG pointer fields.
	words := make([]uint64, (int(needed)+7)/8)
	cfg := (*windows.QUERY_SERVICE_CONFIG)(unsafe.Pointer(&words[0]))
	if err := windows.QueryServiceConfig(sh, cfg, needed, &needed); err != nil {
		return "", "", false
	}
	if cfg.DisplayName != nil {
		displayName = windows.UTF16PtrToString(cfg.DisplayName)
	}
	switch cfg.StartType {
	case windows.SERVICE_BOOT_START:
		startType = "Boot"
	case windows.SERVICE_SYSTEM_START:
		startType = "System"
	case windows.SERVICE_AUTO_START:
		startType = "Auto"
	case windows.SERVICE_DEMAND_START:
		startType = "Manual"
	case windows.SERVICE_DISABLED:
		startType = "Disabled"
	default:
		startType = "Unknown"
	}
	return displayName, startType, true
}

func serviceStateString(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "Stopped"
	case svc.StartPending:
		return "Starting"
	case svc.StopPending:
		return "Stopping"
	case svc.Running:
		return "Running"
	case svc.ContinuePending:
		return "Resuming"
	case svc.PausePending:
		return "Pausing"
	case svc.Paused:
		return "Paused"
	default:
		return "Unknown"
	}
}

// snapshotRunningProcesses returns a lowercase map of currently running Windows process names.
func snapshotRunningProcesses() map[string]bool {
	procs := make(map[string]bool)
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return procs
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return procs
	}
	for {
		exe := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		if exe != "" {
			procs[exe] = true
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return procs
}
