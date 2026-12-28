//go:build linux

package bootcfg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	pciBDFRe = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	pciIDRe  = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)
)

const modprobeVFIOPath = "/etc/modprobe.d/iomux-vfio.conf"

// ValidatePCIBDF strictly verifies a Linux sysfs PCI Bus:Device.Function address.
func ValidatePCIBDF(bdf string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(bdf))
	if !pciBDFRe.MatchString(norm) {
		return "", fmt.Errorf("invalid PCI BDF address: %q", bdf)
	}
	return norm, nil
}

// SlotBDFs returns the target GPU BDF plus all sibling PCI functions on the same
// slot (e.g., 0000:01:00.0 + 0000:01:00.1 Audio) so the IOMMU group binds cleanly.
func SlotBDFs(gpuBDF string) ([]string, error) {
	norm, err := ValidatePCIBDF(gpuBDF)
	if err != nil {
		return nil, err
	}
	dot := strings.LastIndexByte(norm, '.')
	prefix := norm[:dot+1]
	matches, _ := filepath.Glob("/sys/bus/pci/devices/" + prefix + "*")

	bdfs := []string{norm}
	for _, m := range matches {
		b := strings.ToLower(filepath.Base(m))
		if b == norm {
			continue
		}
		if valid, err := ValidatePCIBDF(b); err == nil {
			bdfs = append(bdfs, valid)
		}
	}
	return bdfs, nil
}

// SlotPCIIDs returns the deduplicated vendor:device PCI IDs (e.g. 10de:28e0,
// 10de:22be) for a GPU and all sibling functions on the same PCIe slot.
func SlotPCIIDs(gpuBDF string) ([]string, error) {
	bdfs, err := SlotBDFs(gpuBDF)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(bdfs))
	var ids []string
	for _, bdf := range bdfs {
		vRaw, err := os.ReadFile(filepath.Join("/sys/bus/pci/devices", bdf, "vendor"))
		if err != nil {
			continue
		}
		dRaw, err := os.ReadFile(filepath.Join("/sys/bus/pci/devices", bdf, "device"))
		if err != nil {
			continue
		}
		v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(string(vRaw))), "0x")
		d := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(string(dRaw))), "0x")
		id := v + ":" + d
		if !pciIDRe.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("could not read PCI vendor/device IDs for %s", gpuBDF)
	}
	return ids, nil
}

// PreviewVFIOBootSwitch returns a human-readable summary of the exact boot
// configuration files, PCI IDs, and initramfs/bootloader commands that
// SwitchGPUDriver will apply before requesting elevation.
func PreviewVFIOBootSwitch(bootManager, configPath, gpuBDF string, toVFIO bool) (string, error) {
	slotIDs, err := SlotPCIIDs(gpuBDF)
	if err != nil {
		return "", err
	}
	target, regenCmd, regenArgs, err := resolveBootloaderPlan(bootManager, configPath)
	if err != nil {
		return "", err
	}

	existingBytes, readErr := readBoundedConfig(target, maxBootConfigBytes)
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", fmt.Errorf("cannot read %s: %w", target, readErr)
	}
	var finalIDs []string
	_, err = transformBootConfig(target, string(existingBytes), func(raw string) string {
		nextLine, ids := updateVFIOIDsInCmdline(raw, slotIDs, toVFIO)
		finalIDs = ids
		return nextLine
	})
	if err != nil {
		return "", err
	}

	initDropinPath, _, initCmd, initArgs := resolveInitramfsPlan(bootManager, len(finalIDs) > 0)
	if filepath.Base(initCmd) == "limine-mkinitcpio" {
		regenCmd = ""
		regenArgs = nil
	}

	var parts []string
	if len(finalIDs) > 0 {
		parts = append(parts, fmt.Sprintf("set vfio-pci.ids=%s in %s (backup created)", strings.Join(finalIDs, ","), target))
		modFiles := []string{modprobeVFIOPath}
		if initDropinPath != "" {
			modFiles = append(modFiles, initDropinPath)
		}
		parts = append(parts, "write "+strings.Join(modFiles, " + "))
	} else {
		parts = append(parts, fmt.Sprintf("remove %s from vfio-pci.ids in %s (backup created)", strings.Join(slotIDs, ","), target))
		rmFiles := []string{modprobeVFIOPath}
		if initDropinPath != "" {
			rmFiles = append(rmFiles, initDropinPath)
		}
		parts = append(parts, "remove "+strings.Join(rmFiles, " + "))
	}

	var cmds []string
	if initCmd != "" {
		c := filepath.Base(initCmd)
		if len(initArgs) > 0 {
			c += " " + strings.Join(initArgs, " ")
		}
		cmds = append(cmds, c)
	}
	if regenCmd != "" {
		c := filepath.Base(regenCmd)
		if len(regenArgs) > 0 {
			c += " " + strings.Join(regenArgs, " ")
		}
		cmds = append(cmds, c)
	}
	if len(cmds) > 0 {
		parts = append(parts, "run "+strings.Join(cmds, " + "))
	}

	return "Planned boot change: " + strings.Join(parts, ", ") + ".", nil
}

// SwitchGPUDriver stages a boot-time GPU driver switch between the host driver
// and vfio-pci by updating vfio-pci.ids in the detected Linux bootloader config
// and /etc/modprobe.d/iomux-vfio.conf, then regenerating boot entries.
// Changes take effect cleanly on reboot without risking a Wayland/DRM freeze.
func SwitchGPUDriver(ctx context.Context, bootManager, configPath, gpuBDF string, toVFIO bool) (string, error) {
	slotIDs, err := SlotPCIIDs(gpuBDF)
	if err != nil {
		return "", err
	}
	target, regenCmd, regenArgs, err := resolveBootloaderPlan(bootManager, configPath)
	if err != nil {
		return "", err
	}

	existingBytes, readErr := readBoundedConfig(target, maxBootConfigBytes)
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", fmt.Errorf("cannot read %s: %w", target, readErr)
	}
	existing := string(existingBytes)

	var finalIDs []string
	updated, err := transformBootConfig(target, existing, func(raw string) string {
		nextLine, ids := updateVFIOIDsInCmdline(raw, slotIDs, toVFIO)
		finalIDs = ids
		return nextLine
	})
	if err != nil {
		return "", err
	}

	// Build /etc/modprobe.d/iomux-vfio.conf content (or empty to remove it)
	modprobeContent := ""
	if len(finalIDs) > 0 {
		modprobeContent = buildModprobeVFIOConf(finalIDs)
	}

	// Resolve initramfs early-boot drop-in & rebuild command (critical on Arch/CachyOS/Fedora
	// where vfio_pci is a loadable module and must load before nvidia/amdgpu/snd_hda_intel).
	initDropinPath, initDropinContent, initCmd, initArgs := resolveInitramfsPlan(bootManager, len(finalIDs) > 0)
	if filepath.Base(initCmd) == "limine-mkinitcpio" {
		// limine-mkinitcpio regenerates both initramfs images and Limine boot entries.
		regenCmd = ""
		regenArgs = nil
	}

	curModprobe, modErr := readBoundedConfig(modprobeVFIOPath, maxBootConfigBytes)
	modprobeUnchanged := (modprobeContent == "" && os.IsNotExist(modErr)) ||
		(modErr == nil && string(curModprobe) == modprobeContent)

	initDropinUnchanged := true
	if initDropinPath != "" {
		curDropin, dErr := readBoundedConfig(initDropinPath, maxBootConfigBytes)
		initDropinUnchanged = (initDropinContent == "" && os.IsNotExist(dErr)) ||
			(dErr == nil && string(curDropin) == initDropinContent)
	}

	if updated == existing && modprobeUnchanged && initDropinUnchanged {
		if toVFIO {
			return fmt.Sprintf("GPU %s (%s) is already configured for vfio_pci in %s. Reboot to apply.", gpuBDF, strings.Join(slotIDs, ","), target), nil
		}
		return fmt.Sprintf("GPU %s (%s) is already configured for the host driver in %s. Reboot to apply.", gpuBDF, strings.Join(slotIDs, ","), target), nil
	}

	// Stage bootloader config with 0600 permissions
	stagedBoot, err := writeStagedTempFile("iomux-bootcfg-*.tmp", updated)
	if err != nil {
		return "", err
	}
	defer os.Remove(stagedBoot)

	// Stage modprobe config if needed (empty path signals removal)
	stagedModprobe := ""
	if modprobeContent != "" {
		stagedModprobe, err = writeStagedTempFile("iomux-modprobe-*.tmp", modprobeContent)
		if err != nil {
			return "", err
		}
		defer os.Remove(stagedModprobe)
	}

	// Stage initramfs drop-in if needed (empty path with non-empty initDropinPath signals removal)
	stagedInitDropin := ""
	if initDropinPath != "" && initDropinContent != "" {
		stagedInitDropin, err = writeStagedTempFile("iomux-initramfs-*.tmp", initDropinContent)
		if err != nil {
			return "", err
		}
		defer os.Remove(stagedInitDropin)
	}

	backupPath := fmt.Sprintf("%s.iomux.bak.%s", target, time.Now().Format("20060102-150405"))
	if err := commitBootModprobeInitramfs(
		ctx, stagedBoot, target, backupPath,
		stagedModprobe, stagedInitDropin, initDropinPath,
		initCmd, initArgs, regenCmd, regenArgs,
	); err != nil {
		return "", err
	}

	var ranTools []string
	if initCmd != "" {
		ranTools = append(ranTools, filepath.Base(initCmd))
	}
	if regenCmd != "" {
		ranTools = append(ranTools, filepath.Base(regenCmd))
	}
	idList := strings.Join(slotIDs, ",")
	if toVFIO {
		if len(ranTools) > 0 {
			return fmt.Sprintf("Configured %s (%s) for vfio_pci in %s and ran %s. Reboot to apply.", gpuBDF, idList, target, strings.Join(ranTools, " + ")), nil
		}
		return fmt.Sprintf("Configured %s (%s) for vfio_pci in %s. Reboot to apply.", gpuBDF, idList, target), nil
	}
	if len(ranTools) > 0 {
		return fmt.Sprintf("Restored %s (%s) to host driver in %s and ran %s. Reboot to apply.", gpuBDF, idList, target, strings.Join(ranTools, " + ")), nil
	}
	return fmt.Sprintf("Restored %s (%s) to host driver in %s. Reboot to apply.", gpuBDF, idList, target), nil
}

func updateVFIOIDsInCmdline(raw string, slotIDs []string, toVFIO bool) (string, []string) {
	slotSet := make(map[string]bool, len(slotIDs))
	for _, id := range slotIDs {
		slotSet[id] = true
	}

	var keptTokens []string
	var existingIDs []string
	seenIDs := make(map[string]bool)

	for _, tok := range strings.Fields(raw) {
		lower := strings.ToLower(tok)
		if strings.HasPrefix(lower, "vfio-pci.ids=") || strings.HasPrefix(lower, "vfio_pci.ids=") {
			val := tok[strings.IndexByte(tok, '=')+1:]
			for _, part := range strings.Split(val, ",") {
				id := strings.ToLower(strings.TrimSpace(part))
				if pciIDRe.MatchString(id) && !seenIDs[id] {
					seenIDs[id] = true
					existingIDs = append(existingIDs, id)
				}
			}
			continue
		}
		keptTokens = append(keptTokens, tok)
	}

	var nextIDs []string
	if toVFIO {
		nextIDs = append(nextIDs, existingIDs...)
		for _, id := range slotIDs {
			if !seenIDs[id] {
				seenIDs[id] = true
				nextIDs = append(nextIDs, id)
			}
		}
	} else {
		for _, id := range existingIDs {
			if !slotSet[id] {
				nextIDs = append(nextIDs, id)
			}
		}
	}

	if len(nextIDs) > 0 {
		keptTokens = append(keptTokens, "vfio-pci.ids="+strings.Join(nextIDs, ","))
	}
	return strings.Join(keptTokens, " "), nextIDs
}

func buildModprobeVFIOConf(ids []string) string {
	var b strings.Builder
	b.WriteString("# Managed by IOMux\n")
	b.WriteString("options vfio-pci ids=")
	b.WriteString(strings.Join(ids, ","))
	b.WriteString("\n")
	b.WriteString("softdep nvidia pre: vfio-pci\n")
	b.WriteString("softdep nvidia_modeset pre: vfio-pci\n")
	b.WriteString("softdep nvidia_drm pre: vfio-pci\n")
	b.WriteString("softdep nouveau pre: vfio-pci\n")
	b.WriteString("softdep amdgpu pre: vfio-pci\n")
	b.WriteString("softdep radeon pre: vfio-pci\n")
	b.WriteString("softdep i915 pre: vfio-pci\n")
	b.WriteString("softdep xe pre: vfio-pci\n")
	b.WriteString("softdep snd_hda_intel pre: vfio-pci\n")
	b.WriteString("softdep xhci_pci pre: vfio-pci\n")
	b.WriteString("softdep i2c_nvidia_gpu pre: vfio-pci\n")
	return b.String()
}

func resolveInitramfsPlan(bootManager string, enableVFIO bool) (dropinPath, dropinContent, cmd string, args []string) {
	mkinitContent := ""
	if enableVFIO {
		mkinitContent = "# Managed by IOMux\nMODULES=(vfio_pci vfio vfio_iommu_type1 ${MODULES[@]})\n"
	}
	if bootManager == "Limine" {
		if bin, ok := trustedBin("limine-mkinitcpio"); ok {
			return "/etc/mkinitcpio.conf.d/99-iomux-vfio.conf", mkinitContent, bin, nil
		}
	}
	if fileReadable("/etc/mkinitcpio.conf") {
		if bin, ok := trustedBin("mkinitcpio"); ok {
			return "/etc/mkinitcpio.conf.d/99-iomux-vfio.conf", mkinitContent, bin, []string{"-P"}
		}
	}
	if bin, ok := trustedBin("dracut"); ok {
		dracutContent := ""
		if enableVFIO {
			dracutContent = "# Managed by IOMux\nforce_drivers+=\" vfio vfio_iommu_type1 vfio_pci \"\n"
		}
		return "/etc/dracut.conf.d/99-iomux-vfio.conf", dracutContent, bin, []string{"--regenerate-all", "--force"}
	}
	if bin, ok := trustedBin("update-initramfs"); ok {
		return "", "", bin, []string{"-u", "-k", "all"}
	}
	return "", "", "", nil
}

func writeStagedTempFile(pattern, content string) (string, error) {
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", fmt.Errorf("create staged config: %w", err)
	}
	path := tmp.Name()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write staged config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("sync staged config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close staged config: %w", err)
	}
	return path, nil
}

func commitBootModprobeInitramfs(
	ctx context.Context,
	stagedBoot, targetBoot, backupPath string,
	stagedModprobe, stagedInitDropin, targetInitDropin string,
	initCmd string, initArgs []string,
	regenCmd string, regenArgs []string,
) error {
	// Static shell script receiving ONLY positional parameters (no interpolation).
	// $1..$8 = paths, $9 = initCmd, $10 = initArgCount, then initArgs..., then regenCmd, then regenArgs...
	const applyScript = `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
unset ENV BASH_ENV IFS
STAGED_BOOT="$1"
TARGET_BOOT="$2"
BACKUP_BOOT="$3"
STAGED_MOD="$4"
TARGET_MOD="$5"
STAGED_INIT="$6"
TARGET_INIT="$7"
INIT_CMD="$8"
INIT_ARGC="$9"
shift 9

if [ -f "$TARGET_BOOT" ]; then
    cp -p "$TARGET_BOOT" "$BACKUP_BOOT"
    install -m 0600 -o root -g root "$STAGED_BOOT" "$TARGET_BOOT"
    chmod --reference="$BACKUP_BOOT" "$TARGET_BOOT"
else
    install -m 0644 -o root -g root "$STAGED_BOOT" "$TARGET_BOOT"
fi

if [ -n "$STAGED_MOD" ]; then
    mkdir -p /etc/modprobe.d
    install -m 0644 -o root -g root "$STAGED_MOD" "$TARGET_MOD"
else
    rm -f "$TARGET_MOD"
fi

if [ -n "$TARGET_INIT" ]; then
    if [ -n "$STAGED_INIT" ]; then
        mkdir -p "$(dirname "$TARGET_INIT")"
        install -m 0644 -o root -g root "$STAGED_INIT" "$TARGET_INIT"
    else
        rm -f "$TARGET_INIT"
    fi
fi

if [ -n "$INIT_CMD" ]; then
    case "$INIT_ARGC" in
        0) "$INIT_CMD" ;;
        1) "$INIT_CMD" "$1"; shift 1 ;;
        2) "$INIT_CMD" "$1" "$2"; shift 2 ;;
        3) "$INIT_CMD" "$1" "$2" "$3"; shift 3 ;;
    esac
else
    if [ "$INIT_ARGC" -gt 0 ] 2>/dev/null; then
        shift "$INIT_ARGC"
    fi
fi

if [ "$#" -gt 0 ]; then
    REGEN="$1"
    shift 1
    if [ -n "$REGEN" ]; then
        "$REGEN" "$@"
    fi
fi
`
	args := []string{
		"/bin/sh", "-c", applyScript, "iomux-vfio-boot",
		stagedBoot, targetBoot, backupPath,
		stagedModprobe, modprobeVFIOPath,
		stagedInitDropin, targetInitDropin,
		initCmd, fmt.Sprintf("%d", len(initArgs)),
	}
	args = append(args, initArgs...)
	if regenCmd != "" {
		args = append(args, regenCmd)
		args = append(args, regenArgs...)
	}

	tctx, cancel := context.WithTimeout(ctx, 180*time.Second)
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

// SwitchGPUDriverLive (reserved for future BETA) dynamically switches a GPU
// between its native Linux host driver and vfio-pci at runtime via pkexec.
// Before unbinding, it checks whether any Wayland compositor or user process
// holds open file descriptors to the GPU's DRM or NVIDIA device nodes so it
// aborts cleanly instead of deadlocking KWin/Wayland.
func SwitchGPUDriverLive(ctx context.Context, gpuBDF string, toVFIO bool) (string, error) {
	bdfs, err := SlotBDFs(gpuBDF)
	if err != nil {
		return "", err
	}

	mode := "host"
	if toVFIO {
		mode = "vfio"
	}

	// Static shell script receiving ONLY validated positional arguments:
	// $1 = "vfio" | "host", $2.. = strictly validated PCI BDFs.
	const switchScript = `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
unset ENV BASH_ENV IFS
MODE="$1"
shift
PRIMARY_BDF="$1"

if [ "$MODE" = "vfio" ]; then
    # 1. Ask Wayland compositors (KWin/Mutter/wlroots) to release DRM nodes cleanly
    if [ -d "/sys/bus/pci/devices/$PRIMARY_BDF/drm" ]; then
        for N in /sys/bus/pci/devices/"$PRIMARY_BDF"/drm/card* /sys/bus/pci/devices/"$PRIMARY_BDF"/drm/renderD*; do
            [ -e "$N/uevent" ] && printf 'remove' > "$N/uevent" 2>/dev/null || true
        done
        sleep 0.5
    fi

    # 2. Pre-flight check: abort cleanly if any process still holds DRM or NVIDIA device nodes open
    #    (unbinding nvidia_drm while KWin or a browser holds /dev/dri/cardX deadlocks the desktop).
    HOLDERS=""
    CHECK_NODES=""
    if [ -d "/sys/bus/pci/devices/$PRIMARY_BDF/drm" ]; then
        for N in /sys/bus/pci/devices/"$PRIMARY_BDF"/drm/card* /sys/bus/pci/devices/"$PRIMARY_BDF"/drm/renderD*; do
            BN="$(basename "$N")"
            [ -e "/dev/dri/$BN" ] && CHECK_NODES="$CHECK_NODES /dev/dri/$BN"
        done
    fi
    if [ -L "/sys/bus/pci/devices/$PRIMARY_BDF/driver" ]; then
        CURDRV="$(basename "$(readlink "/sys/bus/pci/devices/$PRIMARY_BDF/driver")")"
        if [ "$CURDRV" = "nvidia" ]; then
            for NV in /dev/nvidia[0-9]* /dev/nvidia-modeset /dev/nvidia-uvm; do
                [ -e "$NV" ] && CHECK_NODES="$CHECK_NODES $NV"
            done
        fi
    fi

    if [ -n "$CHECK_NODES" ]; then
        for P in /proc/[0-9]*; do
            PID="$(basename "$P")"
            [ "$PID" = "$$" ] && continue
            for FD in "$P"/fd/*; do
                TARGET="$(readlink "$FD" 2>/dev/null || true)"
                for NODE in $CHECK_NODES; do
                    if [ "$TARGET" = "$NODE" ]; then
                        COMM="$(tr -cd 'A-Za-z0-9._-' < "$P/comm" 2>/dev/null || echo "pid-$PID")"
                        [ -z "$COMM" ] && COMM="pid-$PID"
                        case " $HOLDERS " in
                            *" $COMM "*) ;;
                            *) HOLDERS="$HOLDERS $COMM" ;;
                        esac
                    fi
                done
            done
        done
    fi

    if [ -n "$HOLDERS" ]; then
        echo "IOMUX_BUSY:$HOLDERS" >&2
        exit 42
    fi

    modprobe vfio_pci
fi

for BDF in "$@"; do
    DEV="/sys/bus/pci/devices/$BDF"
    [ -d "$DEV" ] || continue
    if [ "$MODE" = "vfio" ]; then
        echo "vfio-pci" > "$DEV/driver_override"
        if [ -L "$DEV/driver" ]; then
            CUR="$(basename "$(readlink "$DEV/driver")")"
            if [ "$CUR" != "vfio-pci" ]; then
                echo "$BDF" > "$DEV/driver/unbind"
            fi
        fi
        echo "$BDF" > /sys/bus/pci/drivers_probe
    else
        echo "" > "$DEV/driver_override"
        if [ -L "$DEV/driver" ]; then
            echo "$BDF" > "$DEV/driver/unbind"
        fi
        echo "$BDF" > /sys/bus/pci/drivers_probe
    fi
done
`
	args := []string{"/bin/sh", "-c", switchScript, "iomux-switch-gpu", mode}
	args = append(args, bdfs...)

	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.CommandContext(tctx, args[0], args[1:]...)
	} else {
		pkexecBin, ok := trustedBin("pkexec")
		if !ok {
			return "", fmt.Errorf("pkexec not found; install polkit or run IOMux as root")
		}
		cmd = exec.CommandContext(tctx, pkexecBin, args...)
	}

	cmd.Env = sanitizedPrivEnv()

	stderr := &boundedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if exitErr.ExitCode() == 126 || exitErr.ExitCode() == 127 {
				return "", ErrAuthCancelled
			}
			msg := cleanStderr(stderr.buf.Bytes())
			if exitErr.ExitCode() == 42 || strings.Contains(msg, "IOMUX_BUSY:") {
				holders := strings.TrimSpace(strings.TrimPrefix(msg, "IOMUX_BUSY:"))
				return "", fmt.Errorf("aborted hot unbind to prevent freeze: GPU %s is held open by %s (close those apps or isolate via vfio-pci.ids at boot)", gpuBDF, holders)
			}
		}
		msg := cleanStderr(stderr.buf.Bytes())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}

	if toVFIO {
		return fmt.Sprintf("Switched %s (%d PCI function(s)) to vfio_pci", gpuBDF, len(bdfs)), nil
	}
	return fmt.Sprintf("Restored %s (%d PCI function(s)) to host driver", gpuBDF, len(bdfs)), nil
}
