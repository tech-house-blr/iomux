//go:build windows

package ui

import (
	"unsafe"

	"gioui.org/app"
	"golang.org/x/sys/windows"
)

var (
	dwmapi               = windows.NewLazySystemDLL("dwmapi.dll")
	procDwmSetWindowAttr = dwmapi.NewProc("DwmSetWindowAttribute")
)

const (
	dwmwaUseImmersiveDarkModeBefore20H1 = 19
	dwmwaUseImmersiveDarkMode           = 20
	dwmwaBorderColor                    = 34
	dwmwaCaptionColor                   = 35
	dwmwaTextColor                      = 36
)

// applyNativeDarkChrome sets the Windows 10/11 titlebar to pure black (#0A0A0A)
// so window chrome matches our neutral black canvas seamlessly.
func applyNativeDarkChrome(e app.ViewEvent) {
	w32, ok := e.(app.Win32ViewEvent)
	if !ok || w32.HWND == 0 {
		return
	}
	hwnd := w32.HWND

	darkMode := uint32(1)
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&darkMode)), unsafe.Sizeof(darkMode))
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaUseImmersiveDarkModeBefore20H1, uintptr(unsafe.Pointer(&darkMode)), unsafe.Sizeof(darkMode))

	// COLORREF is 0x00BBGGRR: pure neutral black (#0A0A0A), neutral border (#262626), white text (#FAFAFA)
	captionColor := uint32(0x000A0A0A)
	borderColor := uint32(0x00262626)
	textColor := uint32(0x00FAFAFA)
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaCaptionColor, uintptr(unsafe.Pointer(&captionColor)), unsafe.Sizeof(captionColor))
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaBorderColor, uintptr(unsafe.Pointer(&borderColor)), unsafe.Sizeof(borderColor))
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaTextColor, uintptr(unsafe.Pointer(&textColor)), unsafe.Sizeof(textColor))
}
