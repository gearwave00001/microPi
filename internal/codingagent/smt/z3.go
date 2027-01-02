// Package smt provides a CGO-free Z3 SMT-LIB 2 runner and consent-gated
// binary locator/installer for µPi's formal-design and roundtrip verification workflows.
package smt

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/internal/nodespawn"
)

const (
	// DefaultTimeout bounds one z3 -in -smt2 invocation.
	DefaultTimeout = 15 * time.Second
	// DefaultDownloadTimeout bounds fetching a Z3 release zip archive.
	DefaultDownloadTimeout = 180 * time.Second
	z3ProbeTimeout         = 5 * time.Second
	defaultGitHubAPIBase   = "https://api.github.com"
	z3Repo                 = "Z3Prover/z3"
	maxExtractedFileBytes  = 256 << 20 // 256 MiB safety bound per extracted zip entry
)

// Verdict is the normalized solver outcome from z3.
type Verdict string

const (
	VerdictUnsat   Verdict = "unsat"
	VerdictSat     Verdict = "sat"
	VerdictUnknown Verdict = "unknown"
	VerdictError   Verdict = "error"
)

// CheckResult holds the structured result of one SMT-LIB 2 check.
type CheckResult struct {
	Verdict     Verdict  `json:"verdict"`
	ScriptHash  string   `json:"scriptHash"`
	Model       string   `json:"model,omitempty"`
	UnsatCore   string   `json:"unsatCore,omitempty"`
	Diagnostics []string `json:"diagnostics,omitempty"`
	Stdout      string   `json:"stdout,omitempty"`
	Stderr      string   `json:"stderr,omitempty"`
	DurationMs  int64    `json:"durationMs"`
	Z3Path      string   `json:"z3Path,omitempty"`
	Z3Version   string   `json:"z3Version,omitempty"`
}

// ErrZ3Unavailable indicates that Z3 is not installed or usable on this host.
type ErrZ3Unavailable struct {
	Reason            string
	InstallHint       string
	DownloadSupported bool
	Platform          string
}

func (e *ErrZ3Unavailable) Error() string {
	var b strings.Builder
	b.WriteString("z3 SMT solver is unavailable")
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if e.InstallHint != "" {
		b.WriteString(". ")
		b.WriteString(e.InstallHint)
	}
	return b.String()
}

// InstallHint returns platform-appropriate manual installation instructions for Z3.
func InstallHint(goos string) string {
	switch goos {
	case "darwin":
		return "Install Z3 with: brew install z3 (or download from https://github.com/Z3Prover/z3/releases)"
	case "windows":
		return "Install Z3 with: winget install Microsoft.Z3 (or download from https://github.com/Z3Prover/z3/releases)"
	default:
		return "Install Z3 with your package manager (e.g., sudo apt install z3 / sudo dnf install z3 / pacman -S z3) or download from https://github.com/Z3Prover/z3/releases"
	}
}

// ScriptHash returns the canonical SHA-256 hex digest of an SMT-LIB 2 script.
func ScriptHash(smt2 string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(smt2)))
	return hex.EncodeToString(sum[:])
}

// Manager locates, installs (only when explicitly requested), and runs Z3.
type Manager struct {
	agentDir string

	// Overridable fields for deterministic unit testing.
	HTTPClient    *http.Client
	GitHubAPIBase string
	GOOS          string
	GOARCH        string
	LookPath      func(string) (string, error)
}

// NewManager constructs a Z3 Manager rooted at agentDir (binaries install into <agentDir>/bin).
func NewManager(agentDir string) *Manager {
	return &Manager{
		agentDir:      agentDir,
		HTTPClient:    &http.Client{Timeout: DefaultDownloadTimeout},
		GitHubAPIBase: defaultGitHubAPIBase,
	}
}

// BinDir returns <agentDir>/bin.
func (m *Manager) BinDir() string {
	if m.agentDir == "" {
		return ""
	}
	return filepath.Join(m.agentDir, "bin")
}

func (m *Manager) goos() string {
	if m.GOOS != "" {
		return m.GOOS
	}
	return runtime.GOOS
}

func (m *Manager) goarch() string {
	if m.GOARCH != "" {
		return m.GOARCH
	}
	return runtime.GOARCH
}

func (m *Manager) binaryName() string {
	if m.goos() == "windows" {
		return "z3.exe"
	}
	return "z3"
}

// DownloadSupported reports whether Z3 publishes official prebuilt zip archives for this host.
func (m *Manager) DownloadSupported() bool {
	return z3AssetPrefix(m.goos(), m.goarch()) != ""
}

// z3AssetPrefix returns the architecture/OS fragment used in official Z3Prover/z3 release zips.
func z3AssetPrefix(goos, goarch string) string {
	switch goos {
	case "linux":
		switch goarch {
		case "amd64":
			return "-x64-glibc-"
		case "arm64":
			return "-arm64-glibc-"
		}
	case "darwin":
		switch goarch {
		case "arm64":
			return "-arm64-osx-"
		case "amd64":
			return "-x64-osx-"
		}
	case "windows":
		switch goarch {
		case "amd64":
			return "-x64-win.zip"
		case "arm64":
			return "-arm64-win.zip"
		}
	}
	return ""
}

// FindZ3 searches <agentDir>/bin first, then PATH, returning the executable path and version banner.
func (m *Manager) FindZ3(ctx context.Context) (path, version string, err error) {
	if binDir := m.BinDir(); binDir != "" {
		localPath := filepath.Join(binDir, m.binaryName())
		if info, statErr := os.Stat(localPath); statErr == nil && !info.IsDir() {
			if ver, ok := probeZ3(ctx, localPath); ok {
				return localPath, ver, nil
			}
		}
	}

	var resolved string
	if m.LookPath != nil {
		resolved, err = m.LookPath(m.binaryName())
	} else {
		resolved, err = nodespawn.LookPath(m.binaryName(), "", nil)
	}
	if err == nil && resolved != "" {
		if ver, ok := probeZ3(ctx, resolved); ok {
			return resolved, ver, nil
		}
	}

	return "", "", &ErrZ3Unavailable{
		Reason:            "z3 was not found in " + m.BinDir() + " or on PATH",
		InstallHint:       InstallHint(m.goos()),
		DownloadSupported: m.DownloadSupported(),
		Platform:          m.goos() + "/" + m.goarch(),
	}
}

func probeZ3(ctx context.Context, path string) (string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, z3ProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, path, "--version")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.WaitDelay = time.Second
	nodespawn.DetachFromTerminal(cmd)
	if err := cmd.Run(); err != nil {
		return "", false
	}
	out := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(out, "Z3 version") {
		return "", false
	}
	return out, true
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Digest             string `json:"digest"`
	} `json:"assets"`
}

// DownloadZ3 fetches the latest matching official Z3Prover/z3 release archive for this host,
// extracts z3 (and any sibling shared libraries in bin/) into <agentDir>/bin, and verifies --version.
// Callers MUST obtain explicit user consent before invoking DownloadZ3.
func (m *Manager) DownloadZ3(ctx context.Context) (string, string, error) {
	if m.BinDir() == "" {
		return "", "", errors.New("cannot download z3: agent directory is empty")
	}
	matchToken := z3AssetPrefix(m.goos(), m.goarch())
	if matchToken == "" {
		return "", "", &ErrZ3Unavailable{
			Reason:            fmt.Sprintf("no prebuilt Z3 release archive is mapped for %s/%s", m.goos(), m.goarch()),
			InstallHint:       InstallHint(m.goos()),
			DownloadSupported: false,
			Platform:          m.goos() + "/" + m.goarch(),
		}
	}

	client := m.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultDownloadTimeout}
	}
	apiBase := strings.TrimRight(m.GitHubAPIBase, "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/repos/"+z3Repo+"/releases/latest", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "micropi-smt-z3-installer")

	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("failed to query latest Z3 release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("GitHub latest Z3 release query returned HTTP %d", resp.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return "", "", fmt.Errorf("failed to decode Z3 release metadata: %w", err)
	}

	var assetName, assetURL, assetDigest string
	for _, a := range rel.Assets {
		lower := strings.ToLower(a.Name)
		if !strings.HasSuffix(lower, ".zip") {
			continue
		}
		if strings.Contains(lower, matchToken) {
			assetName = a.Name
			assetURL = a.BrowserDownloadURL
			assetDigest = strings.TrimSpace(a.Digest)
			break
		}
	}
	if assetURL == "" {
		return "", "", &ErrZ3Unavailable{
			Reason:            fmt.Sprintf("release %s had no matching asset for %s/%s (%s)", rel.TagName, m.goos(), m.goarch(), matchToken),
			InstallHint:       InstallHint(m.goos()),
			DownloadSupported: false,
			Platform:          m.goos() + "/" + m.goarch(),
		}
	}

	if err := os.MkdirAll(m.BinDir(), 0o755); err != nil {
		return "", "", err
	}

	tmpDir, err := os.MkdirTemp(m.BinDir(), "z3-download-*")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	archivePath := filepath.Join(tmpDir, filepath.Base(assetName))
	if err := downloadToFile(ctx, client, assetURL, archivePath, assetDigest); err != nil {
		return "", "", err
	}

	binPath, installedFiles, err := extractZ3Archive(archivePath, m.BinDir(), m.binaryName(), m.goos())
	if err != nil {
		return "", "", err
	}

	ver, ok := probeZ3(ctx, binPath)
	if !ok {
		for _, f := range installedFiles {
			_ = os.Remove(f)
		}
		return "", "", &ErrZ3Unavailable{
			Reason:            fmt.Sprintf("downloaded Z3 binary (%s) failed --version check on this host (possible glibc/OS mismatch)", assetName),
			InstallHint:       InstallHint(m.goos()),
			DownloadSupported: false,
			Platform:          m.goos() + "/" + m.goarch(),
		}
	}
	return binPath, ver, nil
}

func downloadToFile(ctx context.Context, client *http.Client, rawURL, dest, expectedDigest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "micropi-smt-z3-installer")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download Z3 archive: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Z3 archive download returned HTTP %d", resp.StatusCode)
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, hasher), resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("failed to save Z3 archive: %w", copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if strings.HasPrefix(expectedDigest, "sha256:") {
		want := strings.TrimPrefix(expectedDigest, "sha256:")
		got := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(want, got) {
			return fmt.Errorf("Z3 archive SHA-256 mismatch: got %s, want %s", got, want)
		}
	}
	return nil
}

func isSiblingRuntimeLib(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "libz3.so") ||
		lower == "libz3.dylib" ||
		lower == "libz3.dll" ||
		strings.HasPrefix(lower, "msvcp") && strings.HasSuffix(lower, ".dll") ||
		strings.HasPrefix(lower, "vcruntime") && strings.HasSuffix(lower, ".dll")
}

func extractZ3Archive(archivePath, binDir, binaryName, goos string) (binPath string, installed []string, err error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", nil, fmt.Errorf("failed to open Z3 zip archive: %w", err)
	}
	defer func() { _ = zr.Close() }()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.Contains(f.Name, "..") || !filepath.IsLocal(filepath.FromSlash(f.Name)) {
			return "", installed, fmt.Errorf("unsafe zip entry path: %s", f.Name)
		}
		base := filepath.Base(filepath.FromSlash(f.Name))
		slash := filepath.ToSlash(f.Name)
		inBinDir := strings.Contains(slash, "/bin/") || strings.HasPrefix(slash, "bin/")
		if !inBinDir && base != binaryName {
			continue
		}
		if base != binaryName && !isSiblingRuntimeLib(base) {
			continue
		}

		dst := filepath.Join(binDir, base)
		if err := extractSingleZipEntry(f, dst, base == binaryName && goos != "windows"); err != nil {
			return "", installed, err
		}
		installed = append(installed, dst)
		if base == binaryName {
			binPath = dst
		}
	}
	if binPath == "" {
		return "", installed, fmt.Errorf("Z3 binary %q not found inside archive", binaryName)
	}
	return binPath, installed, nil
}

func extractSingleZipEntry(f *zip.File, dst string, executable bool) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	tmp := dst + ".tmp"
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(rc, maxExtractedFileBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if n > maxExtractedFileBytes {
		_ = os.Remove(tmp)
		return fmt.Errorf("zip entry %s exceeds safety limit (%d bytes)", f.Name, maxExtractedFileBytes)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if executable {
		_ = os.Chmod(dst, 0o755)
	}
	return nil
}

// Check executes an SMT-LIB 2 script via z3 -in -smt2 and returns a structured CheckResult.
// If z3Path is empty, FindZ3 is called first; ErrZ3Unavailable is returned if Z3 is absent.
func (m *Manager) Check(ctx context.Context, z3Path, smt2 string, timeout time.Duration) (CheckResult, error) {
	trimmed := strings.TrimSpace(smt2)
	if trimmed == "" {
		return CheckResult{}, errors.New("smt2 script must not be empty")
	}
	if !strings.Contains(trimmed, "(check-sat") {
		return CheckResult{}, errors.New("smt2 script must include a (check-sat) command")
	}

	version := ""
	if z3Path == "" {
		var err error
		z3Path, version, err = m.FindZ3(ctx)
		if err != nil {
			return CheckResult{}, err
		}
	} else {
		version, _ = probeZ3(ctx, z3Path)
	}

	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, z3Path, "-in", "-smt2")
	cmd.Stdin = strings.NewReader(trimmed + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	nodespawn.DetachFromTerminal(cmd)

	runErr := cmd.Run()
	elapsed := time.Since(start).Milliseconds()

	res := ParseZ3Output(stdout.String(), stderr.String())
	res.ScriptHash = ScriptHash(trimmed)
	res.DurationMs = elapsed
	res.Z3Path = z3Path
	res.Z3Version = version

	if runCtx.Err() != nil {
		res.Verdict = VerdictError
		res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("z3 timed out after %s", timeout))
		return res, fmt.Errorf("z3 check timed out after %s", timeout)
	}
	if runErr != nil && res.Verdict != VerdictSat && res.Verdict != VerdictUnsat && res.Verdict != VerdictUnknown {
		res.Verdict = VerdictError
		if len(res.Diagnostics) == 0 {
			res.Diagnostics = append(res.Diagnostics, runErr.Error())
		}
	}
	return res, nil
}

// ParseZ3Output extracts verdict, model, unsat core, and (error "...") lines from z3 -in -smt2 output.
func ParseZ3Output(stdout, stderr string) CheckResult {
	res := CheckResult{
		Verdict: VerdictError,
		Stdout:  strings.TrimSpace(stdout),
		Stderr:  strings.TrimSpace(stderr),
	}

	lines := strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n")
	var payloadLines []string
	seenVerdict := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "(error ") {
			res.Diagnostics = append(res.Diagnostics, line)
			continue
		}
		if !seenVerdict {
			switch line {
			case "sat":
				res.Verdict = VerdictSat
				seenVerdict = true
				continue
			case "unsat":
				res.Verdict = VerdictUnsat
				seenVerdict = true
				continue
			case "unknown":
				res.Verdict = VerdictUnknown
				seenVerdict = true
				continue
			}
		} else {
			payloadLines = append(payloadLines, raw)
		}
	}

	payload := strings.TrimSpace(strings.Join(payloadLines, "\n"))
	if payload != "" {
		switch res.Verdict {
		case VerdictSat:
			res.Model = payload
		case VerdictUnsat:
			res.UnsatCore = payload
		}
	}
	if res.Stderr != "" {
		res.Diagnostics = append(res.Diagnostics, res.Stderr)
	}
	if !seenVerdict && len(res.Diagnostics) == 0 && res.Stdout != "" {
		res.Diagnostics = append(res.Diagnostics, res.Stdout)
	}
	return res
}
