//go:build linux

package bootcfg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	maxBootConfigBytes = 256 * 1024
	maxStderrBytes     = 8 * 1024
)

// ErrAuthCancelled is returned when the user cancels the Polkit pkexec prompt.
var ErrAuthCancelled = errors.New("authentication cancelled")

// PreviewIOMMU returns a human-readable summary of the exact bootloader config
// file, kernel parameters, and regeneration tool that ApplyIOMMU will execute
// before requesting elevation.
func PreviewIOMMU(bootManager, configPath, cpuVendor string, enable bool) (string, error) {
	target, regenCmd, regenArgs, err := resolveBootloaderPlan(bootManager, configPath)
	if err != nil {
		return "", err
	}
	flags := strings.Join(RequiredIOMMUFlags(cpuVendor), " ")
	action := fmt.Sprintf("add '%s' to %s", flags, target)
	if !enable {
		action = fmt.Sprintf("remove IOMMU flags from %s", target)
	}
	if regenCmd != "" {
		tool := filepath.Base(regenCmd)
		if len(regenArgs) > 0 {
			tool += " " + strings.Join(regenArgs, " ")
		}
		return fmt.Sprintf("Planned boot change: %s (timestamped backup created) and run %s.", action, tool), nil
	}
	return fmt.Sprintf("Planned boot change: %s (timestamped backup created).", action), nil
}

// ApplyIOMMU enables or disables IOMMU kernel parameters in the detected Linux
// bootloader configuration, creating a timestamped backup and regenerating boot entries.
func ApplyIOMMU(ctx context.Context, bootManager, configPath, cpuVendor string, enable bool) (string, error) {
	target, regenCmd, regenArgs, err := resolveBootloaderPlan(bootManager, configPath)
	if err != nil {
		return "", err
	}

	existingBytes, readErr := readBoundedConfig(target, maxBootConfigBytes)
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", fmt.Errorf("cannot read %s: %w", target, readErr)
	}
	existing := string(existingBytes)

	updated, err := transformBootConfig(target, existing, func(raw string) string {
		return updateCmdlineTokens(raw, cpuVendor, enable)
	})
	if err != nil {
		return "", err
	}

	if updated == existing {
		if enable {
			return fmt.Sprintf("IOMMU flags already present in %s", target), nil
		}
		return fmt.Sprintf("IOMMU flags already removed from %s", target), nil
	}

	// Stage the validated config file with 0600 permissions before elevating
	tmp, err := os.CreateTemp("", "iomux-bootcfg-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create staged config: %w", err)
	}
	stagedPath := tmp.Name()
	defer os.Remove(stagedPath)

	_ = tmp.Chmod(0o600)
	if _, err := tmp.WriteString(updated); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write staged config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync staged config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close staged config: %w", err)
	}

	backupPath := fmt.Sprintf("%s.iomux.bak.%s", target, time.Now().Format("20060102-150405"))
	if err := commitPrivilegedConfig(ctx, stagedPath, target, backupPath, regenCmd, regenArgs); err != nil {
		return "", err
	}

	action := "Enabled"
	if !enable {
		action = "Disabled"
	}
	if regenCmd != "" {
		return fmt.Sprintf("%s IOMMU in %s and ran %s. Reboot to apply.", action, target, filepath.Base(regenCmd)), nil
	}
	return fmt.Sprintf("%s IOMMU in %s. Reboot to apply.", action, target), nil
}

func resolveBootloaderPlan(bootManager, configPath string) (target string, regenCmd string, regenArgs []string, err error) {
	switch bootManager {
	case "Limine":
		target = "/etc/default/limine"
		if bin, ok := trustedBin("limine-update"); ok {
			regenCmd = bin
		} else if bin, ok := trustedBin("limine-mkinitcpio"); ok {
			regenCmd = bin
		}
		return target, regenCmd, nil, nil

	case "GRUB":
		target = "/etc/default/grub"
		if bin, ok := trustedBin("update-grub"); ok {
			return target, bin, nil, nil
		}
		if bin, ok := trustedBin("grub-mkconfig"); ok {
			return target, bin, []string{"-o", "/boot/grub/grub.cfg"}, nil
		}
		if bin, ok := trustedBin("grub2-mkconfig"); ok {
			return target, bin, []string{"-o", "/boot/grub2/grub.cfg"}, nil
		}
		return target, "", nil, nil

	case "Proxmox Boot Tool":
		target = "/etc/kernel/cmdline"
		if bin, ok := trustedBin("proxmox-boot-tool"); ok {
			return target, bin, []string{"refresh"}, nil
		}
		return target, "", nil, nil

	case "systemd boot":
		if configPath == "/etc/sdboot-manage.conf" || fileReadable("/etc/sdboot-manage.conf") {
			target = "/etc/sdboot-manage.conf"
			if bin, ok := trustedBin("sdboot-manage"); ok {
				return target, bin, []string{"gen"}, nil
			}
			return target, "", nil, nil
		}
		return "", "", nil, fmt.Errorf("direct /boot/loader/entries editing requires sdboot-manage or manual entry edit")

	case "rEFInd":
		return "/boot/refind_linux.conf", "", nil, nil

	default:
		return "", "", nil, fmt.Errorf("automatic IOMMU editing is not supported for boot manager %q", bootManager)
	}
}

func commitPrivilegedConfig(ctx context.Context, stagedPath, targetPath, backupPath, regenCmd string, regenArgs []string) error {
	// Strict static shell script receiving ONLY positional parameters ($1..$4 + regen args).
	// Zero user-supplied strings are ever interpolated into the script body.
	const applyScript = `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
unset ENV BASH_ENV IFS
STAGED="$1"
TARGET="$2"
BACKUP="$3"
REGEN="$4"
shift 4
if [ -f "$TARGET" ]; then
    cp -p "$TARGET" "$BACKUP"
    install -m 0600 -o root -g root "$STAGED" "$TARGET"
    chmod --reference="$BACKUP" "$TARGET"
else
    install -m 0644 -o root -g root "$STAGED" "$TARGET"
fi
if [ -n "$REGEN" ]; then
    "$REGEN" "$@"
fi
`
	args := []string{"/bin/sh", "-c", applyScript, "iomux-apply", stagedPath, targetPath, backupPath, regenCmd}
	args = append(args, regenArgs...)

	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.CommandContext(tctx, args[0], args[1:]...)
	} else {
		pkexecBin, ok := trustedBin("pkexec")
		if !ok {
			return fmt.Errorf("pkexec not found; run IOMux with sudo or install polkit")
		}
		cmd = exec.CommandContext(tctx, pkexecBin, args...)
	}
	cmd.Env = sanitizedPrivEnv()

	stderr := &boundedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && (exitErr.ExitCode() == 126 || exitErr.ExitCode() == 127) {
			return ErrAuthCancelled
		}
		msg := cleanStderr(stderr.buf.Bytes())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// RequiredIOMMUFlags returns the kernel parameters needed to enable IOMMU on the host CPU.
func RequiredIOMMUFlags(cpuVendor string) []string {
	switch cpuVendor {
	case "GenuineIntel":
		return []string{"intel_iommu=on", "iommu=pt"}
	case "AuthenticAMD":
		return []string{"amd_iommu=on", "iommu=pt"}
	default:
		return []string{"iommu=pt"}
	}
}

func updateCmdlineTokens(raw, cpuVendor string, enable bool) string {
	var kept []string
	for _, tok := range strings.Fields(raw) {
		lower := strings.ToLower(tok)
		if strings.HasPrefix(lower, "intel_iommu=") ||
			strings.HasPrefix(lower, "amd_iommu=") ||
			strings.HasPrefix(lower, "iommu=") {
			continue
		}
		kept = append(kept, tok)
	}
	if enable {
		kept = append(kept, RequiredIOMMUFlags(cpuVendor)...)
	}
	return strings.Join(kept, " ")
}

var limineDefaultRe = regexp.MustCompile(`^(\s*KERNEL_CMDLINE\[default\]\s*\+?=)"([^"]*)"(.*)$`)

func transformBootConfig(target, existing string, fn func(string) string) (string, error) {
	switch target {
	case "/etc/default/limine":
		curCmdline, _ := os.ReadFile("/proc/cmdline")
		return transformLimineConfig(existing, strings.TrimSpace(string(curCmdline)), fn), nil
	case "/etc/default/grub":
		return transformQuotedAssignment(existing, "GRUB_CMDLINE_LINUX_DEFAULT", fn), nil
	case "/etc/sdboot-manage.conf":
		return transformQuotedAssignment(existing, "LINUX_OPTIONS", fn), nil
	case "/etc/kernel/cmdline":
		return transformSingleLineCmdline(existing, fn), nil
	case "/boot/refind_linux.conf":
		return transformRefindConfig(existing, fn), nil
	default:
		return "", fmt.Errorf("unsupported bootloader config target: %s", target)
	}
}

func transformLimineConfig(existing, currentCmdline string, fn func(string) string) string {
	lines := strings.Split(existing, "\n")
	found := false
	for i, line := range lines {
		if m := limineDefaultRe.FindStringSubmatch(line); len(m) == 4 {
			newVal := fn(m[2])
			lines[i] = fmt.Sprintf(`%s"%s"%s`, m[1], newVal, m[3])
			found = true
			break
		}
	}
	if !found {
		base := fn(currentCmdline)
		newLine := fmt.Sprintf(`KERNEL_CMDLINE[default]+="%s"`, base)
		trimmed := strings.TrimRight(existing, "\n")
		if trimmed == "" {
			return newLine + "\n"
		}
		return trimmed + "\n" + newLine + "\n"
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func transformQuotedAssignment(existing, key string, fn func(string) string) string {
	re := regexp.MustCompile(`^(\s*` + regexp.QuoteMeta(key) + `\s*=)"([^"]*)"(.*)$`)
	lines := strings.Split(existing, "\n")
	found := false
	for i, line := range lines {
		if m := re.FindStringSubmatch(line); len(m) == 4 {
			newVal := fn(m[2])
			lines[i] = fmt.Sprintf(`%s"%s"%s`, m[1], newVal, m[3])
			found = true
			break
		}
	}
	if !found {
		newLine := fmt.Sprintf(`%s="%s"`, key, fn(""))
		trimmed := strings.TrimRight(existing, "\n")
		if trimmed == "" {
			return newLine + "\n"
		}
		return trimmed + "\n" + newLine + "\n"
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func transformSingleLineCmdline(existing string, fn func(string) string) string {
	return fn(existing) + "\n"
}

var refindStanzaRe = regexp.MustCompile(`^(\s*"[^"]+"\s+)"([^"]*)"(.*)$`)

func transformRefindConfig(existing string, fn func(string) string) string {
	lines := strings.Split(existing, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if m := refindStanzaRe.FindStringSubmatch(line); len(m) == 4 {
			newVal := fn(m[2])
			lines[i] = fmt.Sprintf(`%s"%s"%s`, m[1], newVal, m[3])
		}
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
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

func fileReadable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func readBoundedConfig(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("config file %s exceeds %d byte safety limit", path, maxBytes)
	}
	return data, nil
}

func sanitizedPrivEnv() []string {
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
