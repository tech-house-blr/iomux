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
	note := "timestamped backup created"
	if !enable {
		if isHostIOMMUDefaultOn(cpuVendor) {
			action = fmt.Sprintf("remove explicit IOMMU boot flags from %s", target)
			note = "IOMMU stays active by kernel default; timestamped backup created"
		} else {
			action = fmt.Sprintf("remove IOMMU flags from %s", target)
		}
	}
	if regenCmd != "" {
		tool := filepath.Base(regenCmd)
		if len(regenArgs) > 0 {
			tool += " " + strings.Join(regenArgs, " ")
		}
		return fmt.Sprintf("Planned boot change: %s (%s) and run %s.", action, note, tool), nil
	}
	return fmt.Sprintf("Planned boot change: %s (%s).", action, note), nil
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

	if !enable && isHostIOMMUDefaultOn(cpuVendor) {
		if regenCmd != "" {
			return fmt.Sprintf("Removed explicit IOMMU boot flags from %s and ran %s. Reboot to return to kernel default IOMMU mode.", target, filepath.Base(regenCmd)), nil
		}
		return fmt.Sprintf("Removed explicit IOMMU boot flags from %s. Reboot to return to kernel default IOMMU mode.", target), nil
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
			var content string
			if raw, rerr := readBoundedConfig(target, maxBootConfigBytes); rerr == nil {
				content = string(raw)
			}
			return target, bin, grub2MkconfigArgs(content), nil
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

// grubUsesBLS reports whether /etc/default/grub enables Boot Loader
// Specification (BLS) entries (Fedora 30+, RHEL 9+).
func grubUsesBLS(grubDefaultContent string) bool {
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

// grub2MkconfigArgs returns the arguments for grub2-mkconfig, adding
// --update-bls-cmdline when BLS is enabled so /boot/loader/entries/*.conf
// actually picks up kernel command-line changes.
func grub2MkconfigArgs(grubDefaultContent string) []string {
	if grubUsesBLS(grubDefaultContent) {
		return []string{"-o", "/boot/grub2/grub.cfg", "--update-bls-cmdline"}
	}
	return []string{"-o", "/boot/grub2/grub.cfg"}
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

// isHostIOMMUDefaultOn reports whether the running kernel enables IOMMU by
// default when no explicit intel_iommu/amd_iommu/iommu boot flags are set.
func isHostIOMMUDefaultOn(cpuVendor string) bool {
	if groups, err := os.ReadDir("/sys/kernel/iommu_groups"); err == nil && len(groups) > 0 {
		if rawCmd, err := readBoundedConfig("/proc/cmdline", 64*1024); err == nil {
			hasFlag := false
			for _, tok := range strings.Fields(string(rawCmd)) {
				low := strings.ToLower(tok)
				if strings.HasPrefix(low, "intel_iommu=") || strings.HasPrefix(low, "amd_iommu=") || strings.HasPrefix(low, "iommu=") {
					hasFlag = true
					break
				}
			}
			if !hasFlag {
				return true
			}
		}
	}

	kverBytes, _ := readBoundedConfig("/proc/sys/kernel/osrelease", 1024)
	kver := strings.TrimSpace(string(kverBytes))
	if kver != "" {
		for _, p := range []string{"/boot/config-" + kver, "/usr/lib/modules/" + kver + "/config"} {
			if cfg, err := readBoundedConfig(p, 512*1024); err == nil {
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

var (
	limineDefaultDQRe = regexp.MustCompile(`^(\s*KERNEL_CMDLINE\[\s*(?:"default"|'default'|default)\s*\]\s*\+?=\s*)"([^"]*)"(.*)$`)
	limineDefaultSQRe = regexp.MustCompile(`^(\s*KERNEL_CMDLINE\[\s*(?:"default"|'default'|default)\s*\]\s*\+?=\s*)'([^']*)'(.*)$`)
)

func transformBootConfig(target, existing string, fn func(string) string) (string, error) {
	switch target {
	case "/etc/default/limine":
		curCmdline, _ := os.ReadFile("/proc/cmdline")
		return transformLimineConfig(existing, strings.TrimSpace(string(curCmdline)), fn), nil
	case "/etc/default/grub":
		return transformGrubConfig(existing, fn), nil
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
		if m := limineDefaultDQRe.FindStringSubmatch(line); len(m) == 4 {
			newVal := fn(m[2])
			lines[i] = fmt.Sprintf(`%s"%s"%s`, m[1], newVal, m[3])
			found = true
			break
		}
		if m := limineDefaultSQRe.FindStringSubmatch(line); len(m) == 4 {
			newVal := fn(m[2])
			lines[i] = fmt.Sprintf(`%s'%s'%s`, m[1], newVal, m[3])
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

func matchQuotedVarLine(line, key string) (prefix, quote, val, suffix string, ok bool) {
	dqRe := regexp.MustCompile(`^(\s*` + regexp.QuoteMeta(key) + `\s*=\s*)"([^"]*)"(.*)$`)
	if m := dqRe.FindStringSubmatch(line); len(m) == 4 {
		return m[1], `"`, m[2], m[3], true
	}
	sqRe := regexp.MustCompile(`^(\s*` + regexp.QuoteMeta(key) + `\s*=\s*)'([^']*)'(.*)$`)
	if m := sqRe.FindStringSubmatch(line); len(m) == 4 {
		return m[1], `'`, m[2], m[3], true
	}
	return "", "", "", "", false
}

// transformGrubConfig updates GRUB_CMDLINE_LINUX_DEFAULT and GRUB_CMDLINE_LINUX
// consistently so flags placed in either variable are properly updated or removed
// without leaving behind stale duplicates or losing existing vfio-pci.ids entries.
func transformGrubConfig(existing string, fn func(string) string) string {
	lines := strings.Split(existing, "\n")
	defIdx, baseIdx := -1, -1
	var defPre, defQ, defVal, defSuf string
	var basePre, baseQ, baseVal, baseSuf string

	for i, line := range lines {
		if defIdx < 0 {
			if p, q, v, s, ok := matchQuotedVarLine(line, "GRUB_CMDLINE_LINUX_DEFAULT"); ok {
				defIdx, defPre, defQ, defVal, defSuf = i, p, q, v, s
				continue
			}
		}
		if baseIdx < 0 {
			if p, q, v, s, ok := matchQuotedVarLine(line, "GRUB_CMDLINE_LINUX"); ok {
				baseIdx, basePre, baseQ, baseVal, baseSuf = i, p, q, v, s
			}
		}
	}

	addedOnEmpty := strings.TrimSpace(fn(""))
	isRemoval := addedOnEmpty == ""
	hasManagedTokens := func(v string) bool {
		// If v contains no tokens managed by fn, fn(v) simply appends addedOnEmpty.
		expectedPlain := strings.TrimSpace(strings.Join(strings.Fields(v+" "+addedOnEmpty), " "))
		actual := strings.TrimSpace(strings.Join(strings.Fields(fn(v)), " "))
		return actual != expectedPlain
	}

	switch {
	case defIdx >= 0 && baseIdx >= 0:
		if isRemoval {
			lines[defIdx] = defPre + defQ + fn(defVal) + defQ + defSuf
			lines[baseIdx] = basePre + baseQ + fn(baseVal) + baseQ + baseSuf
		} else if hasManagedTokens(baseVal) && !hasManagedTokens(defVal) {
			// Respect distros/configs that keep kernel parameters in GRUB_CMDLINE_LINUX.
			lines[baseIdx] = basePre + baseQ + fn(baseVal) + baseQ + baseSuf
		} else if hasManagedTokens(baseVal) && hasManagedTokens(defVal) {
			// Consolidate managed tokens from both variables into GRUB_CMDLINE_LINUX_DEFAULT.
			stripManaged := func(v string) string {
				addedSet := make(map[string]bool)
				for _, t := range strings.Fields(addedOnEmpty) {
					if eq := strings.IndexByte(t, '='); eq > 0 {
						addedSet[strings.ToLower(t[:eq+1])] = true
					} else {
						addedSet[strings.ToLower(t)] = true
					}
				}
				var kept []string
				var moved []string
				for _, t := range strings.Fields(v) {
					low := strings.ToLower(t)
					matched := addedSet[low]
					if !matched {
						for pref := range addedSet {
							if strings.HasSuffix(pref, "=") && strings.HasPrefix(low, pref) {
								matched = true
								break
							}
						}
					}
					if !matched && (strings.HasPrefix(low, "intel_iommu=") || strings.HasPrefix(low, "amd_iommu=") || strings.HasPrefix(low, "iommu=") || strings.HasPrefix(low, "vfio_pci.ids=")) {
						matched = true
					}
					if matched {
						moved = append(moved, t)
					} else {
						kept = append(kept, t)
					}
				}
				defVal = strings.TrimSpace(strings.Join(append(moved, defVal), " "))
				return strings.Join(kept, " ")
			}
			lines[baseIdx] = basePre + baseQ + stripManaged(baseVal) + baseQ + baseSuf
			lines[defIdx] = defPre + defQ + fn(defVal) + defQ + defSuf
		} else {
			lines[defIdx] = defPre + defQ + fn(defVal) + defQ + defSuf
		}
	case defIdx >= 0:
		lines[defIdx] = defPre + defQ + fn(defVal) + defQ + defSuf
	case baseIdx >= 0:
		lines[baseIdx] = basePre + baseQ + fn(baseVal) + baseQ + baseSuf
	default:
		newLine := fmt.Sprintf(`GRUB_CMDLINE_LINUX_DEFAULT="%s"`, fn(""))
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
	lines := strings.Split(existing, "\n")
	found := false
	for i, line := range lines {
		if pre, q, val, suf, ok := matchQuotedVarLine(line, key); ok {
			lines[i] = pre + q + fn(val) + q + suf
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
