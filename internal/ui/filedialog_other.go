//go:build !linux && !windows

package ui

import (
	"errors"
	"os"
	"path/filepath"
)

var errDialogCancelled = errors.New("save dialog cancelled")

func chooseSaveJSONPath(defaultFilename string) (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, defaultFilename), nil
	}
	return defaultFilename, nil
}
