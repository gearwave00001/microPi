package smt

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseZ3Output(t *testing.T) {
	t.Run("sat with model", func(t *testing.T) {
		out := "sat\n(\n  (define-fun x () Int 3)\n)\n"
		res := ParseZ3Output(out, "")
		if res.Verdict != VerdictSat {
			t.Fatalf("Verdict = %q, want sat", res.Verdict)
		}
		if !strings.Contains(res.Model, "(define-fun x () Int 3)") {
			t.Fatalf("Model = %q, want define-fun", res.Model)
		}
	})

	t.Run("unsat with core", func(t *testing.T) {
		out := "unsat\n(r1 r2)\n"
		res := ParseZ3Output(out, "")
		if res.Verdict != VerdictUnsat {
			t.Fatalf("Verdict = %q, want unsat", res.Verdict)
		}
		if res.UnsatCore != "(r1 r2)" {
			t.Fatalf("UnsatCore = %q, want (r1 r2)", res.UnsatCore)
		}
	})

	t.Run("syntax error", func(t *testing.T) {
		out := `(error "line 1 column 2: unknown constant foo")`
		res := ParseZ3Output(out, "")
		if res.Verdict != VerdictError {
			t.Fatalf("Verdict = %q, want error", res.Verdict)
		}
		if len(res.Diagnostics) != 1 || !strings.Contains(res.Diagnostics[0], "unknown constant foo") {
			t.Fatalf("Diagnostics = %v", res.Diagnostics)
		}
	})
}

// TestFindZ3MissingReturnsUnavailable guards that missing z3 returns ErrZ3Unavailable without downloading.
func TestFindZ3MissingReturnsUnavailable(t *testing.T) {
	m := NewManager(t.TempDir())
	m.LookPath = func(string) (string, error) { return "", errors.New("not found") }

	_, _, err := m.FindZ3(context.Background())
	var unavail *ErrZ3Unavailable
	if !errors.As(err, &unavail) {
		t.Fatalf("expected ErrZ3Unavailable, got %v", err)
	}
	if unavail.InstallHint == "" {
		t.Fatal("expected non-empty install hint")
	}
}

// TestDownloadAndRunFakeZ3 guards the consent-gated archive download, SHA-256 verification,
// extraction into <agentDir>/bin, --version probe, and SMT-LIB 2 Check execution.
func TestDownloadAndRunFakeZ3(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake z3 helper requires unix")
	}

	fakeScript := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "Z3 version 4.13.4 - 64 bit"
  exit 0
fi
input=$(cat)
case "$input" in
  *FORCE_SAT*)
    echo "sat"
    echo "(define-fun status () Int 500)"
    ;;
  *)
    echo "unsat"
    echo "(c1 c2)"
    ;;
esac
`
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	hdr := &zip.FileHeader{Name: "z3-4.13.4-x64-glibc-2.35/bin/z3", Method: zip.Deflate}
	hdr.SetMode(0o755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatalf("CreateHeader: %v", err)
	}
	if _, err := w.Write([]byte(fakeScript)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("Close zip: %v", err)
	}
	zipBytes := zipBuf.Bytes()
	digest := sha256.Sum256(zipBytes)
	digestStr := "sha256:" + hex.EncodeToString(digest[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Z3Prover/z3/releases/latest":
			assetName := "z3-4.13.4" + z3AssetPrefix(runtime.GOOS, runtime.GOARCH)
			if !strings.HasSuffix(assetName, ".zip") {
				assetName += "2.35.zip"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "z3-4.13.4",
				"assets": []map[string]any{{
					"name":                 assetName,
					"browser_download_url": srv.URL + "/download/" + assetName,
					"digest":               digestStr,
				}},
			})
		default:
			_, _ = w.Write(zipBytes)
		}
	}))
	defer srv.Close()

	agentDir := t.TempDir()
	m := NewManager(agentDir)
	m.GitHubAPIBase = srv.URL
	m.HTTPClient = srv.Client()
	m.LookPath = func(string) (string, error) { return "", errors.New("not on PATH") }

	binPath, ver, err := m.DownloadZ3(context.Background())
	if err != nil {
		t.Fatalf("DownloadZ3: %v", err)
	}
	if filepath.Dir(binPath) != filepath.Join(agentDir, "bin") {
		t.Fatalf("binPath = %q, want under %s/bin", binPath, agentDir)
	}
	if !strings.HasPrefix(ver, "Z3 version") {
		t.Fatalf("ver = %q", ver)
	}

	// Subsequent FindZ3 locates the installed local binary without PATH.
	foundPath, _, err := m.FindZ3(context.Background())
	if err != nil || foundPath != binPath {
		t.Fatalf("FindZ3 = (%q, %v), want %q", foundPath, err, binPath)
	}

	// Check UNSAT path.
	res, err := m.Check(context.Background(), "", "(assert false)\n(check-sat)\n(get-unsat-core)", 5*time.Second)
	if err != nil {
		t.Fatalf("Check unsat: %v", err)
	}
	if res.Verdict != VerdictUnsat || res.UnsatCore != "(c1 c2)" {
		t.Fatalf("unexpected unsat result: %+v", res)
	}

	// Check SAT path.
	resSat, err := m.Check(context.Background(), "", "; FORCE_SAT\n(check-sat)\n(get-model)", 5*time.Second)
	if err != nil {
		t.Fatalf("Check sat: %v", err)
	}
	if resSat.Verdict != VerdictSat || !strings.Contains(resSat.Model, "500") {
		t.Fatalf("unexpected sat result: %+v", resSat)
	}

	// Missing (check-sat) is rejected before invoking z3.
	if _, err := m.Check(context.Background(), binPath, "(assert true)", 5*time.Second); err == nil {
		t.Fatal("expected error for script without (check-sat)")
	}
}

func TestDownloadZ3RejectsDigestMismatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix archive fixture")
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Z3Prover/z3/releases/latest":
			assetName := "z3-4.13.4" + z3AssetPrefix(runtime.GOOS, runtime.GOARCH)
			if !strings.HasSuffix(assetName, ".zip") {
				assetName += "2.35.zip"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "z3-4.13.4",
				"assets": []map[string]any{{
					"name":                 assetName,
					"browser_download_url": srv.URL + "/download/" + assetName,
					"digest":               "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				}},
			})
		default:
			_, _ = w.Write([]byte("corrupted"))
		}
	}))
	defer srv.Close()

	m := NewManager(t.TempDir())
	m.GitHubAPIBase = srv.URL
	m.HTTPClient = srv.Client()
	_, _, err := m.DownloadZ3(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
}
