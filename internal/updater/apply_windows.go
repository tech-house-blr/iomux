//go:build windows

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

// Apply downloads, verifies, and swaps the running Windows binary using
// rename-aside without restarting yet. Call Restart(exePath) when the user
// confirms they want to restart.
func Apply(ctx context.Context, res CheckResult) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate running binary: %w", err)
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
	_ = os.Remove(backupPath)

	pPath, err := pendingPath()
	if err != nil {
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
		return "", fmt.Errorf("save pending update state: %w", err)
	}

	if err := os.Rename(exe, backupPath); err != nil {
		_ = os.Remove(pPath)
		return "", fmt.Errorf("move current binary aside: %w", err)
	}
	if err := renameWithRetry(stagedPath, exe, 5, 120*time.Millisecond); err != nil {
		_ = os.Rename(backupPath, exe)
		_ = os.Remove(pPath)
		return "", fmt.Errorf("install updated binary: %w", err)
	}
	cleanupStaged = false

	return exe, nil
}

// Restart launches the updated binary at exePath, rolling back if launch fails.
func Restart(exePath string) error {
	if err := relaunchBinary(exePath); err != nil {
		backupPath := exePath + ".prev"
		_ = os.Remove(exePath)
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

func relaunchBinary(exe string) error {
	cmd := exec.Command(exe)
	return cmd.Start()
}

func configureHiddenCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func renameWithRetry(oldPath, newPath string, attempts int, delay time.Duration) error {
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := os.Rename(oldPath, newPath); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(delay)
	}
	return lastErr
}
