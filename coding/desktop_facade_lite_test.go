package coding

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

func TestListAllSessionsLiteAndInspectSessionFileLite(t *testing.T) {
	agentDir := t.TempDir()
	cwdA := t.TempDir()
	cwdB := t.TempDir()

	emptyLite, err := ListAllSessionsLite(agentDir)
	if err != nil || len(emptyLite) != 0 {
		t.Fatalf("ListAllSessionsLite(empty) = (%d, %v), want (0, nil)", len(emptyLite), err)
	}

	if _, err := InspectSessionFileLite(filepath.Join(agentDir, "does-not-exist.jsonl")); err == nil {
		t.Fatal("expected InspectSessionFileLite to fail on missing file")
	}

	makePersisted := func(cwd, name, first, reply string) string {
		t.Helper()
		svcs, err := CreateAgentSessionServices(CreateAgentSessionServicesOptions{
			CWD:      cwd,
			AgentDir: agentDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer svcs.Close()
		sm, err := SessionManagerFor(svcs, SessionStartOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sm.AppendSessionInfo(name); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().UnixMilli()
		if _, err := sm.AppendMessage(agent.AgentMessage{
			User: &agent.UserMessage{
				Role:      agent.RoleUser,
				Content:   ai.UserText(first),
				Timestamp: ts,
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := sm.AppendMessage(agent.AgentMessage{
			Assistant: &agent.AssistantMessage{
				Role:       agent.RoleAssistant,
				Provider:   "test",
				ModelID:    "test-model",
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: reply}},
				StopReason: ai.StopReasonStop,
				Timestamp:  ts + 1,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return sm.Path()
	}

	pathA := makePersisted(cwdA, "Session A", "hello from A", strings.Repeat("replyA ", 1000))
	time.Sleep(10 * time.Millisecond)
	pathB := makePersisted(cwdB, "Session B", "hello from B", strings.Repeat("replyB ", 1000))

	// Write a corrupt session file in cwdA's session directory to verify both skip it.
	corruptPath := filepath.Join(filepath.Dir(pathA), "corrupt.jsonl")
	if err := os.WriteFile(corruptPath, []byte(`{"type":"message","id":"bad"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectSessionFileLite(corruptPath); err == nil {
		t.Fatal("expected InspectSessionFileLite to fail on headerless/corrupt file")
	}

	// Call lite BEFORE full to verify lite never degrades ListAllSessions.
	lite, err := ListAllSessionsLite(agentDir)
	if err != nil {
		t.Fatalf("ListAllSessionsLite: %v", err)
	}
	full, err := ListAllSessions(agentDir)
	if err != nil {
		t.Fatalf("ListAllSessions: %v", err)
	}

	if len(lite) != 2 || len(full) != 2 {
		t.Fatalf("len(lite)=%d len(full)=%d, want 2", len(lite), len(full))
	}
	if lite[0].Path != pathB || lite[1].Path != pathA {
		t.Fatalf("unexpected ListAllSessionsLite ordering: %+v", lite)
	}

	for i := range full {
		if full[i].AllMessagesText == "" {
			t.Fatalf("ListAllSessions[%d] missing AllMessagesText after lite call", i)
		}
		if lite[i].AllMessagesText != "" {
			t.Fatalf("ListAllSessionsLite[%d] unexpectedly populated AllMessagesText (len=%d)", i, len(lite[i].AllMessagesText))
		}
		want := full[i]
		want.AllMessagesText = ""
		if lite[i] != want {
			t.Fatalf("metadata mismatch at %d:\n got: %+v\nwant: %+v", i, lite[i], want)
		}

		inspected, err := InspectSessionFileLite(full[i].Path)
		if err != nil {
			t.Fatalf("InspectSessionFileLite(%s): %v", full[i].Path, err)
		}
		if inspected != want {
			t.Fatalf("InspectSessionFileLite(%s) mismatch:\n got: %+v\nwant: %+v", full[i].Path, inspected, want)
		}
	}
}
