package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// recallFenceRe matches opening or closing recalled_memory fence tags case-insensitively,
// including optional whitespace or attributes that HTML/XML parsers accept.
var recallFenceRe = regexp.MustCompile(`(?i)<\s*/?\s*recalled_memory\b[^>]*>?`)

const maxHashFileBytes = 16 * 1024 * 1024

// confusableMap folds common Cyrillic, Greek, and typographic homoglyphs to their ASCII skeletons
// so unicode look-alike keys or values cannot bypass rejected-value tombstone checks.
var confusableMap = map[rune]rune{
	// Cyrillic lowercase lookalikes
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x', 'і': 'i', 'ј': 'j', 'ѕ': 's', 'ԁ': 'd', 'ԛ': 'q', 'ԝ': 'w',
	// Cyrillic uppercase lookalikes (folded after case-folding, included for completeness)
	'А': 'a', 'В': 'b', 'Е': 'e', 'К': 'k', 'М': 'm', 'Н': 'h', 'О': 'o', 'Р': 'p', 'С': 'c', 'Т': 't', 'Х': 'x', 'І': 'i', 'Ј': 'j', 'Ѕ': 's',
	// Greek lookalikes
	'α': 'a', 'ο': 'o', 'ρ': 'p', 'ν': 'v', 'τ': 't', 'κ': 'k', 'χ': 'x', 'ι': 'i', 'ε': 'e',
	'Α': 'a', 'Β': 'b', 'Ε': 'e', 'Ζ': 'z', 'Η': 'h', 'Ι': 'i', 'Κ': 'k', 'Μ': 'm', 'Ν': 'n', 'Ο': 'o', 'Ρ': 'p', 'Τ': 't', 'Υ': 'y', 'Χ': 'x',
	// Common dash/quote variants
	'\u2010': '-', '\u2011': '-', '\u2012': '-', '\u2013': '-', '\u2014': '-', '\u2212': '-',
	'\u2018': '\'', '\u2019': '\'', '\u201c': '"', '\u201d': '"',
}

// NormalizeText applies NFKC normalization, strips invisible format/zero-width characters,
// folds common homoglyphs, lowercases, and collapses whitespace.
func NormalizeText(s string) string {
	nfkc := norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(nfkc))
	for _, r := range nfkc {
		// Drop format/zero-width characters (e.g. ZWSP, ZWNJ, ZWJ, BOM, soft hyphen).
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		r = unicode.ToLower(r)
		if mapped, ok := confusableMap[r]; ok {
			r = mapped
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// CanonicalKey builds a normalized identity key from a memory's subject and predicate.
func CanonicalKey(subject, predicate string) string {
	return NormalizeText(subject) + "::" + NormalizeText(predicate)
}

// ScopeForCWD derives a deterministic project scope key for cwd:
//  1. If cwd is inside a git repository (including linked worktrees) with a configured
//     remote "origin" URL, uses the canonicalized origin URL (SSH/HTTPS unified, credentials
//     stripped) so separate clones and worktrees of the same project share one memory scope.
//  2. Otherwise, for a git repository without an origin remote, uses the shared main
//     worktree root (resolved via .git -> gitdir -> commondir) so all worktrees of the
//     same local repository share one memory scope.
//  3. Outside git, uses the canonicalized working directory path.
//
// Callers cannot forge arbitrary scope strings.
func ScopeForCWD(cwd string) string {
	identity := resolveProjectIdentity(cwd)
	return identity.canonicalScope
}

type projectIdentity struct {
	canonicalScope string
	legacyScopes   []string
}

func scopeFromHashInput(input string) string {
	sum := sha256.Sum256([]byte(input))
	return "project:" + hex.EncodeToString(sum[:8])
}

func resolveProjectIdentity(cwd string) projectIdentity {
	if cwd == "" {
		return projectIdentity{canonicalScope: scopeFromHashInput("")}
	}
	worktreeRoot, commonGitDir, mainRoot := resolveGitContext(cwd)
	if commonGitDir != "" {
		if origin := normalizeGitRemoteURL(readOriginRemoteURL(commonGitDir), mainRoot); origin != "" {
			canonical := scopeFromHashInput("git-origin:" + origin)
			var legacy []string
			if mainRoot != "" {
				if s := scopeFromHashInput(mainRoot); s != canonical {
					legacy = append(legacy, s)
				}
			}
			if worktreeRoot != "" && worktreeRoot != mainRoot {
				if s := scopeFromHashInput(worktreeRoot); s != canonical {
					legacy = append(legacy, s)
				}
			}
			return projectIdentity{canonicalScope: canonical, legacyScopes: legacy}
		}
	}
	canonical := scopeFromHashInput(mainRoot)
	var legacy []string
	if worktreeRoot != "" && worktreeRoot != mainRoot {
		if s := scopeFromHashInput(worktreeRoot); s != canonical {
			legacy = append(legacy, s)
		}
	}
	return projectIdentity{canonicalScope: canonical, legacyScopes: legacy}
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return abs
}

// resolveGitContext finds the enclosing git checkout for cwd and resolves linked
// worktrees via `.git` -> `gitdir:` -> `commondir` to the shared common git directory
// and main worktree root. Submodules (which have no `commondir` file) keep their own
// git directory and root so they remain isolated from the superproject.
func resolveGitContext(cwd string) (worktreeRoot, commonGitDir, mainRoot string) {
	abs := canonicalPath(cwd)
	dir := abs
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				common := canonicalPath(dotGit)
				main := common
				if filepath.Base(common) == ".git" {
					main = filepath.Dir(common)
				}
				return dir, common, canonicalPath(main)
			}
			// Regular .git file (linked worktree or submodule).
			gitDir := parseGitDirFile(dotGit, dir)
			if gitDir == "" {
				return dir, "", dir
			}
			commonDir := resolveCommonGitDir(gitDir)
			if commonDir == "" {
				// Submodule or standalone gitdir without valid worktree commondir: stay scoped to this checkout.
				return dir, gitDir, dir
			}
			main := commonDir
			if filepath.Base(commonDir) == ".git" {
				main = filepath.Dir(commonDir)
			}
			return dir, commonDir, canonicalPath(main)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, "", abs
		}
		dir = parent
	}
}

func parseGitDirFile(dotGitPath, checkoutDir string) string {
	data, err := readFileCapped(dotGitPath, 4096)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) >= 7 && strings.EqualFold(line[:7], "gitdir:") {
			target := strings.TrimSpace(line[7:])
			if target == "" {
				return ""
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(checkoutDir, target)
			}
			return canonicalPath(target)
		}
		break
	}
	return ""
}

func resolveCommonGitDir(gitDir string) string {
	data, err := readFileCapped(filepath.Join(gitDir, "commondir"), 4096)
	if err != nil {
		return ""
	}
	rel := strings.TrimSpace(string(data))
	if rel == "" {
		return ""
	}
	if !filepath.IsAbs(rel) {
		rel = filepath.Join(gitDir, rel)
	}
	common := canonicalPath(rel)
	// Security validation: a legitimate linked worktree's gitDir MUST live directly under
	// `<commonDir>/worktrees/<name>`. Reject arbitrary commondir pointers so an untrusted
	// checkout cannot alias another repository's memory scope.
	expectedParent := filepath.Join(common, "worktrees")
	if filepath.Dir(gitDir) != expectedParent {
		return ""
	}
	return common
}

func readFileCapped(p string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("memory: refusing to read non-regular file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// readOriginRemoteURL parses `remote "origin"` -> `url` from `<commonGitDir>/config`,
// returning the last matching url (matching `git config --get remote.origin.url`).
func readOriginRemoteURL(commonGitDir string) string {
	data, err := readFileCapped(filepath.Join(commonGitDir, "config"), 1024*1024)
	if err != nil {
		return ""
	}
	inOrigin := false
	lastURL := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end <= 1 {
				inOrigin = false
				continue
			}
			inOrigin = isOriginRemoteSection(line[:end+1])
			// Handle inline key-value on the same line after `]`, e.g. `[remote "origin"] url = ...`.
			rem := strings.TrimSpace(line[end+1:])
			if !inOrigin || rem == "" || rem[0] == '#' || rem[0] == ';' {
				continue
			}
			line = rem
		}
		if !inOrigin {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if !strings.EqualFold(key, "url") {
			continue
		}
		if val := stripGitConfigCommentAndQuotes(line[eq+1:]); val != "" {
			lastURL = val
		}
	}
	return lastURL
}

func isOriginRemoteSection(header string) bool {
	end := strings.IndexByte(header, ']')
	if end <= 1 {
		return false
	}
	inner := strings.TrimSpace(header[1:end])
	sp := strings.IndexAny(inner, " \t")
	if sp <= 0 {
		return false
	}
	section := inner[:sp]
	if !strings.EqualFold(section, "remote") {
		return false
	}
	sub := strings.TrimSpace(inner[sp:])
	if len(sub) >= 2 && sub[0] == '"' && sub[len(sub)-1] == '"' {
		sub = sub[1 : len(sub)-1]
	}
	return sub == "origin"
}

func stripGitConfigCommentAndQuotes(raw string) string {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inQuote {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && (ch == '#' || ch == ';') {
			break
		}
		b.WriteByte(ch)
	}
	return strings.TrimSpace(b.String())
}

// normalizeGitRemoteURL canonicalizes a git remote URL so SSH and HTTPS clones of the
// same repository map to the same identity while stripping any embedded credentials.
// Relative local remotes are resolved against baseDir (the repository's main root),
// never against the process working directory.
func normalizeGitRemoteURL(raw, baseDir string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// SCP-like SSH syntax: [user@]host:path or [user@][ipv6]:path (no scheme, not a Windows drive letter).
	if !strings.Contains(s, "://") {
		if hostPart, repoPath, ok := splitSCPRemote(s); ok {
			if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
				hostPart = hostPart[at+1:]
			}
			hostPart = strings.ToLower(strings.TrimSpace(hostPart))
			clean := cleanGitRepoPath(hostPart, repoPath)
			if hostPart == "" || clean == "" {
				return ""
			}
			return hostPart + "/" + clean
		}
		// Plain local filesystem path (e.g. /srv/repos/foo.git or ../bare.git).
		localPath := s
		if !filepath.IsAbs(localPath) && baseDir != "" {
			localPath = filepath.Join(baseDir, localPath)
		}
		canon := canonicalPath(localPath)
		canon = strings.TrimSuffix(canon, ".git")
		return "local:" + canon
	}

	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "file" {
		p := u.Path
		if p == "" {
			return ""
		}
		h := strings.ToLower(u.Hostname())
		if h != "" && h != "localhost" {
			return "file://" + h + "/" + cleanGitRepoPath(h, p)
		}
		canon := canonicalPath(p)
		canon = strings.TrimSuffix(canon, ".git")
		return "local:" + canon
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port != "" && !isDefaultGitPort(scheme, port) {
		host = host + ":" + port
	}
	clean := cleanGitRepoPath(host, u.Path)
	if clean == "" {
		return ""
	}
	return host + "/" + clean
}

func splitSCPRemote(s string) (hostPart, repoPath string, ok bool) {
	// Bracketed IPv6 host: [user@][::1]:org/repo.git
	if lb := strings.IndexByte(s, '['); lb >= 0 {
		if rb := strings.IndexByte(s[lb:], ']'); rb > 0 {
			closeIdx := lb + rb
			if closeIdx+1 < len(s) && s[closeIdx+1] == ':' {
				return s[:closeIdx+1], s[closeIdx+2:], true
			}
		}
	}
	colon := strings.IndexByte(s, ':')
	slash := strings.IndexByte(s, '/')
	if colon > 1 && (slash < 0 || colon < slash) {
		return s[:colon], s[colon+1:], true
	}
	return "", "", false
}

func isCaseInsensitiveGitHost(host string) bool {
	switch host {
	case "github.com", "gitlab.com", "bitbucket.org", "codeberg.org", "dev.azure.com", "ssh.dev.azure.com":
		return true
	default:
		return false
	}
}

func isDefaultGitPort(scheme, port string) bool {
	switch scheme {
	case "http":
		return port == "80"
	case "https":
		return port == "443"
	case "ssh":
		return port == "22"
	case "git":
		return port == "9418"
	default:
		return false
	}
}

func cleanGitRepoPath(host, raw string) string {
	p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	p = path.Clean("/" + p)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if len(p) >= 4 && strings.EqualFold(p[len(p)-4:], ".git") {
		p = p[:len(p)-4]
	}
	p = strings.TrimSuffix(p, "/")
	if isCaseInsensitiveGitHost(host) {
		p = strings.ToLower(p)
	}
	return p
}

// ContainsSelfScaffolding reports whether text includes memory recall fences or scaffolding
// that must never be captured back into the store as evidence.
func ContainsSelfScaffolding(text string) bool {
	return recallFenceRe.MatchString(text)
}

// HashFile computes the SHA-256 hex digest of a regular file (capped at maxHashFileBytes)
// for non-destructive staleness checks.
func HashFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("memory: refusing to hash non-regular file")
	}
	if info.Size() > maxHashFileBytes {
		return "", fmt.Errorf("memory: file exceeds %d byte hash limit", maxHashFileBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxHashFileBytes+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
