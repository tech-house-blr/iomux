//go:build linux

package ui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var errDialogCancelled = errors.New("save dialog cancelled")

func chooseSaveJSONPath(defaultFilename string) (string, error) {
	// Security guard: never launch an interactive GTK/Qt file browser as root (UID 0),
	// as desktop file choosers permit shell escapes and arbitrary root file browsing.
	if os.Geteuid() == 0 {
		wd, err := os.Getwd()
		if err != nil || wd == "" {
			return defaultFilename, nil
		}
		return filepath.Join(wd, defaultFilename), nil
	}

	startDir, err := os.UserHomeDir()
	if err != nil || startDir == "" {
		startDir, _ = os.Getwd()
	}
	initialPath := filepath.Join(startDir, defaultFilename)

	desktop := strings.ToUpper(os.Getenv("XDG_CURRENT_DESKTOP"))
	preferKDE := strings.Contains(desktop, "KDE") || strings.Contains(desktop, "PLASMA")

	type picker struct {
		bin  string
		args []string
	}

	kdialogPicker := picker{
		bin: "/usr/bin/kdialog",
		args: []string{
			"--title", "Save IOMux Report",
			"--getsavefilename", initialPath,
			"JSON Files (*.json)",
		},
	}
	zenityPicker := picker{
		bin: "/usr/bin/zenity",
		args: []string{
			"--file-selection",
			"--save",
			"--confirm-overwrite",
			"--title=Save IOMux Report",
			"--filename=" + initialPath,
			"--file-filter=JSON Files (*.json) | *.json",
		},
	}

	candidates := []picker{zenityPicker, kdialogPicker}
	if preferKDE {
		candidates = []picker{kdialogPicker, zenityPicker}
	}

	for _, c := range candidates {
		if !isTrustedRootOwnedBin(c.bin) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		cmd := exec.CommandContext(ctx, c.bin, c.args...)
		out, err := cmd.Output()
		cancel()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				return "", errDialogCancelled
			}
			continue
		}
		chosen := strings.TrimSpace(string(out))
		if chosen == "" {
			return "", errDialogCancelled
		}
		if !strings.HasSuffix(strings.ToLower(chosen), ".json") {
			chosen += ".json"
		}
		return chosen, nil
	}

	return initialPath, nil
}

func isTrustedRootOwnedBin(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 {
		return false
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		if sys.Uid != 0 && sys.Uid != 65534 {
			return false
		}
	}
	return true
}
