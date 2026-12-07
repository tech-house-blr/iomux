package model

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// WriteSnapshotJSON marshals r as indented JSON and writes it atomically with
// 0600 (owner-only) permissions while refusing to follow or overwrite symlinks
// or non-regular files (mitigating CWE-59 and CWE-276 when run elevated).
func WriteSnapshotJSON(targetPath string, r *SystemReport) error {
	if r == nil {
		return fmt.Errorf("nil report")
	}
	cleaned := filepath.Clean(targetPath)
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return fmt.Errorf("invalid output path %q", targetPath)
	}

	// Refuse to clobber symlinks, directories, FIFOs, or device nodes
	if st, err := os.Lstat(cleaned); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink: %s", cleaned)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file: %s", cleaned)
		}
	}

	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(cleaned)
	tmp, err := os.CreateTemp(dir, ".iomux-tmp-*.json")
	if err != nil {
		return fmt.Errorf("create temp snapshot: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write snapshot: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close snapshot: %w", err)
	}

	// Re-check destination immediately prior to atomic rename
	if st, err := os.Lstat(cleaned); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink: %s", cleaned)
	}
	if err := os.Rename(tmpName, cleaned); err != nil {
		return fmt.Errorf("commit snapshot: %w", err)
	}
	cleanup = false
	return nil
}
