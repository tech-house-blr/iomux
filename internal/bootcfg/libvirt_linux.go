//go:build linux

package bootcfg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ValidateLibvirtURI allowlists strictly local QEMU Libvirt connection URIs.
func ValidateLibvirtURI(uri string) (string, error) {
	u := strings.TrimSpace(uri)
	if u == "" {
		return "qemu:///system", nil
	}
	switch u {
	case "qemu:///system", "qemu:///session":
		return u, nil
	default:
		return "", fmt.Errorf("unsupported Libvirt connection URI: %q", uri)
	}
}

// ValidateVMName strictly validates a Libvirt domain name against path traversal,
// leading dashes, and control characters.
func ValidateVMName(name string) (string, error) {
	if name == "" || len(name) > 128 {
		return "", fmt.Errorf("invalid VM name")
	}
	if strings.HasPrefix(name, "-") || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("unsafe VM name: %q", name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7F {
			return "", fmt.Errorf("unsafe VM name: %q", name)
		}
	}
	return name, nil
}

// verifySlotBoundToVFIO ensures every PCI function on the GPU's slot (e.g.
// 0000:01:00.0 + 0000:01:00.1 Audio) is currently bound to vfio-pci.
func verifySlotBoundToVFIO(bdfs []string) error {
	groups, err := os.ReadDir("/sys/kernel/iommu_groups")
	if err != nil || len(groups) == 0 {
		return fmt.Errorf("IOMMU is not active on this host; enable IOMMU in the IOMMU tab and reboot first")
	}
	for _, bdf := range bdfs {
		drvLink := filepath.Join("/sys/bus/pci/devices", bdf, "driver")
		target, err := os.Readlink(drvLink)
		if err != nil {
			return fmt.Errorf("PCI device %s has no driver bound (must be bound to vfio_pci first)", bdf)
		}
		drv := filepath.Base(target)
		if drv != "vfio-pci" && drv != "vfio_pci" {
			return fmt.Errorf("PCI device %s is bound to %s instead of vfio_pci (bind this GPU to VFIO in Overview and reboot first)", bdf, drv)
		}
	}
	return nil
}

// buildHostdevXML builds a Libvirt PCI <hostdev> XML snippet for a validated BDF.
func buildHostdevXML(bdf string) (string, error) {
	norm, err := ValidatePCIBDF(bdf)
	if err != nil {
		return "", err
	}
	// Format: dddd:bb:ss.f (guaranteed by pciBDFRe)
	dom := norm[0:4]
	bus := norm[5:7]
	slot := norm[8:10]
	fn := norm[11:12]
	return fmt.Sprintf(
		"<hostdev mode='subsystem' type='pci' managed='yes'>\n  <source>\n    <address domain='0x%s' bus='0x%s' slot='0x%s' function='0x%s'/>\n  </source>\n</hostdev>\n",
		dom, bus, slot, fn,
	), nil
}

// AttachPCIGPUToVM attaches a VFIO-bound GPU (and all sibling functions on its
// PCIe slot, such as HDMI Audio) to a Libvirt / Virt Manager VM's persistent XML.
func AttachPCIGPUToVM(ctx context.Context, uri, vmName, gpuBDF string) (string, error) {
	safeURI, err := ValidateLibvirtURI(uri)
	if err != nil {
		return "", err
	}
	safeVM, err := ValidateVMName(vmName)
	if err != nil {
		return "", err
	}
	bdfs, err := SlotBDFs(gpuBDF)
	if err != nil {
		return "", err
	}
	if err := verifySlotBoundToVFIO(bdfs); err != nil {
		return "", err
	}

	virshBin, ok := trustedBin("virsh")
	if !ok {
		return "", fmt.Errorf("virsh not found; install libvirt / virt-manager")
	}

	return applyVirshSlotOp(ctx, virshBin, safeURI, "attach-device", safeVM, gpuBDF, bdfs, false)
}

// DetachPCIGPUFromVM detaches a GPU (and all sibling functions on its PCIe slot)
// from a Libvirt / Virt Manager VM. When vmRunning is true, it attempts a live
// PCIe hot-unplug (--live --config) first so the VM does not need a restart,
// falling back to --config only if the guest refuses live removal.
func DetachPCIGPUFromVM(ctx context.Context, uri, vmName, gpuBDF string, vmRunning bool) (string, error) {
	safeURI, err := ValidateLibvirtURI(uri)
	if err != nil {
		return "", err
	}
	safeVM, err := ValidateVMName(vmName)
	if err != nil {
		return "", err
	}
	bdfs, err := SlotBDFs(gpuBDF)
	if err != nil {
		return "", err
	}

	virshBin, ok := trustedBin("virsh")
	if !ok {
		return "", fmt.Errorf("virsh not found; install libvirt / virt-manager")
	}

	if vmRunning {
		msg, err := applyVirshSlotOp(ctx, virshBin, safeURI, "detach-device", safeVM, gpuBDF, bdfs, true)
		if err == nil || errors.Is(err, ErrAuthCancelled) {
			return msg, err
		}
		// Guest refused hot-unplug or slot lacks hotplug support: fall back to persistent --config
		cfgMsg, cfgErr := applyVirshSlotOp(ctx, virshBin, safeURI, "detach-device", safeVM, gpuBDF, bdfs, false)
		if cfgErr != nil {
			return "", cfgErr
		}
		return cfgMsg + " Guest did not release live; shut down the VM to finish releasing the GPU.", nil
	}

	return applyVirshSlotOp(ctx, virshBin, safeURI, "detach-device", safeVM, gpuBDF, bdfs, false)
}

func applyVirshSlotOp(ctx context.Context, virshBin, uri, op, vmName, gpuBDF string, bdfs []string, live bool) (string, error) {
	// Stage all <hostdev> XML snippets with 0600 permissions before invoking virsh.
	xmlPaths := make([]string, 0, len(bdfs))
	defer func() {
		for _, p := range xmlPaths {
			_ = os.Remove(p)
		}
	}()
	for _, bdf := range bdfs {
		xmlStr, err := buildHostdevXML(bdf)
		if err != nil {
			return "", err
		}
		p, err := writeStagedTempFile("iomux-hostdev-*.xml", xmlStr)
		if err != nil {
			return "", err
		}
		xmlPaths = append(xmlPaths, p)
	}

	isIgnorable := func(msg string) bool {
		low := strings.ToLower(msg)
		if op == "attach-device" {
			return strings.Contains(low, "already in the domain")
		}
		return strings.Contains(low, "not found") || strings.Contains(low, "no matching")
	}

	isPermErr := func(msg string) bool {
		low := strings.ToLower(msg)
		return strings.Contains(low, "permission denied") ||
			strings.Contains(low, "authentication") ||
			strings.Contains(low, "polkit") ||
			strings.Contains(low, "read-only") ||
			strings.Contains(low, "not authorized")
	}

	// 1. Try direct virsh (works password-free for qemu:///session or users in the libvirt group).
	needElevation := false
	applied := 0
	for i, xmlPath := range xmlPaths {
		err := runSingleVirsh(ctx, virshBin, uri, op, vmName, xmlPath, live)
		if err != nil {
			if isIgnorable(err.Error()) {
				continue
			}
			if i == 0 && uri == "qemu:///system" && os.Geteuid() != 0 && isPermErr(err.Error()) {
				needElevation = true
				break
			}
			return "", fmt.Errorf("%s %s (%s): %w", op, bdfs[i], vmName, err)
		}
		applied++
	}

	// 2. If qemu:///system requires elevation, apply all slot XMLs in a single pkexec prompt.
	if needElevation {
		if err := runBatchVirshPkexec(ctx, virshBin, uri, op, vmName, xmlPaths, live); err != nil {
			return "", err
		}
		applied = len(xmlPaths)
	}

	if op == "attach-device" {
		if applied == 0 {
			return fmt.Sprintf("GPU %s (%d PCI function(s)) is already attached to %s.", gpuBDF, len(bdfs), vmName), nil
		}
		return fmt.Sprintf("Attached %s (%d PCI function(s)) to %s.", gpuBDF, len(bdfs), vmName), nil
	}
	if applied == 0 {
		return fmt.Sprintf("GPU %s was not attached to %s.", gpuBDF, vmName), nil
	}
	if live {
		return fmt.Sprintf("Detached %s (%d PCI function(s)) live from %s.", gpuBDF, applied, vmName), nil
	}
	return fmt.Sprintf("Detached %s (%d PCI function(s)) from %s.", gpuBDF, applied, vmName), nil
}

func runSingleVirsh(ctx context.Context, virshBin, uri, op, vmName, xmlPath string, live bool) error {
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	virshArgs := []string{"-c", uri, op, "--domain", vmName, "--file", xmlPath, "--config"}
	if live {
		virshArgs = append(virshArgs, "--live")
	}
	cmd := exec.CommandContext(tctx, virshBin, virshArgs...)
	cmd.Env = sanitizedPrivEnv()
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

func runBatchVirshPkexec(ctx context.Context, virshBin, uri, op, vmName string, xmlPaths []string, live bool) error {
	pkexecBin, ok := trustedBin("pkexec")
	if !ok {
		return fmt.Errorf("pkexec not found; add your user to the libvirt group or install polkit")
	}

	// Static shell script receiving ONLY validated positional parameters.
	const batchScript = `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
unset ENV BASH_ENV IFS
VIRSH="$1"
URI="$2"
OP="$3"
VM="$4"
LIVE="$5"
shift 5

for XML in "$@"; do
    if [ "$LIVE" = "1" ]; then
        OUT="$("$VIRSH" -c "$URI" "$OP" --domain "$VM" --file "$XML" --config --live 2>&1)" || {
            case "$OUT" in
                *"already in the domain"*|*"not found"*|*"no matching"*) ;;
                *) echo "$OUT" >&2; exit 1 ;;
            esac
        }
    else
        OUT="$("$VIRSH" -c "$URI" "$OP" --domain "$VM" --file "$XML" --config 2>&1)" || {
            case "$OUT" in
                *"already in the domain"*|*"not found"*|*"no matching"*) ;;
                *) echo "$OUT" >&2; exit 1 ;;
            esac
        }
    fi
done
`
	liveFlag := "0"
	if live {
		liveFlag = "1"
	}
	args := []string{"/bin/sh", "-c", batchScript, "iomux-virsh-pci", virshBin, uri, op, vmName, liveFlag}
	args = append(args, xmlPaths...)

	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tctx, pkexecBin, args...)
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
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return nil
}
