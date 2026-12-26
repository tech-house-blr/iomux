package persist

// Status describes IOMux's current application menu integration and boot/login
// autostart state on the host OS.
type Status struct {
	Supported        bool
	AppMenuInstalled bool
	InstalledBinPath string
	DesktopEntryPath string
	IconPath         string
	AutostartEnabled bool
	AutostartBackend string // e.g. "systemd --user" or "XDG Autostart"
	AutostartPath    string // unit or autostart .desktop path
	InitSystem       string // e.g. "systemd", "OpenRC", "runit", "Unknown"
}
