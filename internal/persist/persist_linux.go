//go:build linux

package persist

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	binName        = "iomux-gui"
	desktopName    = "iomux.desktop"
	serviceName    = "iomux.service"
	iconName       = "iomux.png"
	maxStderrBytes = 8 * 1024
)

type linuxPaths struct {
	binPath       string
	desktopPath   string
	iconPath      string
	iconsRoot     string
	appsDir       string
	systemdDir    string
	servicePath   string
	autostartDir  string
	autostartPath string
}

func resolvePaths() (linuxPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || !filepath.IsAbs(home) {
		return linuxPaths{}, fmt.Errorf("cannot resolve user home directory")
	}
	home = filepath.Clean(home)

	dataHome := filepath.Join(home, ".local", "share")
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" && filepath.IsAbs(v) {
		dataHome = filepath.Clean(v)
	}
	configHome := filepath.Join(home, ".config")
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" && filepath.IsAbs(v) {
		configHome = filepath.Clean(v)
	}

	appsDir := filepath.Join(dataHome, "applications")
	iconsRoot := filepath.Join(dataHome, "icons", "hicolor")
	systemdDir := filepath.Join(configHome, "systemd", "user")
	autostartDir := filepath.Join(configHome, "autostart")

	return linuxPaths{
		binPath:       filepath.Join(home, ".local", "iomux", "bin", binName),
		desktopPath:   filepath.Join(appsDir, desktopName),
		iconPath:      filepath.Join(iconsRoot, "256x256", "apps", iconName),
		iconsRoot:     iconsRoot,
		appsDir:       appsDir,
		systemdDir:    systemdDir,
		servicePath:   filepath.Join(systemdDir, serviceName),
		autostartDir:  autostartDir,
		autostartPath: filepath.Join(autostartDir, desktopName),
	}, nil
}

// Probe inspects IOMux's current App Menu and boot/login autostart status.
func Probe(ctx context.Context) Status {
	p, err := resolvePaths()
	if err != nil {
		return Status{Supported: false}
	}

	initSys := detectInitSystem()
	useSystemdUser := canUseSystemdUser(ctx)

	st := Status{
		Supported:        true,
		AppMenuInstalled: fileExists(p.desktopPath) && fileExists(p.binPath),
		InstalledBinPath: p.binPath,
		DesktopEntryPath: p.desktopPath,
		IconPath:         p.iconPath,
		InitSystem:       initSys,
	}

	// Detect currently active autostart backend (check both so switching DEs stays accurate)
	if fileExists(p.servicePath) && isSystemdUserEnabled(ctx) {
		st.AutostartEnabled = true
		st.AutostartBackend = "systemd --user"
		st.AutostartPath = p.servicePath
		return st
	}
	if fileExists(p.autostartPath) {
		st.AutostartEnabled = true
		st.AutostartBackend = "XDG Autostart"
		st.AutostartPath = p.autostartPath
		return st
	}

	if useSystemdUser {
		st.AutostartBackend = "systemd --user"
		st.AutostartPath = p.servicePath
	} else {
		st.AutostartBackend = "XDG Autostart"
		st.AutostartPath = p.autostartPath
	}
	return st
}

// InstallAppMenu copies the running IOMux binary to ~/.local/iomux/bin/iomux-gui,
// installs the embedded app icon, and writes a Freedesktop .desktop launcher.
func InstallAppMenu(ctx context.Context, iconPNG []byte) (string, error) {
	p, err := resolvePaths()
	if err != nil {
		return "", err
	}
	if err := ensureInstalledBinary(p.binPath); err != nil {
		return "", err
	}
	if len(iconPNG) > 0 {
		if err := writeFileAtomic(p.iconPath, iconPNG, 0o644); err != nil {
			return "", fmt.Errorf("install icon: %w", err)
		}
	}
	desktopContent := buildDesktopEntry(p.binPath, false)
	if err := writeFileAtomic(p.desktopPath, []byte(desktopContent), 0o644); err != nil {
		return "", fmt.Errorf("write desktop entry: %w", err)
	}

	refreshDesktopCaches(ctx, p)
	return "IOMux has been installed as an app in your application menu.", nil
}

// RemoveAppMenu removes the Freedesktop .desktop launcher and icon.
// It keeps ~/.local/iomux/bin/iomux-gui intact if autostart is still enabled.
func RemoveAppMenu(ctx context.Context) (string, error) {
	p, err := resolvePaths()
	if err != nil {
		return "", err
	}
	_ = os.Remove(p.desktopPath)
	_ = os.Remove(p.iconPath)

	// Only remove the copied binary if autostart is not using it
	autostartActive := (fileExists(p.servicePath) && isSystemdUserEnabled(ctx)) || fileExists(p.autostartPath)
	if !autostartActive {
		_ = os.Remove(p.binPath)
	}
	refreshDesktopCaches(ctx, p)
	return "Removed IOMux from application menu.", nil
}

// SetAutostart enables or disables automatic startup of IOMux on graphical login/boot.
// Uses systemctl --user (graphical-session.target) when supported, and falls back to
// XDG Autostart (~/.config/autostart/iomux.desktop) for OpenRC, runit, XFCE, Cinnamon, etc.
func SetAutostart(ctx context.Context, enable bool, iconPNG []byte) (string, error) {
	p, err := resolvePaths()
	if err != nil {
		return "", err
	}

	if !enable {
		if sysBin, ok := trustedBin("systemctl"); ok && fileExists(p.servicePath) {
			_ = runUserCmd(ctx, sysBin, "--user", "disable", serviceName)
		}
		_ = os.Remove(p.servicePath)
		if sysBin, ok := trustedBin("systemctl"); ok && detectInitSystem() == "systemd" {
			_ = runUserCmd(ctx, sysBin, "--user", "daemon-reload")
		}
		_ = os.Remove(p.autostartPath)

		// Clean up binary if App Menu is not installed either
		if !fileExists(p.desktopPath) {
			_ = os.Remove(p.binPath)
		}
		return "Disabled IOMux autostart on boot/login.", nil
	}

	// Ensure persistent binary & icon exist before wiring autostart
	if err := ensureInstalledBinary(p.binPath); err != nil {
		return "", err
	}
	if len(iconPNG) > 0 && !fileExists(p.iconPath) {
		_ = writeFileAtomic(p.iconPath, iconPNG, 0o644)
	}

	if canUseSystemdUser(ctx) {
		// Remove any stale XDG autostart file to prevent double-launch
		_ = os.Remove(p.autostartPath)

		unit := buildSystemdUserUnit(p.binPath)
		if err := writeFileAtomic(p.servicePath, []byte(unit), 0o644); err != nil {
			return "", fmt.Errorf("write systemd user unit: %w", err)
		}
		sysBin, ok := trustedBin("systemctl")
		if !ok {
			return "", fmt.Errorf("systemctl not found")
		}
		if err := runUserCmd(ctx, sysBin, "--user", "daemon-reload"); err != nil {
			return "", fmt.Errorf("systemctl --user daemon-reload: %w", err)
		}
		if err := runUserCmd(ctx, sysBin, "--user", "enable", serviceName); err != nil {
			return "", fmt.Errorf("systemctl --user enable %s: %w", serviceName, err)
		}
		return "Enabled IOMux autostart via systemd --user.", nil
	}

	// Universal fallback: XDG Autostart (works across OpenRC, runit, Cinnamon, XFCE, etc.)
	entry := buildDesktopEntry(p.binPath, true)
	if err := writeFileAtomic(p.autostartPath, []byte(entry), 0o644); err != nil {
		return "", fmt.Errorf("write XDG autostart entry: %w", err)
	}
	return "Enabled IOMux autostart via XDG Autostart.", nil
}

func buildDesktopEntry(binPath string, autostart bool) string {
	execVal := quoteDesktopExec(binPath)
	var b strings.Builder
	b.WriteString("[Desktop Entry]\n")
	b.WriteString("Type=Application\n")
	b.WriteString("Name=IOMux\n")
	b.WriteString("GenericName=GPU Passthrough Control Center\n")
	b.WriteString("Comment=Audit GPUs, Display MUX, IOMMU bootloaders, and Libvirt VFIO passthrough\n")
	b.WriteString("Exec=")
	b.WriteString(execVal)
	b.WriteString("\n")
	b.WriteString("Icon=iomux\n")
	b.WriteString("Terminal=false\n")
	b.WriteString("Categories=System;Settings;HardwareSettings;\n")
	b.WriteString("Keywords=GPU;VFIO;IOMMU;Passthrough;KVM;Libvirt;MUX;\n")
	b.WriteString("StartupWMClass=iomux-gui\n")
	if autostart {
		b.WriteString("X-GNOME-Autostart-enabled=true\n")
	}
	return b.String()
}

func buildSystemdUserUnit(binPath string) string {
	execVal := quoteSystemdExec(binPath)
	return fmt.Sprintf(`[Unit]
Description=IOMux GPU Passthrough Control Center
PartOf=graphical-session.target
After=graphical-session.target

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=3

[Install]
WantedBy=graphical-session.target
`, execVal)
}

func quoteDesktopExec(path string) string {
	clean := stripControlChars(path)
	// Freedesktop Exec= expands % field codes; double % for literal percent signs.
	clean = strings.ReplaceAll(clean, "%", "%%")
	if strings.ContainsAny(clean, " \t\"'\\$`") {
		escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(clean)
		return `"` + escaped + `"`
	}
	return clean
}

func quoteSystemdExec(path string) string {
	clean := stripControlChars(path)
	// systemd ExecStart= expands % specifiers; double % for literal percent signs.
	clean = strings.ReplaceAll(clean, "%", "%%")
	if strings.ContainsAny(clean, " \t\"'\\") {
		escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(clean)
		return `"` + escaped + `"`
	}
	return clean
}

func ensureInstalledBinary(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate running binary: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(src); err == nil {
		src = resolved
	}

	srcInfo, err := os.Stat(src)
	if err != nil || !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("invalid executable path: %s", src)
	}
	if dstInfo, err := os.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("read binary: %w", err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".iomux-bin-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp binary: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("copy binary: %w", err)
	}
	if err := tmp.Chmod(0o700); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod binary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close binary: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("install binary to %s: %w", dst, err)
	}
	cleanup = false
	return nil
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".iomux-cfg-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func detectInitSystem() string {
	if dirExists("/run/systemd/system") {
		return "systemd"
	}
	if dirExists("/run/openrc") {
		return "OpenRC"
	}
	if dirExists("/run/runit") {
		return "runit"
	}
	if dirExists("/run/s6") {
		return "s6"
	}
	return "Unknown"
}

func canUseSystemdUser(ctx context.Context) bool {
	if !dirExists("/run/systemd/system") {
		return false
	}
	sysBin, ok := trustedBin("systemctl")
	if !ok {
		return false
	}
	// Check if graphical-session.target is active (KDE Plasma, GNOME, Hyprland/systemd, etc.).
	// On DEs like Cinnamon or XFCE that don't start graphical-session.target, we cleanly
	// fall back to XDG Autostart so the app actually launches on login.
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, sysBin, "--user", "is-active", "graphical-session.target")
	cmd.Env = sanitizedUserEnv()
	out, err := cmd.Output()
	if err == nil && strings.TrimSpace(string(out)) == "active" {
		return true
	}
	return false
}

func isSystemdUserEnabled(ctx context.Context) bool {
	sysBin, ok := trustedBin("systemctl")
	if !ok {
		return false
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, sysBin, "--user", "is-enabled", serviceName)
	cmd.Env = sanitizedUserEnv()
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "enabled"
}

func refreshDesktopCaches(ctx context.Context, p linuxPaths) {
	if bin, ok := trustedBin("update-desktop-database"); ok {
		_ = runUserCmd(ctx, bin, p.appsDir)
	}
	if bin, ok := trustedBin("gtk-update-icon-cache"); ok {
		_ = runUserCmd(ctx, bin, "-q", "-t", "-f", p.iconsRoot)
	}
}

func runUserCmd(ctx context.Context, binPath string, args ...string) error {
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, binPath, args...)
	cmd.Env = sanitizedUserEnv()
	stderr := &boundedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := cleanStderr(stderr.buf.Bytes())
		if msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return nil
}

func sanitizedUserEnv() []string {
	var clean []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "LD_") ||
			strings.HasPrefix(upper, "PATH=") ||
			strings.HasPrefix(upper, "ENV=") ||
			strings.HasPrefix(upper, "BASH_ENV=") ||
			strings.HasPrefix(upper, "IFS=") {
			continue
		}
		clean = append(clean, kv)
	}
	clean = append(clean, "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C")
	return clean
}

type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	rem := b.max - b.buf.Len()
	if rem <= 0 {
		return orig, nil
	}
	if len(p) > rem {
		p = p[:rem]
	}
	_, _ = b.buf.Write(p)
	return orig, nil
}

func cleanStderr(raw []byte) string {
	var sb strings.Builder
	sb.Grow(len(raw))
	for _, c := range raw {
		switch {
		case c == '\n' || c == '\r' || c == '\t':
			sb.WriteByte(' ')
		case c >= 0x20 && c != 0x7F:
			sb.WriteByte(c)
		}
	}
	return strings.TrimSpace(sb.String())
}

func trustedBin(name string) (string, bool) {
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
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 {
			continue
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			if sys.Uid != 0 && (isRoot || sys.Uid != 65534) {
				continue
			}
		}
		return resolved, true
	}
	return "", false
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func stripControlChars(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x20 && s[i] != 0x7F {
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}
