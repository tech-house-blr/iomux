package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectAssetsFlexible(t *testing.T) {
	// Standard IOMux release layout
	rel := Release{
		TagName: "v1.2.0",
		Assets: []Asset{
			{Name: "iomux-gui", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v1.2.0/iomux-gui"},
			{Name: "iomux-gui.exe", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v1.2.0/iomux-gui.exe"},
			{Name: "SHA256SUMS-v1.2.0.txt", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v1.2.0/SHA256SUMS-v1.2.0.txt"},
		},
	}
	lin, sum, err := SelectAssets(rel, "linux", "amd64")
	if err != nil || lin.Name != "iomux-gui" || sum == nil || sum.Name != "SHA256SUMS-v1.2.0.txt" {
		t.Fatalf("unexpected Linux asset selection: bin=%+v sum=%+v err=%v", lin, sum, err)
	}
	win, _, err := SelectAssets(rel, "windows", "amd64")
	if err != nil || win.Name != "iomux-gui.exe" {
		t.Fatalf("unexpected Windows asset selection: bin=%+v err=%v", win, err)
	}
	// Un-suffixed amd64 asset must NOT match arm64 hosts
	if _, _, err := SelectAssets(rel, "linux", "arm64"); err == nil {
		t.Fatalf("expected error for linux/arm64 when only un-suffixed amd64 binary exists")
	}

	// Renamed OS/arch layout should still resolve without breaking OTA
	renamed := Release{
		TagName: "v2.0.0",
		Assets: []Asset{
			{Name: "iomux-linux-amd64", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v2.0.0/iomux-linux-amd64"},
			{Name: "iomux-linux-arm64", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v2.0.0/iomux-linux-arm64"},
			{Name: "iomux-windows-amd64.exe", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v2.0.0/iomux-windows-amd64.exe"},
			{Name: "checksums.txt", DownloadURL: "https://github.com/tech-house-blr/iomux/releases/download/v2.0.0/checksums.txt"},
		},
	}
	lin2, sum2, err := SelectAssets(renamed, "linux", "amd64")
	if err != nil || lin2.Name != "iomux-linux-amd64" || sum2 == nil || sum2.Name != "checksums.txt" {
		t.Fatalf("expected flexible rename match: bin=%+v sum=%+v err=%v", lin2, sum2, err)
	}
	armBin, _, err := SelectAssets(renamed, "linux", "arm64")
	if err != nil || armBin.Name != "iomux-linux-arm64" {
		t.Fatalf("expected arm64 asset match: bin=%+v err=%v", armBin, err)
	}
}

func TestParseSHA256Sums(t *testing.T) {
	sums := "443af6f2e5993770f1030620a4b77093b903bfcce36dafe96f788369266d5aa0  iomux-gui\n" +
		"7bd70733944497f4b672799b5f01bff6815bcd4bd58ae49bf9b6f983093bdb7c *iomux-gui.exe\n"
	h, ok := ParseSHA256Sums(sums, "iomux-gui")
	if !ok || h != "443af6f2e5993770f1030620a4b77093b903bfcce36dafe96f788369266d5aa0" {
		t.Fatalf("unexpected Linux sum: ok=%v hash=%q", ok, h)
	}
	h2, ok2 := ParseSHA256Sums(sums, "iomux-gui.exe")
	if !ok2 || h2 != "7bd70733944497f4b672799b5f01bff6815bcd4bd58ae49bf9b6f983093bdb7c" {
		t.Fatalf("unexpected Windows sum: ok=%v hash=%q", ok2, h2)
	}
}

func TestIsAllowedDownloadURL(t *testing.T) {
	if !isAllowedDownloadURL("https://github.com/tech-house-blr/iomux/releases/download/v1.1.1/iomux-gui") {
		t.Fatalf("expected github.com HTTPS allowed")
	}
	if !isAllowedDownloadURL("https://objects.githubusercontent.com/github-production-release-asset/123") {
		t.Fatalf("expected objects.githubusercontent.com HTTPS allowed")
	}
	if isAllowedDownloadURL("http://github.com/tech-house-blr/iomux/releases/download/v1.1.1/iomux-gui") {
		t.Fatalf("expected plain HTTP rejected")
	}
	if isAllowedDownloadURL("https://evil.example.com/iomux-gui") {
		t.Fatalf("expected untrusted host rejected")
	}
}

func TestCheckDownloadAndVerifyEndToEnd(t *testing.T) {
	// Valid minimal 20-byte ELF header with e_machine = EM_X86_64 (0x3e, 0x00 at offset 18..19)
	fakeELF := make([]byte, 24)
	copy(fakeELF[0:4], []byte{0x7f, 'E', 'L', 'F'})
	fakeELF[18] = 0x3e
	fakeELF[19] = 0x00
	sumBytes := sha256.Sum256(fakeELF)
	goodHash := hex.EncodeToString(sumBytes[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/tech-house-blr/iomux/releases/latest":
			rel := Release{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/tech-house-blr/iomux/releases/tag/v1.2.0",
				Assets: []Asset{
					{Name: "iomux-gui", Size: int64(len(fakeELF)), Digest: "sha256:" + goodHash, DownloadURL: srv.URL + "/download/iomux-gui"},
					{Name: "SHA256SUMS-v1.2.0.txt", DownloadURL: srv.URL + "/download/SHA256SUMS-v1.2.0.txt"},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/download/SHA256SUMS-v1.2.0.txt":
			_, _ = w.Write([]byte(goodHash + "  iomux-gui\n"))
		case "/download/iomux-gui":
			_, _ = w.Write(fakeELF)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &GitHubReleaseSource{
		Owner:      "tech-house-blr",
		Repo:       "iomux",
		APIBaseURL: srv.URL,
		Client:     srv.Client(),
	}
	res, err := checkWithClient(context.Background(), src, "v1.1.1", "linux", "amd64", srv.Client(), true)
	if err != nil {
		t.Fatalf("checkWithClient failed: %v", err)
	}
	if !res.UpdateAvailable || res.LatestVersion != "v1.2.0" || res.ExpectedSHA256 != goodHash {
		t.Fatalf("unexpected CheckResult: %+v", res)
	}
	if res.DigestSource != "SHA256SUMS + GitHub Digest" {
		t.Fatalf("expected cross-checked digest source, got %q", res.DigestSource)
	}

	tmpDir := t.TempDir()
	staged, actual, err := downloadAndVerifyWithClient(context.Background(), tmpDir, res, "linux", "amd64", srv.Client(), true, false)
	if err != nil {
		t.Fatalf("downloadAndVerifyWithClient failed: %v", err)
	}
	if actual != goodHash {
		t.Fatalf("hash mismatch: got %q want %q", actual, goodHash)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}

	// Tampered expected hash must fail and clean up staged file
	badRes := res
	badRes.ExpectedSHA256 = strings.Repeat("0", 64)
	if _, _, err := downloadAndVerifyWithClient(context.Background(), tmpDir, badRes, "linux", "amd64", srv.Client(), true, false); err == nil {
		t.Fatalf("expected fingerprint mismatch error")
	}
}

func TestStartupVerifyAndAutoRollback(t *testing.T) {
	dir := t.TempDir()
	exePath := filepath.Join(dir, "iomux-gui")
	bakPath := filepath.Join(dir, "iomux-gui.prev")
	pendPath := filepath.Join(dir, "update-pending.json")
	notPath := filepath.Join(dir, "update-notice.json")

	// 1. Verified startup removes backup and pending state
	newBytes := []byte("new-binary-v1.2.0")
	oldBytes := []byte("old-binary-v1.1.1")
	_ = os.WriteFile(exePath, newBytes, 0o700)
	_ = os.WriteFile(bakPath, oldBytes, 0o700)
	newHash, _ := FileSHA256(exePath)

	_ = savePendingUpdateAt(pendPath, PendingUpdate{
		ExpectedVersion: "v1.2.0",
		ExpectedSHA256:  newHash,
		PreviousVersion: "v1.1.1",
		TargetPath:      exePath,
		BackupPath:      bakPath,
	})
	vr := verifyOrRollback(pendPath, notPath, exePath, "v1.2.0", false)
	if vr.Status != "verified" {
		t.Fatalf("expected verified status, got %+v", vr)
	}
	if _, err := os.Stat(bakPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup removed after verified startup")
	}

	// 2. Fingerprint mismatch triggers automatic rollback to previous binary
	_ = os.WriteFile(exePath, []byte("corrupted-binary"), 0o700)
	_ = os.WriteFile(bakPath, oldBytes, 0o700)
	_ = savePendingUpdateAt(pendPath, PendingUpdate{
		ExpectedVersion: "v1.2.0",
		ExpectedSHA256:  newHash,
		PreviousVersion: "v1.1.1",
		TargetPath:      exePath,
		BackupPath:      bakPath,
	})
	rr := verifyOrRollback(pendPath, notPath, exePath, "v1.2.0", false)
	if rr.Status != "rolled_back" {
		t.Fatalf("expected rolled_back status, got %+v", rr)
	}
	restored, err := os.ReadFile(exePath)
	if err != nil || string(restored) != string(oldBytes) {
		t.Fatalf("expected previous binary restored, got %q (err=%v)", string(restored), err)
	}

	// 3. Launching a different copy of IOMux does NOT trigger false rollback of TargetPath
	otherExe := filepath.Join(dir, "other-copy")
	_ = os.WriteFile(otherExe, []byte("other-copy-bytes"), 0o700)
	_ = os.WriteFile(exePath, newBytes, 0o700)
	_ = os.WriteFile(bakPath, oldBytes, 0o700)
	_ = savePendingUpdateAt(pendPath, PendingUpdate{
		ExpectedVersion: "v1.2.0",
		ExpectedSHA256:  newHash,
		PreviousVersion: "v1.1.1",
		TargetPath:      exePath,
		BackupPath:      bakPath,
	})
	otherRes := verifyOrRollback(pendPath, notPath, otherExe, "v1.1.1", false)
	if otherRes.Status != "" {
		t.Fatalf("expected unrelated binary path to ignore pending update, got %+v", otherRes)
	}
	if _, err := os.Stat(pendPath); err != nil {
		t.Fatalf("expected pending manifest preserved for TargetPath, got %v", err)
	}
	_ = os.Remove(pendPath)

	// 4. One-shot rollback notice is surfaced on the restored binary's startup and then cleared
	noticeData, _ := json.Marshal(StartupVerifyResult{Status: "rolled_back", Message: "Restored v1.1.1"})
	_ = writePrivateJSONAtomic(notPath, noticeData)
	nr := verifyOrRollback(pendPath, notPath, exePath, "v1.1.1", false)
	if nr.Status != "rolled_back" || nr.Message != "Restored v1.1.1" {
		t.Fatalf("expected one-shot rollback notice, got %+v", nr)
	}
	if _, err := os.Stat(notPath); !os.IsNotExist(err) {
		t.Fatalf("expected notice file removed after first read")
	}
}

func TestValidateSelfTestOutputExact(t *testing.T) {
	sha := strings.Repeat("a", 64)
	good := FormatSelfTestOutput("v1.2.0", sha)
	if err := validateSelfTestOutput(good, "v1.2.0", sha); err != nil {
		t.Fatalf("expected valid self-test output, got %v", err)
	}
	// Prefix collision ("v1.2" must NOT match "v1.20")
	if err := validateSelfTestOutput(FormatSelfTestOutput("v1.20", sha), "v1.2", sha); err == nil {
		t.Fatalf("expected version mismatch error for v1.20 vs v1.2")
	}
	// Wrong SHA must fail
	if err := validateSelfTestOutput(FormatSelfTestOutput("v1.2.0", strings.Repeat("b", 64)), "v1.2.0", sha); err == nil {
		t.Fatalf("expected SHA mismatch error")
	}
}

func TestGitHubRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	src := &GitHubReleaseSource{
		Owner:      "tech-house-blr",
		Repo:       "iomux",
		APIBaseURL: srv.URL,
		Client:     srv.Client(),
	}
	_, err := src.Latest(context.Background())
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "rate limit") {
		t.Fatalf("expected friendly rate limit error, got %v", err)
	}
}
