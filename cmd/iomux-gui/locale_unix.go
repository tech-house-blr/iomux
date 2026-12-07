//go:build linux || freebsd || openbsd || netbsd

package main

import (
	"os"
	"strings"
)

// Gio's Wayland/X11 backend builds an xkbcommon Compose table from the first
// non-empty of LC_ALL, LC_CTYPE, LANG and aborts window creation if no Compose
// file exists for it. Legacy, codeset-less locales such as "en_IN" map to
// ISO-8859 Compose files that most modern distros no longer ship, so the GUI
// would exit before drawing anything. Normalise the effective locale to its
// UTF-8 variant and strictly reject path separators or malformed tokens.
func init() {
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		val := os.Getenv(key)
		if val == "" {
			continue
		}
		if fixed, changed := utf8Locale(val); changed {
			os.Setenv(key, fixed)
		}
		return
	}
}

func utf8Locale(loc string) (string, bool) {
	if !isSafeLocaleString(loc) {
		return "C.UTF-8", true
	}
	lower := strings.ToLower(loc)
	if strings.Contains(lower, "utf-8") || strings.Contains(lower, "utf8") {
		return loc, false
	}
	base := loc
	if i := strings.IndexAny(base, ".@"); i >= 0 {
		base = base[:i]
	}
	if base == "" || base == "C" || base == "POSIX" || !isAlphaNumUnderscore(base) {
		return "C.UTF-8", true
	}
	return base + ".UTF-8", true
}

func isSafeLocaleString(s string) bool {
	if len(s) == 0 || len(s) > 64 || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '@' || c == '+'
		if !ok {
			return false
		}
	}
	return true
}

func isAlphaNumUnderscore(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
