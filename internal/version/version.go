package version

import (
	"strconv"
	"strings"
)

// Version is the semantic version of this IOMux binary, injected at build time
// via -ldflags "-X github.com/tech-house-blr/iomux/internal/version.Version=vX.Y.Z".
var Version = "dev"

// Current returns the normalized build version string.
func Current() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return "dev"
	}
	return v
}

// ParseSemver parses a tag like "v1.2.3" or "1.2.3-rc1" into major, minor, patch,
// and an optional prerelease suffix (without leading '-').
func ParseSemver(raw string) (major, minor, patch int, prerelease string, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		prerelease = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, "", false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < 0 {
		return 0, 0, 0, "", false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil || min < 0 {
		return 0, 0, 0, "", false
	}
	pat := 0
	if len(parts) == 3 {
		p, err := strconv.Atoi(parts[2])
		if err != nil || p < 0 {
			return 0, 0, 0, "", false
		}
		pat = p
	}
	return maj, min, pat, prerelease, true
}

// Compare compares two semantic version strings (e.g. "v1.1.1" vs "v1.2.0").
// Returns -1 if a < b, 0 if equal, +1 if a > b.
// Follows SemVer 2.0.0 prerelease precedence: "v1.2.0-rc1" < "v1.2.0".
// If a is a non-semver build (e.g. "dev") and b is valid semver, returns -1.
func Compare(a, b string) int {
	aMaj, aMin, aPat, aPre, aOK := ParseSemver(a)
	bMaj, bMin, bPat, bPre, bOK := ParseSemver(b)
	switch {
	case !aOK && !bOK:
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	case !aOK:
		return -1
	case !bOK:
		return 1
	}
	if aMaj != bMaj {
		if aMaj < bMaj {
			return -1
		}
		return 1
	}
	if aMin != bMin {
		if aMin < bMin {
			return -1
		}
		return 1
	}
	if aPat != bPat {
		if aPat < bPat {
			return -1
		}
		return 1
	}
	switch {
	case aPre == "" && bPre == "":
		return 0
	case aPre == "":
		return 1 // release > prerelease
	case bPre == "":
		return -1 // prerelease < release
	default:
		return strings.Compare(aPre, bPre)
	}
}
