package model

import "time"

// SchemaVersion tracks the JSON schema of exported hardware/hypervisor reports.
const SchemaVersion = "1.1.0"

// SystemReport is the OS-agnostic audit payload produced by platform probes
// and consumed by the Gio desktop GUI and future execution planner.
type SystemReport struct {
	SchemaVersion string                   `json:"schema_version"`
	Timestamp     time.Time                `json:"timestamp"`
	Host          HostInfo                 `json:"host"`
	CPU           CPUInfo                  `json:"cpu"`
	CPUID         CPUIDHypervisorInfo      `json:"cpuid"`
	Control       HypervisorControlSummary `json:"control"`
	Hypervisors   []HypervisorEntry        `json:"hypervisors"`
	Type1VMs      []VirtualMachine         `json:"type1_vms"`
	OtherVMs      []VirtualMachine         `json:"other_vms,omitempty"`
	GPUs          []GPUDevice              `json:"gpus"`
	Monitors      []MonitorEntry           `json:"monitors,omitempty"`
	DisplayMux    DisplayMuxInfo           `json:"display_mux"`
	IOMMU         IOMMUInfo                `json:"iommu"`
	WSL           WSLInfo                  `json:"wsl"`
	Findings      []DiagnosticFinding      `json:"findings"`
	ProbeWarnings []string                 `json:"probe_warnings,omitempty"`
}

// HostInfo captures host operating system details and SKU eligibility.
type HostInfo struct {
	Hostname          string `json:"hostname"`
	OS                string `json:"os"`
	Arch              string `json:"arch"`
	ProductName       string `json:"product_name"`
	EditionID         string `json:"edition_id"`
	DisplayVersion    string `json:"display_version"`
	BuildNumber       string `json:"build_number"`
	KernelVersion     string `json:"kernel_version,omitempty"`
	KernelCmdline     string `json:"kernel_cmdline,omitempty"`
	InstallationType  string `json:"installation_type"`
	IsServerSKU       bool   `json:"is_server_sku"`
	IsElevated        bool   `json:"is_elevated"`
	FirmwareType      string `json:"firmware_type,omitempty"`
	SecureBootState   string `json:"secure_boot_state,omitempty"`
	BootManager       string `json:"boot_manager,omitempty"`
	BootManagerConfig string `json:"boot_manager_config,omitempty"`
}

// CPUInfo captures processor virtualization extensions and IOMMU hints.
type CPUInfo struct {
	Vendor                string `json:"vendor"`
	BrandName             string `json:"brand_name"`
	VirtualizationTech    string `json:"virtualization_tech"`
	VirtualizationCapable bool   `json:"virtualization_capable"`
	IOMMUAvailable        bool   `json:"iommu_available"`
	IOMMUDetail           string `json:"iommu_detail"`
}

// CPUIDHypervisorInfo holds raw Ring -1 hardware telemetry from x86 CPUID.
type CPUIDHypervisorInfo struct {
	Supported              bool   `json:"supported"`
	HypervisorPresent      bool   `json:"hypervisor_present"`
	VendorID               string `json:"vendor_id"`
	MaxHypervisorLeaf      uint32 `json:"max_hypervisor_leaf"`
	HyperVRootPartition    bool   `json:"hyperv_root_partition"`
	HyperVCreatePartitions bool   `json:"hyperv_create_partitions"`
	HyperVCpuManagement    bool   `json:"hyperv_cpu_management"`
	Leaf40000003EAX        uint32 `json:"leaf_40000003_eax"`
	Leaf40000003EBX        uint32 `json:"leaf_40000003_ebx"`
}

// SummaryFact is a compact key/value indicator displayed in the control card.
type SummaryFact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// HypervisorControlSummary answers: "Who currently controls the virtualization layer?"
type HypervisorControlSummary struct {
	PrimaryController string            `json:"primary_controller"`
	ControllerID      string            `json:"controller_id"` // hyperv, vbs, baremetal, vmware, vbox, kvm, xen, nested, unknown
	RingMinus1Active  bool              `json:"ring_minus1_active"`
	StatusBadge       string            `json:"status_badge,omitempty"`
	ExecutionModel    string            `json:"execution_model"`
	Summary           string            `json:"summary"`
	Facts             []SummaryFact     `json:"facts,omitempty"`
	VBS               VBSInfo           `json:"vbs"`
	BCDLaunchType     string            `json:"bcd_launch_type,omitempty"`
	OptionalFeatures  []OptionalFeature `json:"optional_features,omitempty"`
}

// VBSInfo tracks Windows Virtualization-Based Security (Core Isolation / HVCI).
type VBSInfo struct {
	StatusCode                  int      `json:"status_code"` // 0=Off, 1=Enabled(NotRunning), 2=Running, -1=Unknown
	StatusLabel                 string   `json:"status_label"`
	SecurityServicesConfigured  []string `json:"security_services_configured,omitempty"`
	SecurityServicesRunning     []string `json:"security_services_running,omitempty"`
	AvailableSecurityProperties []string `json:"available_security_properties,omitempty"`
	DMAProtectionAvailable      bool     `json:"dma_protection_available"`
	RegistryEnabled             bool     `json:"registry_enabled"`
	HVCIEnabled                 bool     `json:"hvci_enabled"`
}

// OptionalFeature tracks Windows virtualization-related optional features.
type OptionalFeature struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	State       string `json:"state"` // Enabled, Disabled, Unknown
}

// HypervisorEntry describes a detected or candidate hypervisor on the host.
type HypervisorEntry struct {
	ID               string         `json:"id"` // hyperv, vbs, wsl2, vmware, vbox, emulator
	Name             string         `json:"name"`
	Category         string         `json:"category"` // Type-1, Type-1 Security, Type-1 Utility VM, Type-2, Type-2 (WHPX)
	Installed        bool           `json:"installed"`
	Active           bool           `json:"active"`
	OwnsRingMinus1   bool           `json:"owns_ring_minus1"`
	Mode             string         `json:"mode"`
	ConflictLevel    string         `json:"conflict_level"` // none, info, warning, conflict
	ConflictNote     string         `json:"conflict_note"`
	Drivers          []DriverStatus `json:"drivers,omitempty"`
	RunningProcesses []string       `json:"running_processes,omitempty"`
}

// DriverStatus reports the Windows SCM status of a hypervisor kernel driver or service.
type DriverStatus struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Installed   bool   `json:"installed"`
	Running     bool   `json:"running"`
	State       string `json:"state"`
	StartType   string `json:"start_type,omitempty"`
}

// VirtualMachine represents a discovered Type-1 or Type-2 VM on the machine.
type VirtualMachine struct {
	Name              string   `json:"name"`
	ID                string   `json:"id,omitempty"`
	Hypervisor        string   `json:"hypervisor"`
	HypervisorID      string   `json:"hypervisor_id"` // hyperv, wsl2, kvm, virtmgr, vmware, vbox
	Type              string   `json:"type"`
	State             string   `json:"state"`
	VCPUs             int      `json:"vcpus,omitempty"`
	CPUModel          string   `json:"cpu_model,omitempty"`
	MemoryMB          uint64   `json:"memory_mb,omitempty"`
	Arch              string   `json:"arch,omitempty"`
	Machine           string   `json:"machine,omitempty"`
	Firmware          string   `json:"firmware,omitempty"`
	ConnectionURI     string   `json:"connection_uri,omitempty"`
	Autostart         bool     `json:"autostart,omitempty"`
	Version           string   `json:"version,omitempty"`
	VideoModel        string   `json:"video_model,omitempty"`
	Disks             []string `json:"disks,omitempty"`
	Networks          []string `json:"networks,omitempty"`
	PCIDevices        []string `json:"pci_devices,omitempty"`
	GPUAttached       bool     `json:"gpu_attached"`
	GPUAttachmentMode string   `json:"gpu_attachment_mode,omitempty"`
	Notes             string   `json:"notes,omitempty"`
}

// GPUDevice represents an installed host graphics adapter and its passthrough readiness.
type GPUDevice struct {
	Index              int                     `json:"index"`
	Name               string                  `json:"name"`
	Vendor             string                  `json:"vendor"`
	VendorKey          string                  `json:"vendor_key"` // nvidia, amd, intel, generic
	VendorID           string                  `json:"vendor_id,omitempty"`
	DeviceID           string                  `json:"device_id,omitempty"`
	InstanceID         string                  `json:"instance_id,omitempty"`
	LocationPath       string                  `json:"location_path,omitempty"`
	VRAMBytes          uint64                  `json:"vram_bytes"`
	VRAMDisplay        string                  `json:"vram_display"`
	KernelDriver       string                  `json:"kernel_driver,omitempty"`
	VFIOBootStaged     bool                    `json:"vfio_boot_staged,omitempty"`
	AssignedVM         string                  `json:"assigned_vm,omitempty"`
	AssignedVMState    string                  `json:"assigned_vm_state,omitempty"`
	DriverVersion      string                  `json:"driver_version,omitempty"`
	DriverProvider     string                  `json:"driver_provider,omitempty"`
	WDDMVersion        string                  `json:"wddm_version,omitempty"`
	IOMMUGroup         int                     `json:"iommu_group"`
	IOMMUGroupIsolated bool                    `json:"iommu_group_isolated,omitempty"`
	IOMMUGroupPeers    []string                `json:"iommu_group_peers,omitempty"`
	CompanionDevices   []string                `json:"companion_devices,omitempty"`
	RenderNode         string                  `json:"render_node,omitempty"`
	ConnectedOutputs   []string                `json:"connected_outputs,omitempty"`
	AttachedDisplays   []AttachedDisplay       `json:"attached_displays,omitempty"`
	ExternalPorts      []string                `json:"external_ports,omitempty"`
	HasInternalPanel   bool                    `json:"has_internal_panel,omitempty"`
	Status             string                  `json:"status,omitempty"`
	IsPrimaryDisplay   bool                    `json:"is_primary_display"`
	IsDiscrete         bool                    `json:"is_discrete"`
	Partitionable      bool                    `json:"partitionable"`
	PartitionPath      string                  `json:"partition_path,omitempty"`
	Readiness          GPUPassthroughReadiness `json:"readiness"`
}

// MonitorEntry represents a physical, virtual, or network-streamed monitor and
// maps it directly to the GPU (or software compositor) that drives it.
type MonitorEntry struct {
	Name           string `json:"name"`
	ConnectionType string `json:"connection_type"` // Physical, Virtual, Network
	Port           string `json:"port,omitempty"`
	Resolution     string `json:"resolution,omitempty"`
	Status         string `json:"status"`
	GPUName        string `json:"gpu_name,omitempty"`
	GPUVendorKey   string `json:"gpu_vendor_key,omitempty"`
	GPUBDF         string `json:"gpu_bdf,omitempty"`
	CanGPUSwitch   bool   `json:"can_gpu_switch"`
	SwitchNote     string `json:"switch_note,omitempty"`
}

// AttachedDisplay describes a physical monitor or internal panel currently hooked up to a GPU.
type AttachedDisplay struct {
	Port       string `json:"port"`
	Name       string `json:"name,omitempty"`
	Resolution string `json:"resolution,omitempty"`
	Status     string `json:"status"` // Active, Standby, Connected
	IsInternal bool   `json:"is_internal,omitempty"`
}

// PassthroughCheck grades a single OS-appropriate passthrough or GPU-sharing capability.
type PassthroughCheck struct {
	Label  string `json:"label"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// GPUPassthroughReadiness grades each passthrough method for a specific GPU.
type GPUPassthroughReadiness struct {
	Checks     []PassthroughCheck `json:"checks,omitempty"`
	GPUPStatus string             `json:"gpup_status,omitempty"` // Ready, Needs Hyper-V, Limited, Unsupported
	GPUPReason string             `json:"gpup_reason,omitempty"`
	DDAStatus  string             `json:"dda_status,omitempty"` // Ready, Requires Windows Server, Primary GPU Warning, Unsupported
	DDAReason  string             `json:"dda_reason,omitempty"`
	WSL2Status string             `json:"wsl2_status,omitempty"` // Ready, Needs WSL 2, Check Drivers, Unsupported
	WSL2Reason string             `json:"wsl2_reason,omitempty"`
}

// DisplayMuxInfo reports hardware Display MUX and Dynamic MUX (dMUX / Advanced Optimus)
// support, active internal panel routing, and direct dGPU display ports.
type DisplayMuxInfo struct {
	Applicable         bool     `json:"applicable"`
	IsLaptop           bool     `json:"is_laptop"`
	MUXSupported       bool     `json:"mux_supported"`
	DMUXSupported      bool     `json:"dmux_supported"`
	MUXStatus          string   `json:"mux_status"`
	DMUXStatus         string   `json:"dmux_status"`
	ActiveRoute        string   `json:"active_route"`
	InternalPanelOwner string   `json:"internal_panel_owner,omitempty"`
	DGPUWiredPorts     []string `json:"dgpu_wired_ports,omitempty"`
	DGPUOnVFIO         bool     `json:"dgpu_on_vfio,omitempty"`
	Signals            []string `json:"signals,omitempty"`
	Notes              string   `json:"notes,omitempty"`
}

// IOMMUInfo captures host IOMMU state, bootloader config metadata, and per-kernel IOMMU entries.
type IOMMUInfo struct {
	Applicable         bool              `json:"applicable"`
	RuntimeActive      bool              `json:"runtime_active"`
	DefaultOn          bool              `json:"default_on,omitempty"`
	ExplicitlyDisabled bool              `json:"explicitly_disabled,omitempty"`
	GroupCount         int               `json:"group_count"`
	CPUPlatform        string            `json:"cpu_platform"`      // Intel VT d, AMD Vi / IOMMU
	RecommendedFlags   string            `json:"recommended_flags"` // intel_iommu=on iommu=pt
	RuntimeFlags       string            `json:"runtime_flags,omitempty"`
	BootManager        string            `json:"boot_manager"`
	ConfigPath         string            `json:"config_path,omitempty"`
	UpdateCommand      string            `json:"update_command,omitempty"`
	ConfiguredGlobal   bool              `json:"configured_global"`
	CanModify          bool              `json:"can_modify"`
	NeedsReboot        bool              `json:"needs_reboot"`
	Kernels            []KernelBootEntry `json:"kernels,omitempty"`
}

// KernelBootEntry represents an installed kernel or bootloader entry and its IOMMU state.
type KernelBootEntry struct {
	Name            string `json:"name"`
	Version         string `json:"version,omitempty"`
	IsRunning       bool   `json:"is_running"`
	BootManager     string `json:"boot_manager"`
	ConfigSource    string `json:"config_source,omitempty"`
	IOMMUConfigured bool   `json:"iommu_configured"`
	IOMMUActive     bool   `json:"iommu_active"`
	IOMMUStatus     string `json:"iommu_status"` // Active, Configured (Reboot Required), Disabled
	IOMMUFlags      string `json:"iommu_flags,omitempty"`
}

// WSLInfo captures Windows Subsystem for Linux 2 state and GPU-PV readiness.
type WSLInfo struct {
	Installed      bool        `json:"installed"`
	DefaultVersion int         `json:"default_version"`
	KernelVersion  string      `json:"kernel_version,omitempty"`
	WSLgVersion    string      `json:"wslg_version,omitempty"`
	Distros        []WSLDistro `json:"distros,omitempty"`
	GPUReady       bool        `json:"gpu_ready"`
	Notes          string      `json:"notes,omitempty"`
}

// WSLDistro describes a single WSL distribution and whether it uses WSL 2 (Type-1 utility VM).
type WSLDistro struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Version   int    `json:"version"`
	IsDefault bool   `json:"is_default"`
}

// DiagnosticFinding represents a high-signal finding or recommendation for the user.
type DiagnosticFinding struct {
	Severity   string `json:"severity"` // ok, info, warn, error
	Title      string `json:"title"`
	Detail     string `json:"detail"`
	ActionHint string `json:"action_hint,omitempty"`
}
