package updater

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/tech-house-blr/iomux/internal/version"
)

const (
	DefaultRepoOwner = "tech-house-blr"
	DefaultRepoName  = "iomux"

	maxJSONBytes     = 2 * 1024 * 1024  // 2 MiB
	maxChecksumBytes = 64 * 1024        // 64 KiB
	maxBinaryBytes   = 64 * 1024 * 1024 // 64 MiB
)

var hexSHA256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Asset describes a single downloadable file attached to a release.
type Asset struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest"` // GitHub API field e.g. "sha256:<64-hex>"
	DownloadURL string `json:"browser_download_url"`
}

// Release describes a published release from a ReleaseSource.
type Release struct {
	TagName     string  `json:"tag_name"`
	Name        string  `json:"name"`
	HTMLURL     string  `json:"html_url"`
	PublishedAt string  `json:"published_at"`
	Assets      []Asset `json:"assets"`
}

// ReleaseSource abstracts the release distribution backend (GitHub Releases by default)
// so the OTA verifier, downloader, and installer remain decoupled from hosting details.
type ReleaseSource interface {
	Latest(ctx context.Context) (Release, error)
}

// CheckResult summarizes an update check against the latest release.
type CheckResult struct {
	CurrentVersion  string
	LatestVersion   string
	UpdateAvailable bool
	ReleaseURL      string
	BinaryAsset     Asset
	ChecksumAsset   *Asset
	ExpectedSHA256  string
	DigestSource    string // e.g. "SHA256SUMS + GitHub Digest", "SHA256SUMS", or "GitHub Digest"
}

// Config holds persisted user preferences for OTA updates.
type Config struct {
	AutoCheckOnStartup bool `json:"auto_check_on_startup"`
}

// PendingUpdate is persisted immediately before replacing the running binary so
// the restarted binary can prove its fingerprint matches or roll back automatically.
type PendingUpdate struct {
	ExpectedVersion string `json:"expected_version"`
	ExpectedSHA256  string `json:"expected_sha256"`
	PreviousVersion string `json:"previous_version"`
	TargetPath      string `json:"target_path"`
	BackupPath      string `json:"backup_path"`
	Timestamp       string `json:"timestamp"`
}

// StartupVerifyResult reports the outcome of post-restart update verification.
type StartupVerifyResult struct {
	Status     string // "", "verified", "rolled_back", "warning"
	Message    string
	Relaunched bool
}

// GitHubReleaseSource fetches latest release metadata from GitHub Releases API.
type GitHubReleaseSource struct {
	Owner      string
	Repo       string
	APIBaseURL string // defaults to "https://api.github.com"
	Client     *http.Client
}

// NewDefaultSource returns the GitHub Releases source for IOMux.
func NewDefaultSource() *GitHubReleaseSource {
	return &GitHubReleaseSource{
		Owner:      DefaultRepoOwner,
		Repo:       DefaultRepoName,
		APIBaseURL: "https://api.github.com",
		Client:     newSecureHTTPClient(20*time.Second, false),
	}
}

func (g *GitHubReleaseSource) Latest(ctx context.Context) (Release, error) {
	base := strings.TrimRight(g.APIBaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/latest", base, url.PathEscape(g.Owner), url.PathEscape(g.Repo))

	client := g.Client
	if client == nil {
		client = newSecureHTTPClient(20*time.Second, false)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "IOMux/"+version.Current())

	resp, err := client.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("fetch latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.StatusCode == http.StatusTooManyRequests {
			return Release{}, fmt.Errorf("GitHub API rate limit reached; try again later")
		}
	}
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("release server returned HTTP %d", resp.StatusCode)
	}
	body, err := readBounded(resp.Body, maxJSONBytes)
	if err != nil {
		return Release{}, fmt.Errorf("read release metadata: %w", err)
	}
	var rel Release
	if err := json.Unmarshal(body, &rel); err != nil {
		return Release{}, fmt.Errorf("parse release metadata: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return Release{}, fmt.Errorf("release metadata missing tag_name")
	}
	return rel, nil
}

// isAllowedDownloadURL strictly enforces HTTPS and an allowlisted GitHub host.
func isAllowedDownloadURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "api.github.com", "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com":
		return true
	default:
		return strings.HasSuffix(host, ".githubusercontent.com")
	}
}

func newSecureHTTPClient(timeout time.Duration, allowCustomHost bool) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !allowCustomHost && !isAllowedDownloadURL(req.URL.String()) {
				return fmt.Errorf("blocked redirect to untrusted host %q", req.URL.Hostname())
			}
			return nil
		},
	}
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte safety limit", limit)
	}
	return data, nil
}

// SelectAssets locates the platform binary and optional checksum manifest inside
// a release using flexible matching so minor release filename changes do not
// break OTA updates.
func SelectAssets(rel Release, goos, goarch string) (bin Asset, checksum *Asset, err error) {
	isChecksumName := func(lower string) bool {
		return strings.Contains(lower, "sha256") || strings.Contains(lower, "checksum")
	}
	isNonBinary := func(lower string) bool {
		for _, ext := range []string{".txt", ".sig", ".asc", ".sha256", ".json", ".md", ".tar.gz", ".zip", ".deb", ".rpm", ".appimage"} {
			if strings.HasSuffix(lower, ext) {
				return true
			}
		}
		return false
	}

	// 1. Locate checksum manifest (any *SHA256SUMS* or *checksums* text file)
	for i := range rel.Assets {
		low := strings.ToLower(rel.Assets[i].Name)
		if isChecksumName(low) && (strings.HasSuffix(low, ".txt") || !strings.Contains(low, ".")) {
			a := rel.Assets[i]
			checksum = &a
			break
		}
	}

	// 2. Priority 1: exact canonical asset name for amd64 (our default release arch)
	if goarch == "amd64" {
		exactName := "iomux-gui"
		if goos == "windows" {
			exactName = "iomux-gui.exe"
		}
		for _, a := range rel.Assets {
			if strings.EqualFold(a.Name, exactName) {
				return a, checksum, nil
			}
		}
	}

	// 3. Priority 2: flexible OS/arch pattern match (e.g. iomux-gui-linux-amd64, iomux_linux_arm64)
	matchesArch := func(low string) bool {
		if strings.Contains(low, goarch) {
			return true
		}
		if goarch == "amd64" && strings.Contains(low, "x86_64") {
			return true
		}
		if goarch == "arm64" && strings.Contains(low, "aarch64") {
			return true
		}
		return false
	}
	bestScore := 0
	var best Asset
	for _, a := range rel.Assets {
		low := strings.ToLower(a.Name)
		if isChecksumName(low) || isNonBinary(low) {
			continue
		}
		if goos == "windows" && !strings.HasSuffix(low, ".exe") {
			continue
		}
		if goos != "windows" && strings.HasSuffix(low, ".exe") {
			continue
		}
		// On non-amd64 architectures, require an explicit arch match so we never
		// download an amd64 binary onto an ARM64 host.
		if goarch != "amd64" && !matchesArch(low) {
			continue
		}
		score := 0
		if strings.Contains(low, "iomux") {
			score += 2
		}
		if strings.Contains(low, goos) {
			score += 3
		}
		if matchesArch(low) {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			best = a
		}
	}
	if bestScore >= 2 {
		return best, checksum, nil
	}
	return Asset{}, checksum, fmt.Errorf("no compatible %s/%s binary asset found in release %s", goos, goarch, rel.TagName)
}

// ParseSHA256Sums extracts the 64-character hex SHA-256 digest for assetName
// from a standard sha256sum manifest.
func ParseSHA256Sums(content, assetName string) (string, bool) {
	target := filepath.Base(strings.TrimSpace(assetName))
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		if !hexSHA256Re.MatchString(hash) {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = filepath.Base(name)
		if strings.EqualFold(name, target) {
			return hash, true
		}
	}
	return "", false
}

// parseAssetDigest parses GitHub's asset digest string ("sha256:<64-hex>").
func parseAssetDigest(digest string) (string, bool) {
	d := strings.ToLower(strings.TrimSpace(digest))
	if !strings.HasPrefix(d, "sha256:") {
		return "", false
	}
	h := strings.TrimPrefix(d, "sha256:")
	if !hexSHA256Re.MatchString(h) {
		return "", false
	}
	return h, true
}

// Check queries src for the latest release, resolves the platform binary and
// authoritative SHA-256 fingerprint, and compares against currentVersion.
func Check(ctx context.Context, src ReleaseSource, currentVersion string) (CheckResult, error) {
	return checkWithClient(ctx, src, currentVersion, runtime.GOOS, runtime.GOARCH, newSecureHTTPClient(20*time.Second, false), false)
}

func checkWithClient(ctx context.Context, src ReleaseSource, currentVersion, goos, goarch string, client *http.Client, allowCustomHost bool) (CheckResult, error) {
	if src == nil {
		src = NewDefaultSource()
	}
	rel, err := src.Latest(ctx)
	if err != nil {
		return CheckResult{}, err
	}
	binAsset, sumAsset, err := SelectAssets(rel, goos, goarch)
	if err != nil {
		return CheckResult{}, err
	}
	if !allowCustomHost && !isAllowedDownloadURL(binAsset.DownloadURL) {
		return CheckResult{}, fmt.Errorf("release binary URL is not on an allowlisted HTTPS host")
	}

	var sumHash string
	var sumOK bool
	if sumAsset != nil && sumAsset.DownloadURL != "" {
		if allowCustomHost || isAllowedDownloadURL(sumAsset.DownloadURL) {
			if raw, ferr := fetchBytes(ctx, client, sumAsset.DownloadURL, maxChecksumBytes); ferr == nil {
				sumHash, sumOK = ParseSHA256Sums(string(raw), binAsset.Name)
			}
		}
	}

	digestHash, digestOK := parseAssetDigest(binAsset.Digest)

	var expectedHash string
	var digestSource string
	switch {
	case sumOK && digestOK:
		if sumHash != digestHash {
			return CheckResult{}, fmt.Errorf("checksum mismatch between SHA256SUMS (%s) and GitHub asset digest (%s)", shortHash(sumHash), shortHash(digestHash))
		}
		expectedHash = sumHash
		digestSource = "SHA256SUMS + GitHub Digest"
	case sumOK:
		expectedHash = sumHash
		digestSource = "SHA256SUMS"
	case digestOK:
		expectedHash = digestHash
		digestSource = "GitHub Digest"
	default:
		return CheckResult{}, fmt.Errorf("release %s does not provide a verifiable SHA-256 fingerprint for %s", rel.TagName, binAsset.Name)
	}

	cur := strings.TrimSpace(currentVersion)
	if cur == "" {
		cur = version.Current()
	}
	// Never offer to downgrade an untagged local "dev" build to an older release.
	avail := !strings.EqualFold(cur, "dev") && version.Compare(cur, rel.TagName) < 0

	return CheckResult{
		CurrentVersion:  cur,
		LatestVersion:   rel.TagName,
		UpdateAvailable: avail,
		ReleaseURL:      rel.HTMLURL,
		BinaryAsset:     binAsset,
		ChecksumAsset:   sumAsset,
		ExpectedSHA256:  expectedHash,
		DigestSource:    digestSource,
	}, nil
}

func fetchBytes(ctx context.Context, client *http.Client, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "IOMux/"+version.Current())
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, rawURL)
	}
	return readBounded(resp.Body, limit)
}

// FileSHA256 computes the lowercase hex SHA-256 digest of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DownloadAndVerify downloads the release binary into targetDir as a 0600 temp
// file, verifies its SHA-256 against res.ExpectedSHA256, checks executable
// magic bytes, and optionally runs `--self-test` before returning the staged path.
func DownloadAndVerify(ctx context.Context, targetDir string, res CheckResult) (string, string, error) {
	return downloadAndVerifyWithClient(ctx, targetDir, res, runtime.GOOS, runtime.GOARCH, newSecureHTTPClient(2*time.Minute, false), false, true)
}

func downloadAndVerifyWithClient(ctx context.Context, targetDir string, res CheckResult, goos, goarch string, client *http.Client, allowCustomHost bool, runSelfTest bool) (string, string, error) {
	expected := strings.ToLower(strings.TrimSpace(res.ExpectedSHA256))
	if !hexSHA256Re.MatchString(expected) {
		return "", "", fmt.Errorf("invalid expected SHA-256 fingerprint")
	}
	if !allowCustomHost && !isAllowedDownloadURL(res.BinaryAsset.DownloadURL) {
		return "", "", fmt.Errorf("refusing to download from untrusted URL")
	}
	if err := checkDirWritable(targetDir); err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.BinaryAsset.DownloadURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "IOMux/"+version.Current())

	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download update: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBinaryBytes {
		return "", "", fmt.Errorf("release binary size (%d bytes) exceeds %d byte safety limit", resp.ContentLength, maxBinaryBytes)
	}

	tmp, err := os.CreateTemp(targetDir, ".iomux-update-*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("create staging file: %w", err)
	}
	stagedPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(stagedPath)
		}
	}()

	_ = tmp.Chmod(0o600)
	h := sha256.New()
	mw := io.MultiWriter(tmp, h)
	written, err := io.Copy(mw, io.LimitReader(resp.Body, maxBinaryBytes+1))
	if err != nil {
		_ = tmp.Close()
		return "", "", fmt.Errorf("download failed: %w", err)
	}
	if written > maxBinaryBytes {
		_ = tmp.Close()
		return "", "", fmt.Errorf("downloaded binary exceeds %d byte safety limit", maxBinaryBytes)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", "", fmt.Errorf("sync staged binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", "", fmt.Errorf("close staged binary: %w", err)
	}

	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return "", "", fmt.Errorf("SHA-256 fingerprint mismatch: got %s, expected %s", shortHash(actual), shortHash(expected))
	}

	if err := verifyExecutableMagic(stagedPath, goos, goarch); err != nil {
		return "", "", err
	}
	if goos != "windows" {
		if err := os.Chmod(stagedPath, 0o700); err != nil {
			return "", "", fmt.Errorf("chmod staged binary: %w", err)
		}
	}

	if runSelfTest && version.Compare(res.LatestVersion, "v1.1.2") >= 0 {
		if err := runStagedSelfTest(ctx, stagedPath, res.LatestVersion, expected); err != nil {
			return "", "", err
		}
	}

	cleanup = false
	return stagedPath, actual, nil
}

func verifyExecutableMagic(path, goos, goarch string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := make([]byte, 20)
	n, err := io.ReadFull(f, hdr)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("downloaded binary is truncated")
	}
	if n < 4 {
		return fmt.Errorf("downloaded binary is truncated")
	}
	switch goos {
	case "linux":
		if !bytes.Equal(hdr[:4], []byte{0x7f, 'E', 'L', 'F'}) {
			return fmt.Errorf("downloaded file is not a valid Linux ELF executable")
		}
		if n >= 20 {
			// ELF e_machine (little-endian at offset 18..19): 0x3e = EM_X86_64, 0xb7 = EM_AARCH64
			if goarch == "amd64" && (hdr[18] != 0x3e || hdr[19] != 0x00) {
				return fmt.Errorf("downloaded ELF binary is not amd64")
			}
			if goarch == "arm64" && (hdr[18] != 0xb7 || hdr[19] != 0x00) {
				return fmt.Errorf("downloaded ELF binary is not arm64")
			}
		}
	case "windows":
		if hdr[0] != 'M' || hdr[1] != 'Z' {
			return fmt.Errorf("downloaded file is not a valid Windows PE executable")
		}
	}
	return nil
}

// FormatSelfTestOutput returns the canonical single-line output emitted by
// `iomux-gui --self-test` for pre-swap smoke testing.
func FormatSelfTestOutput(ver, sha string) string {
	return fmt.Sprintf("iomux-self-test version=%s sha256=%s", strings.TrimSpace(ver), strings.ToLower(strings.TrimSpace(sha)))
}

func runStagedSelfTest(ctx context.Context, stagedPath, expectedVersion, expectedSHA string) error {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, stagedPath, "--self-test")
	cmd.Env = sanitizedSelfTestEnv()
	configureHiddenCmd(cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("staged binary failed pre-swap self-test: %w", err)
	}
	return validateSelfTestOutput(string(out), expectedVersion, expectedSHA)
}

func validateSelfTestOutput(raw, expectedVersion, expectedSHA string) error {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) < 3 || fields[0] != "iomux-self-test" {
		return fmt.Errorf("staged binary returned unexpected self-test output")
	}
	kv := make(map[string]string, len(fields)-1)
	for _, f := range fields[1:] {
		if k, v, ok := strings.Cut(f, "="); ok {
			kv[strings.ToLower(k)] = v
		}
	}
	gotSHA := strings.ToLower(kv["sha256"])
	if gotSHA == "" || gotSHA != strings.ToLower(strings.TrimSpace(expectedSHA)) {
		return fmt.Errorf("staged binary self-test SHA-256 did not match expected fingerprint")
	}
	gotVer := kv["version"]
	if expectedVersion != "" && gotVer != "dev" && gotVer != expectedVersion {
		return fmt.Errorf("staged binary version %q did not match %q", gotVer, expectedVersion)
	}
	return nil
}

func sanitizedSelfTestEnv() []string {
	var clean []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "LD_") ||
			strings.HasPrefix(upper, "ENV=") ||
			strings.HasPrefix(upper, "BASH_ENV=") ||
			strings.HasPrefix(upper, "IFS=") {
			continue
		}
		clean = append(clean, kv)
	}
	return clean
}

func checkDirWritable(dir string) error {
	tmp, err := os.CreateTemp(dir, ".iomux-writecheck-*.tmp")
	if err != nil {
		return fmt.Errorf("install directory %s is not writable: %w", dir, err)
	}
	p := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(p)
	return nil
}

// State / config paths (under os.UserConfigDir()/iomux)

func stateDir() (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil || cfgDir == "" {
		return "", fmt.Errorf("cannot resolve user config directory")
	}
	return filepath.Join(filepath.Clean(cfgDir), "iomux"), nil
}

func configPath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func pendingPath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "update-pending.json"), nil
}

func noticePath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "update-notice.json"), nil
}

// LoadConfig loads persisted OTA settings (returns defaults if missing).
func LoadConfig() Config {
	p, err := configPath()
	if err != nil {
		return Config{}
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return Config{}
	}
	var cfg Config
	_ = json.Unmarshal(raw, &cfg)
	return cfg
}

// SaveConfig persists OTA settings atomically with 0600 permissions, refusing symlinks.
func SaveConfig(cfg Config) error {
	p, err := configPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateJSONAtomic(p, append(data, '\n'))
}

func savePendingUpdateAt(p string, pending PendingUpdate) error {
	data, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateJSONAtomic(p, append(data, '\n'))
}

func loadPendingUpdateAt(p string) (*PendingUpdate, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var pending PendingUpdate
	if err := json.Unmarshal(raw, &pending); err != nil {
		return nil, err
	}
	return &pending, nil
}

func writePrivateJSONAtomic(dst string, data []byte) error {
	if st, err := os.Lstat(dst); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file or symlink: %s", dst)
		}
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".iomux-state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// VerifyOrRollbackOnStartup checks whether an OTA update just restarted this
// process. It hashes the running executable and compares it against the expected
// release SHA-256 fingerprint. On match, it finalizes the update and deletes the
// backup; on mismatch, it restores the previous binary automatically.
func VerifyOrRollbackOnStartup() StartupVerifyResult {
	pPath, err := pendingPath()
	if err != nil {
		return StartupVerifyResult{}
	}
	nPath, _ := noticePath()
	exe, err := os.Executable()
	if err != nil {
		return StartupVerifyResult{}
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	return verifyOrRollback(pPath, nPath, exe, version.Current(), true)
}

func verifyOrRollback(pPath, nPath, currentExe, currentVer string, allowRelaunch bool) StartupVerifyResult {
	pending, err := loadPendingUpdateAt(pPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Best-effort cleanup of any leftover .prev or .failed backups from a previous update
			_ = os.Remove(currentExe + ".prev")
			_ = os.Remove(currentExe + ".failed")
			// Surface any one-shot rollback notice written right before relaunching the restored binary
			if nPath != "" {
				if raw, rerr := os.ReadFile(nPath); rerr == nil {
					_ = os.Remove(nPath)
					var notice StartupVerifyResult
					if json.Unmarshal(raw, &notice) == nil && notice.Message != "" {
						notice.Relaunched = false
						return notice
					}
				}
			}
			return StartupVerifyResult{}
		}
		_ = os.Remove(pPath)
		return StartupVerifyResult{}
	}

	// If the user launched a completely different copy of IOMux while an update
	// is pending for TargetPath, do not false-rollback the other copy.
	if pending.TargetPath != "" && !sameTargetPath(currentExe, pending.TargetPath) {
		return StartupVerifyResult{}
	}

	actualSHA, err := FileSHA256(currentExe)
	hashOK := err == nil && strings.EqualFold(actualSHA, strings.TrimSpace(pending.ExpectedSHA256))
	verOK := currentVer == "dev" || version.Compare(currentVer, pending.ExpectedVersion) == 0

	if hashOK && verOK {
		_ = os.Remove(pPath)
		if pending.BackupPath != "" {
			removeWithRetry(pending.BackupPath, 6, 100*time.Millisecond)
		}
		return StartupVerifyResult{
			Status:  "verified",
			Message: fmt.Sprintf("Updated to %s (SHA-256 %s verified).", pending.ExpectedVersion, shortHash(actualSHA)),
		}
	}

	// Fingerprint or version mismatch: restore the previous binary from BackupPath.
	_ = os.Remove(pPath)
	rollbackMsg := fmt.Sprintf("Update to %s failed fingerprint verification; restored previous version %s.", pending.ExpectedVersion, pending.PreviousVersion)
	if pending.BackupPath != "" && pending.TargetPath != "" {
		if rerr := restoreBackup(pending.BackupPath, pending.TargetPath); rerr == nil {
			relaunched := false
			if allowRelaunch {
				if nPath != "" {
					if data, merr := json.Marshal(StartupVerifyResult{Status: "rolled_back", Message: rollbackMsg}); merr == nil {
						_ = writePrivateJSONAtomic(nPath, append(data, '\n'))
					}
				}
				if err := relaunchBinary(pending.TargetPath); err == nil {
					relaunched = true
				}
			}
			return StartupVerifyResult{
				Status:     "rolled_back",
				Message:    rollbackMsg,
				Relaunched: relaunched,
			}
		}
	}
	return StartupVerifyResult{
		Status:  "warning",
		Message: "Update verification failed and automatic rollback could not restore the backup binary.",
	}
}

func removeWithRetry(path string, attempts int, delay time.Duration) {
	for i := 0; i < attempts; i++ {
		if err := os.Remove(path); err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(delay)
	}
}

func sameTargetPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == cb {
		return true
	}
	if sa, err := os.Stat(ca); err == nil {
		if sb, err := os.Stat(cb); err == nil {
			return os.SameFile(sa, sb)
		}
	}
	return false
}

func restoreBackup(backupPath, targetPath string) error {
	if st, err := os.Lstat(backupPath); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return fmt.Errorf("invalid backup binary")
	}
	if st, err := os.Lstat(targetPath); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %s", targetPath)
	}
	if runtime.GOOS == "windows" {
		failedPath := targetPath + ".failed"
		_ = os.Remove(failedPath)
		_ = os.Rename(targetPath, failedPath)
	}
	if err := os.Rename(backupPath, targetPath); err != nil {
		return err
	}
	return nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func copyFileAtomic(src, dst string, perm os.FileMode) error {
	if st, err := os.Lstat(dst); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular()) {
		return fmt.Errorf("refusing to overwrite symlink or non-regular file: %s", dst)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".iomux-bak-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
