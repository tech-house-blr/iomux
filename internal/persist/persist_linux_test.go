//go:build linux

package persist

import (
	"bytes"
	"strings"
	"testing"
)

func TestQuoteDesktopExecEscapesPercentAndSpecials(t *testing.T) {
	got := quoteDesktopExec("/home/user%1/my app/iomux-gui\n")
	want := `"/home/user%%1/my app/iomux-gui"`
	if got != want {
		t.Fatalf("quoteDesktopExec = %q, want %q", got, want)
	}

	plain := quoteDesktopExec("/home/alice/.local/iomux/bin/iomux-gui")
	if plain != "/home/alice/.local/iomux/bin/iomux-gui" {
		t.Fatalf("plain path modified unexpectedly: %q", plain)
	}
}

func TestQuoteSystemdExecEscapesPercentAndQuotes(t *testing.T) {
	got := quoteSystemdExec(`/home/a%b/dir "x"/iomux-gui`)
	want := `"/home/a%%b/dir \"x\"/iomux-gui"`
	if got != want {
		t.Fatalf("quoteSystemdExec = %q, want %q", got, want)
	}
}

func TestBoundedBufferAndCleanStderr(t *testing.T) {
	b := &boundedBuffer{max: 16}
	n, err := b.Write(bytes.Repeat([]byte("a"), 64))
	if err != nil || n != 64 {
		t.Fatalf("Write returned (%d, %v), want (64, nil)", n, err)
	}
	if b.buf.Len() != 16 {
		t.Fatalf("buffer len = %d, want 16", b.buf.Len())
	}

	cleaned := cleanStderr([]byte("err:\x1b[31mboom\n\tline2\x00"))
	if strings.ContainsAny(cleaned, "\n\r\t\x00\x1b") {
		t.Fatalf("cleanStderr left control chars: %q", cleaned)
	}
	if cleaned != "err:[31mboom  line2" {
		t.Fatalf("cleanStderr = %q", cleaned)
	}
}

func TestSanitizedUserEnvStripsDangerousVars(t *testing.T) {
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("BASH_ENV", "/tmp/evil.sh")
	t.Setenv("IFS", ":")
	env := sanitizedUserEnv()
	for _, kv := range env {
		up := strings.ToUpper(kv)
		if strings.HasPrefix(up, "LD_PRELOAD=") || strings.HasPrefix(up, "BASH_ENV=") || strings.HasPrefix(up, "IFS=") {
			t.Fatalf("dangerous env var leaked: %q", kv)
		}
	}
}
