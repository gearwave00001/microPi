package workflows

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
)

func TestUpdateStepsToolAndStatusPill(t *testing.T) {
	_, ctx, ctrl := autoresearchToolSetup(t, "")
	pi := extensiontest.NewFake()
	tool := updateStepsTool(pi)

	// Rejects empty list and invalid status.
	if _, err := tool.Execute(ctx, "c1", json.RawMessage(`{"steps":[]}`), nil); err == nil {
		t.Fatal("expected error for empty steps")
	}
	if _, err := tool.Execute(ctx, "c2", json.RawMessage(`{"steps":[{"title":"Step 1","status":"bogus"}]}`), nil); err == nil {
		t.Fatal("expected error for invalid step status")
	}

	// Valid replacement populates Snapshot().Steps and formatStatusPill.
	if _, err := tool.Execute(ctx, "c3", json.RawMessage(`{"steps":[{"title":"Read code","status":"done"},{"title":"Implement fix","status":"in_progress"},{"title":"Run tests","status":"pending"}]}`), nil); err != nil {
		t.Fatalf("update_steps failed: %v", err)
	}
	snap := ctrl.Snapshot()
	if len(snap.Steps) != 3 {
		t.Fatalf("snap.Steps len = %d, want 3", len(snap.Steps))
	}
	if snap.Steps[0].Title != "Read code" || snap.Steps[0].Status != "done" || snap.Steps[1].Status != "in_progress" {
		t.Fatalf("unexpected snap.Steps: %+v", snap.Steps)
	}
	if pill := formatStatusPill(snap); !strings.Contains(pill, "steps 1/3") {
		t.Fatalf("formatStatusPill = %q, want substring %q", pill, "steps 1/3")
	}

	// Mutating returned snapshot slice does not alias Controller.steps.
	snap.Steps[0].Status = "failed"
	if got := ctrl.Snapshot().Steps[0].Status; got != "done" {
		t.Fatalf("Snapshot().Steps aliased internal state: got %q, want %q", got, "done")
	}

	// Action "read" returns the formatted live checklist without modifying state.
	readRes, err := tool.Execute(ctx, "c4", json.RawMessage(`{"action":"read"}`), nil)
	if err != nil {
		t.Fatalf("update_steps read failed: %v", err)
	}
	readText := toolResultText(readRes)
	if !strings.Contains(readText, "Steps (1/3 complete):") || !strings.Contains(readText, "[x] 1. Read code") || !strings.Contains(readText, "[>] 2. Implement fix") {
		t.Fatalf("unexpected read output: %q", readText)
	}

	// Todo-style aliases (todos, content, completed, cancelled, active) pass PrepareArguments + JSON schema validation and echo back.
	rawAlias := json.RawMessage(`{"todos":[{"content":"Audit","status":"completed"},{"task":"Patch","status":"active"},{"title":"Old","status":"cancelled"}]}`)
	prepared, err := tool.PrepareArguments(rawAlias)
	if err != nil {
		t.Fatalf("PrepareArguments failed: %v", err)
	}
	if _, err := ai.ValidateToolArgumentsJSON(tool.Name, tool.Parameters, prepared); err != nil {
		t.Fatalf("prepared alias args failed schema validation: %v (prepared=%s)", err, string(prepared))
	}
	aliasRes, err := tool.Execute(ctx, "c5", prepared, nil)
	if err != nil {
		t.Fatalf("update_steps todo aliases failed: %v", err)
	}
	aliasText := toolResultText(aliasRes)
	if !strings.Contains(aliasText, "Updated Steps (2/3 complete):") || !strings.Contains(aliasText, "[-] 3. Old") {
		t.Fatalf("unexpected alias output: %q", aliasText)
	}
	snap2 := ctrl.Snapshot()
	if len(snap2.Steps) != 3 || snap2.Steps[0].Status != "done" || snap2.Steps[1].Status != "in_progress" || snap2.Steps[2].Status != "skipped" {
		t.Fatalf("unexpected normalized steps: %+v", snap2.Steps)
	}
}
