//go:build windows

package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errDialogCancelled = errors.New("save dialog cancelled")

var (
	// Use NewLazySystemDLL to force LOAD_LIBRARY_SEARCH_SYSTEM32 and prevent DLL hijacking.
	comdlg32         = windows.NewLazySystemDLL("comdlg32.dll")
	procGetSaveFileW = comdlg32.NewProc("GetSaveFileNameW")
)

const (
	ofnOverwritePrompt = 0x00000002
	ofnNoChangeDir     = 0x00000008
	ofnPathMustExist   = 0x00000800
	ofnExplorer        = 0x00080000
)

type openFileNameW struct {
	lStructSize       uint32
	hwndOwner         uintptr
	hInstance         uintptr
	lpstrFilter       *uint16
	lpstrCustomFilter *uint16
	nMaxCustFilter    uint32
	nFilterIndex      uint32
	lpstrFile         *uint16
	nMaxFile          uint32
	lpstrFileTitle    *uint16
	nMaxFileTitle     uint32
	lpstrInitialDir   *uint16
	lpstrTitle        *uint16
	flags             uint32
	nFileOffset       uint16
	nFileExtension    uint16
	lpstrDefExt       *uint16
	lCustData         uintptr
	lpfnHook          uintptr
	lpTemplateName    *uint16
	pvReserved        uintptr
	dwReserved        uint32
	flagsEx           uint32
}

func chooseSaveJSONPath(defaultFilename string) (string, error) {
	fileBuf := make([]uint16, 1024)
	nameUTF16, _ := syscall.UTF16FromString(defaultFilename)
	copy(fileBuf, nameUTF16)

	// Double-NUL terminated filter pairs
	filter := append([]uint16{}, utf16NoNul("JSON Report (*.json)")...)
	filter = append(filter, 0)
	filter = append(filter, utf16NoNul("*.json")...)
	filter = append(filter, 0)
	filter = append(filter, utf16NoNul("All Files (*.*)")...)
	filter = append(filter, 0)
	filter = append(filter, utf16NoNul("*.*")...)
	filter = append(filter, 0, 0)

	title, _ := syscall.UTF16PtrFromString("Save IOMux Report")
	defExt, _ := syscall.UTF16PtrFromString("json")

	var initDirPtr *uint16
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		initDirPtr, _ = syscall.UTF16PtrFromString(filepath.Clean(home))
	}

	ofn := openFileNameW{
		lStructSize:     uint32(unsafe.Sizeof(openFileNameW{})),
		lpstrFilter:     &filter[0],
		nFilterIndex:    1,
		lpstrFile:       &fileBuf[0],
		nMaxFile:        uint32(len(fileBuf)),
		lpstrInitialDir: initDirPtr,
		lpstrTitle:      title,
		flags:           ofnExplorer | ofnOverwritePrompt | ofnPathMustExist | ofnNoChangeDir,
		lpstrDefExt:     defExt,
	}

	ret, _, _ := procGetSaveFileW.Call(uintptr(unsafe.Pointer(&ofn)))
	if ret == 0 {
		return "", errDialogCancelled
	}

	chosen := strings.TrimSpace(syscall.UTF16ToString(fileBuf))
	if chosen == "" {
		return "", errDialogCancelled
	}
	if !strings.HasSuffix(strings.ToLower(chosen), ".json") {
		chosen += ".json"
	}
	return chosen, nil
}

func utf16NoNul(s string) []uint16 {
	u, _ := syscall.UTF16FromString(s)
	if len(u) > 0 && u[len(u)-1] == 0 {
		return u[:len(u)-1]
	}
	return u
}
