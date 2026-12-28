//go:build linux

package updater

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/tech-house-blr/iomux/internal/version"
)

// Apply downloads, verifies, and atomically replaces the running Linux binary,
// saving a backup and pending-verification manifest without restarting yet.
// Call Restart(exePath) when the user confirms they want to restart.
func Apply(ctx context.Context, res CheckResult) (string, error) {
	if os.Geteuid() == 0 {
		return "", fmt.Errorf("run IOMux as your regular user (not root) to perform OTA self updates")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate running binary: %w", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	if st, err := os.Lstat(exe); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return "", fmt.Errorf("cannot safely update non-regular executable: %s", exe)
	}

	dir := filepath.Dir(exe)
	stagedPath, actualSHA, err := DownloadAndVerify(ctx, dir, res)
	if err != nil {
		return "", err
	}
	cleanupStaged := true
	defer func() {
		if cleanupStaged {
			_ = os.Remove(stagedPath)
		}
	}()

	backupPath := exe + ".prev"
	if err := copyFileAtomic(exe, backupPath, 0o700); err != nil {
		return "", fmt.Errorf("backup current binary: %w", err)
	}

	pPath, err := pendingPath()
	if err != nil {
		_ = os.Remove(backupPath)
		return "", err
	}
	pending := PendingUpdate{
		ExpectedVersion: res.LatestVersion,
		ExpectedSHA256:  actualSHA,
		PreviousVersion: version.Current(),
		TargetPath:      exe,
		BackupPath:      backupPath,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
	}
	if err := savePendingUpdateAt(pPath, pending); err != nil {
		_ = os.Remove(backupPath)
		return "", fmt.Errorf("save pending update state: %w", err)
	}

	// Atomic POSIX rename replaces the binary cleanly even while running.
	if err := os.Rename(stagedPath, exe); err != nil {
		_ = os.Remove(pPath)
		_ = os.Remove(backupPath)
		return "", fmt.Errorf("replace binary: %w", err)
	}
	cleanupStaged = false

	// If the user also installed IOMux into ~/.local/iomux/bin/iomux-gui via Settings
	// and ran this update from a different copy, keep the installed App Menu binary in sync.
	syncInstalledAppMenuBinary(exe)

	return exe, nil
}

// Restart spawns the updated binary at exePath, rolling back if launch fails.
func Restart(exePath string) error {
	if err := relaunchBinary(exePath); err != nil {
		backupPath := exePath + ".prev"
		_ = os.Rename(backupPath, exePath)
		if pPath, perr := pendingPath(); perr == nil {
			_ = os.Remove(pPath)
		}
		return fmt.Errorf("relaunch updated binary (rolled back): %w", err)
	}
	return nil
}

// ApplyAndRestart installs the update and immediately launches the new binary.
func ApplyAndRestart(ctx context.Context, res CheckResult) error {
	exe, err := Apply(ctx, res)
	if err != nil {
		return err
	}
	return Restart(exe)
}

func syncInstalledAppMenuBinary(updatedExe string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	installed := filepath.Join(filepath.Clean(home), ".local", "iomux", "bin", "iomux-gui")
	instInfo, err := os.Lstat(installed)
	if err != nil || instInfo.Mode()&os.ModeSymlink != 0 || !instInfo.Mode().IsRegular() {
		return
	}
	exeInfo, err := os.Stat(updatedExe)
	if err != nil || os.SameFile(instInfo, exeInfo) {
		return
	}
	_ = copyFileAtomic(updatedExe, installed, 0o700)
}

func relaunchBinary(exe string) error {
	cmd := exec.Command(exe)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func configureHiddenCmd(_ *exec.Cmd) {}
