package codingagent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListAllSessionsLiteAndInspectParity(t *testing.T) {
	agentDir := t.TempDir()
	projA := filepath.Join(agentDir, "sessions", "proj-a")
	projB := filepath.Join(agentDir, "sessions", "proj-b")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(path string, lines []string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sessA := filepath.Join(projA, "sess-a.jsonl")
	writeFile(sessA, []string{
		`{"type":"session","id":"id-a","version":3,"cwd":"/work/a","parentSession":"/work/parent.jsonl","timestamp":"2026-01-01T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-01-01T00:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"   "}],"timestamp":1767225601000}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-01-01T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"assistant before user"}],"timestamp":1767225602000}}`,
		`{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-01-01T00:00:03.000Z","message":{"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":"prompt"}],"timestamp":1767225603000}}`,
		`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-01-01T00:00:04.000Z","message":{"role":"toolResult","content":[{"type":"text","text":"tool output ignored"}],"timestamp":1767225604000}}`,
		`{"type":"message","id":"m5","parentId":"m4","timestamp":"2026-01-01T00:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("giant-reply-", 5000) + `"}],"timestamp":1767225605000}}`,
		`{"type":"message","id":"m6","parentId":"m5","timestamp":"2026-01-01T00:00:06.000Z","message":{"role":"user","content":"` + strings.Repeat("second-user-", 3000) + `","timestamp":1767225606000}}`,
		`{"type":"session_info","id":"i1","timestamp":"2026-01-01T00:00:07.000Z","name":"  Alpha Session  "}`,
		`not valid json`,
	})

	sessB := filepath.Join(projB, "sess-b.jsonl")
	writeFile(sessB, []string{
		`{"type":"session","id":"id-b","version":3,"cwd":"/work/b","timestamp":"2026-01-02T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-01-02T00:00:01.000Z","message":{"role":"user","content":"hello B"}}`,
	})

	// Empty-message session should get FirstMessage == "(no messages)".
	sessEmpty := filepath.Join(projA, "sess-empty.jsonl")
	writeFile(sessEmpty, []string{
		`{"type":"session","id":"id-empty","version":3,"cwd":"/work/e","timestamp":"2025-12-31T00:00:00.000Z"}`,
	})

	// Corrupt/invalid sessions that must be dropped by both full and lite listing.
	writeFile(filepath.Join(projA, "headerless.jsonl"), []string{
		`{"type":"message","id":"x","message":{"role":"user","content":"nope"}}`,
	})
	writeFile(filepath.Join(projA, "bad-content-int.jsonl"), []string{
		`{"type":"session","id":"bad-int","version":3,"cwd":"/work/x","timestamp":"2026-01-03T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","message":{"role":"user","content":"ok"}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","content":123}}`,
	})
	writeFile(filepath.Join(projA, "bad-content-null-block.jsonl"), []string{
		`{"type":"session","id":"bad-null","version":3,"cwd":"/work/x","timestamp":"2026-01-03T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","message":{"role":"user","content":"ok"}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"text","text":"hi"},null]}}`,
	})
	writeFile(filepath.Join(projA, "bad-content-escaped.jsonl"), []string{
		`{"type":"session","id":"bad-esc","version":3,"cwd":"/work/x","timestamp":"2026-01-03T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","message":{"role":"user","content":"ok"}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","\u0063ontent":[null]}}`,
	})

	// Run LITE first to verify it never pollutes the full summaryCache.
	lite, err := ListAllSessionsLite(agentDir)
	if err != nil {
		t.Fatalf("ListAllSessionsLite: %v", err)
	}
	full, err := listSessionsAcrossRoot(filepath.Join(agentDir, "sessions"))
	if err != nil {
		t.Fatalf("listSessionsAcrossRoot: %v", err)
	}

	if len(lite) != len(full) || len(lite) != 3 {
		t.Fatalf("len(lite)=%d len(full)=%d, want 3\nlite=%+v\nfull=%+v", len(lite), len(full), lite, full)
	}

	for i := range full {
		if full[i].AllMessagesText == "" && full[i].ID != "id-empty" {
			t.Fatalf("full[%d] (%s) lost AllMessagesText after lite scan", i, full[i].ID)
		}
		if lite[i].AllMessagesText != "" {
			t.Fatalf("lite[%d] (%s) retained AllMessagesText len=%d", i, lite[i].ID, len(lite[i].AllMessagesText))
		}
		want := full[i]
		want.AllMessagesText = ""
		if lite[i] != want {
			t.Fatalf("lite[%d] mismatch:\n got: %+v\nwant: %+v", i, lite[i], want)
		}

		// Per-file InspectSessionFileLite must match ListAllSessionsLite entry exactly.
		inspected, err := InspectSessionFileLite(full[i].Path)
		if err != nil {
			t.Fatalf("InspectSessionFileLite(%s): %v", full[i].Path, err)
		}
		if inspected != want {
			t.Fatalf("InspectSessionFileLite(%s) mismatch:\n got: %+v\nwant: %+v", full[i].Path, inspected, want)
		}
	}

	// Verify lite cache never holds texts slices.
	summaryLiteCache.Lock()
	for path, e := range summaryLiteCache.m {
		if len(e.p.texts) != 0 || !e.p.skipTexts {
			summaryLiteCache.Unlock()
			t.Fatalf("summaryLiteCache[%s] retained texts=%d skipTexts=%v", path, len(e.p.texts), e.p.skipTexts)
		}
	}
	summaryLiteCache.Unlock()

	// Verify full cache never had skipTexts leaked into it.
	summaryCache.Lock()
	for path, e := range summaryCache.m {
		if e.p.skipTexts {
			summaryCache.Unlock()
			t.Fatalf("summaryCache[%s] has skipTexts=true", path)
		}
	}
	summaryCache.Unlock()
}

func TestInspectSessionFileLiteErrors(t *testing.T) {
	dir := t.TempDir()

	if _, err := InspectSessionFileLite(filepath.Join(dir, "missing.jsonl")); err == nil {
		t.Fatal("expected error for missing file")
	}

	headerless := filepath.Join(dir, "headerless.jsonl")
	if err := os.WriteFile(headerless, []byte(`{"type":"message","id":"m1","message":{"role":"user","content":"x"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectSessionFileLite(headerless); err == nil {
		t.Fatal("expected error for headerless file")
	}

	badContent := filepath.Join(dir, "bad-content.jsonl")
	lines := strings.Join([]string{
		`{"type":"session","id":"s1","cwd":"/work","timestamp":"2026-01-01T00:00:00Z"}`,
		`{"type":"message","id":"m1","message":{"role":"user","content":"ok"}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","content":[null]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(badContent, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectSessionFileLite(badContent); err == nil {
		t.Fatal("expected error for corrupt message content")
	}

	empty, err := ListAllSessionsLite(filepath.Join(dir, "no-such-agent-dir"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListAllSessionsLite(missing) = (%+v, %v), want empty nil", empty, err)
	}
}

func TestInspectSessionFileLiteIncrementalAppendAndParallel(t *testing.T) {
	oldMin, oldChunk := parallelScanMinBytes, parallelScanChunkBytes
	parallelScanMinBytes, parallelScanChunkBytes = 256, 128
	t.Cleanup(func() {
		parallelScanMinBytes, parallelScanChunkBytes = oldMin, oldChunk
	})

	path := filepath.Join(t.TempDir(), "big.jsonl")
	initial := []string{
		`{"type":"session","id":"big-id","version":3,"cwd":"/work/big","timestamp":"2026-01-01T00:00:00.000Z"}`,
		`{"type":"message","id":"m1","timestamp":"2026-01-01T00:00:01.000Z","message":{"role":"user","content":"original first","timestamp":1767225601000}}`,
	}
	for i := range 20 {
		initial = append(initial, fmt.Sprintf(`{"type":"message","id":"a%d","timestamp":"2026-01-01T00:00:02.000Z","message":{"role":"assistant","content":"%s","timestamp":%d}}`, i, strings.Repeat("x", 120), 1767225602000+i))
	}
	if err := os.WriteFile(path, []byte(strings.Join(initial, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	info1, err := InspectSessionFileLite(path)
	if err != nil {
		t.Fatalf("first InspectSessionFileLite: %v", err)
	}
	if info1.MessageCount != 21 || info1.FirstMessage != "original first" || info1.AllMessagesText != "" {
		t.Fatalf("unexpected info1: %+v", info1)
	}

	// Append a new user message and rename, with a newer mtime so cache catch-up runs.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	extra := `{"type":"message","id":"m99","timestamp":"2026-01-01T00:05:00.000Z","message":{"role":"user","content":"later user","timestamp":1767225900000}}` + "\n" +
		`{"type":"session_info","id":"i99","timestamp":"2026-01-01T00:05:01.000Z","name":"Appended Name"}` + "\n"
	if _, err := f.WriteString(extra); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(path, future, future)

	info2, err := InspectSessionFileLite(path)
	if err != nil {
		t.Fatalf("second InspectSessionFileLite: %v", err)
	}
	full, err := summarizeSessionFile(path)
	if err != nil {
		t.Fatalf("summarizeSessionFile: %v", err)
	}
	want := full
	want.AllMessagesText = ""
	if info2 != want {
		t.Fatalf("after append mismatch:\n got: %+v\nwant: %+v", info2, want)
	}
	if info2.MessageCount != 22 || info2.Name != "Appended Name" || info2.FirstMessage != "original first" {
		t.Fatalf("unexpected info2: %+v", info2)
	}
}
