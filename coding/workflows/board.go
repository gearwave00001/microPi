package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: shared agent-to-agent and user-to-agent communication board for /teamwork and /swarm.
// Workers, the orchestrator, the root agent, and the user can post structured notes
// (finding, interface, warning, decision, handoff, user) and read them at any time.

const maxBoardNotes = 120

func normalizeBoardNoteKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "finding", "interface", "warning", "decision", "handoff", "claim", "user":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "finding"
	}
}

// activeBoardLocked returns pointers to the active (or most recent) board's notes, counter,
// persist callback, and optional orchestrator notification ID (for teamwork user notes).
// Caller MUST hold c.mu.
func (c *Controller) activeBoardLocked(forWrite bool, kind string) (*[]coding.BoardNote, *int, func(), string) {
	switch {
	case c.activeMode == "teamwork" && c.teamwork != nil:
		orch := ""
		if forWrite {
			c.teamwork.lastProgress = time.Now()
			if kind == "user" && c.teamwork.snap.Active {
				orch = c.teamwork.snap.OrchestratorID
			}
		}
		return &c.teamwork.snap.BoardNotes, &c.teamwork.nextBoardNoteNum, c.persistTeamworkLocked, orch
	case c.activeMode == "swarm" && c.swarm != nil:
		return &c.swarm.board.BoardNotes, &c.swarm.nextBoardNoteNum, c.persistSwarmLocked, ""
	case c.teamwork != nil && (c.teamwork.snap.Active || !forWrite):
		orch := ""
		if forWrite {
			c.teamwork.lastProgress = time.Now()
			if kind == "user" {
				orch = c.teamwork.snap.OrchestratorID
			}
		}
		return &c.teamwork.snap.BoardNotes, &c.teamwork.nextBoardNoteNum, c.persistTeamworkLocked, orch
	case c.swarm != nil && (c.swarm.board.Active || !forWrite):
		return &c.swarm.board.BoardNotes, &c.swarm.nextBoardNoteNum, c.persistSwarmLocked, ""
	default:
		return nil, nil, nil, ""
	}
}

func maxBoardNoteNum(notes []coding.BoardNote) int {
	maxN := len(notes)
	for _, n := range notes {
		id := strings.TrimSpace(n.ID)
		if len(id) > 1 && (id[0] == 'N' || id[0] == 'n') {
			if v, err := strconv.Atoi(id[1:]); err == nil && v > maxN {
				maxN = v
			}
		}
	}
	return maxN
}

// postBoardNote appends a note to the active /teamwork or /swarm board, persists it, and notifies subscribers.
func (c *Controller) postBoardNote(kind, topic, body, author string) (coding.BoardNote, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return coding.BoardNote{}, errors.New("board note body must not be empty")
	}
	topic = strings.TrimSpace(topic)
	if topic == "" {
		topic = "General"
	}
	author = strings.TrimSpace(author)
	if author == "" {
		author = "root"
	}
	k := normalizeBoardNoteKind(kind)

	c.mu.Lock()
	target, counter, persist, notifyOrchID := c.activeBoardLocked(true, k)
	if target == nil {
		c.mu.Unlock()
		return coding.BoardNote{}, errors.New("no active /teamwork or /swarm board")
	}

	if min := maxBoardNoteNum(*target); *counter < min {
		*counter = min
	}
	*counter++
	note := coding.BoardNote{
		ID:        fmt.Sprintf("N%d", *counter),
		Kind:      k,
		Topic:     topic,
		Body:      body,
		Author:    author,
		CreatedAt: time.Now().UTC(),
	}
	*target = append(*target, note)
	if len(*target) > maxBoardNotes {
		// Evict oldest non-claim notes first (never the just-appended note) so active ownership claims
		// are preserved without silently dropping the note being posted right now.
		excess := len(*target) - maxBoardNotes
		lastIdx := len(*target) - 1
		trimmed := make([]coding.BoardNote, 0, maxBoardNotes)
		for i, existing := range *target {
			if i < lastIdx && excess > 0 && !strings.EqualFold(existing.Kind, "claim") {
				excess--
				continue
			}
			trimmed = append(trimmed, existing)
		}
		if len(trimmed) > maxBoardNotes {
			trimmed = trimmed[len(trimmed)-maxBoardNotes:]
		}
		*target = trimmed
	}
	persist()
	c.mu.Unlock()

	c.notify()

	// When the user posts a direction on an active /teamwork board, also deliver it to the orchestrator.
	if notifyOrchID != "" && c.sess != nil {
		if mgr := subagents.ForSession(c.sess); mgr != nil {
			_, _ = mgr.SendMessage("root", notifyOrchID, fmt.Sprintf("[User posted to Shared Board — %s]: %s", topic, body))
		}
	}
	return note, nil
}

// editBoardNote updates an existing note in-place on the active board (SMAT Table 7: Edit).
// Any peer can keep a note current, even after its original author retires.
func (c *Controller) editBoardNote(id, kind, topic, body, editor string) (coding.BoardNote, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return coding.BoardNote{}, errors.New("board note id is required")
	}
	body = strings.TrimSpace(body)
	topic = strings.TrimSpace(topic)
	kind = strings.TrimSpace(kind)
	if body == "" && topic == "" && kind == "" {
		return coding.BoardNote{}, errors.New("at least one of kind, topic, or body must be provided")
	}

	c.mu.Lock()
	target, _, persist, _ := c.activeBoardLocked(true, "")
	if target == nil {
		c.mu.Unlock()
		return coding.BoardNote{}, errors.New("no active /teamwork or /swarm board")
	}
	for i := range *target {
		if strings.EqualFold((*target)[i].ID, id) {
			if kind != "" {
				nextKind := normalizeBoardNoteKind(kind)
				// Prevent converting another author's non-claim note into a claim, which would
				// attribute the new claim to the original (possibly retired) author instead of the editor.
				if strings.EqualFold(nextKind, "claim") && !strings.EqualFold((*target)[i].Kind, "claim") &&
					editor != "" && !strings.EqualFold(strings.TrimSpace((*target)[i].Author), strings.TrimSpace(editor)) {
					c.mu.Unlock()
					return coding.BoardNote{}, fmt.Errorf("cannot convert %s's %s note %s into a claim; post your own claim with board_post(kind: \"claim\")", (*target)[i].Author, (*target)[i].Kind, (*target)[i].ID)
				}
				(*target)[i].Kind = nextKind
			}
			if topic != "" {
				(*target)[i].Topic = topic
			}
			if body != "" {
				(*target)[i].Body = body
			}
			// Preserve original Author so claim ownership and provenance are never silently transferred.
			updated := (*target)[i]
			persist()
			c.mu.Unlock()
			c.notify()
			return updated, nil
		}
	}
	c.mu.Unlock()
	return coding.BoardNote{}, fmt.Errorf("board note %q not found", id)
}

// deleteBoardNote removes a duplicate or stale note from the active board (SMAT Table 7: Delete).
func (c *Controller) deleteBoardNote(id string) (coding.BoardNote, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return coding.BoardNote{}, errors.New("board note id is required")
	}
	c.mu.Lock()
	target, _, persist, _ := c.activeBoardLocked(true, "")
	if target == nil {
		c.mu.Unlock()
		return coding.BoardNote{}, errors.New("no active /teamwork or /swarm board")
	}
	for i := range *target {
		if strings.EqualFold((*target)[i].ID, id) {
			removed := (*target)[i]
			*target = append((*target)[:i], (*target)[i+1:]...)
			persist()
			c.mu.Unlock()
			c.notify()
			return removed, nil
		}
	}
	c.mu.Unlock()
	return coding.BoardNote{}, fmt.Errorf("board note %q not found", id)
}

// releaseBoardClaimsByAuthorLocked deletes all open "claim" notes authored by any of authors.
// Caller must hold c.mu.
func (c *Controller) releaseBoardClaimsByAuthorLocked(authors ...string) int {
	matchSet := make(map[string]bool, len(authors))
	for _, a := range authors {
		if norm := strings.ToLower(strings.TrimSpace(a)); norm != "" {
			matchSet[norm] = true
		}
	}
	if len(matchSet) == 0 {
		return 0
	}
	target, _, persist, _ := c.activeBoardLocked(true, "")
	if target == nil {
		return 0
	}
	kept := make([]coding.BoardNote, 0, len(*target))
	removed := 0
	for _, n := range *target {
		if strings.EqualFold(n.Kind, "claim") && matchSet[strings.ToLower(strings.TrimSpace(n.Author))] {
			removed++
			continue
		}
		kept = append(kept, n)
	}
	if removed > 0 {
		*target = kept
		persist()
	}
	return removed
}

// releaseBoardClaimsByAuthor deletes all open "claim" notes authored by peerID/author
// when a SMAT peer retires (SMAT Table 6: Retire releases open claims).
func (c *Controller) releaseBoardClaimsByAuthor(authors ...string) int {
	c.mu.Lock()
	removed := c.releaseBoardClaimsByAuthorLocked(authors...)
	c.mu.Unlock()
	if removed > 0 {
		c.notify()
	}
	return removed
}

// searchBoardNotes performs case-insensitive keyword search + optional kind filtering
// over the active board (SMAT Table 7: Search).
func (c *Controller) searchBoardNotes(query, kindFilter string, limit int) []coding.BoardNote {
	c.mu.Lock()
	target, _, _, _ := c.activeBoardLocked(false, "")
	if target == nil || len(*target) == 0 {
		c.mu.Unlock()
		return nil
	}
	src := slices.Clone(*target)
	c.mu.Unlock()

	kindFilter = strings.ToLower(strings.TrimSpace(kindFilter))
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	var exactAll []coding.BoardNote
	var anyTerm []coding.BoardNote
	for _, n := range src {
		if kindFilter != "" && strings.ToLower(n.Kind) != kindFilter {
			continue
		}
		if len(terms) == 0 {
			exactAll = append(exactAll, n)
			continue
		}
		hay := strings.ToLower(n.ID + " " + n.Kind + " " + n.Topic + " " + n.Author + " " + n.Body)
		allMatched := true
		someMatched := false
		for _, term := range terms {
			if strings.Contains(hay, term) {
				someMatched = true
			} else {
				allMatched = false
			}
		}
		if allMatched {
			exactAll = append(exactAll, n)
		} else if someMatched {
			anyTerm = append(anyTerm, n)
		}
	}
	out := exactAll
	if len(out) == 0 {
		out = anyTerm
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// readBoardNotes returns a filtered copy of notes from the active (or most recent) /teamwork or /swarm board.
func (c *Controller) readBoardNotes(kindFilter, topicFilter string, limit int) []coding.BoardNote {
	c.mu.Lock()
	target, _, _, _ := c.activeBoardLocked(false, "")
	if target == nil || len(*target) == 0 {
		c.mu.Unlock()
		return nil
	}
	src := slices.Clone(*target)
	c.mu.Unlock()

	kindFilter = strings.ToLower(strings.TrimSpace(kindFilter))
	topicFilter = strings.ToLower(strings.TrimSpace(topicFilter))
	out := make([]coding.BoardNote, 0, len(src))
	for _, n := range src {
		if kindFilter != "" && strings.ToLower(n.Kind) != kindFilter {
			continue
		}
		if topicFilter != "" && !strings.Contains(strings.ToLower(n.Topic), topicFilter) && !strings.Contains(strings.ToLower(n.Body), topicFilter) {
			continue
		}
		out = append(out, n)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return slices.Clone(out)
}

// formatBoardNotesContext renders recent shared board notes as a compact XML-tagged context block for workers/auditors.
func formatBoardNotesContext(notes []coding.BoardNote, maxItems int) string {
	if len(notes) == 0 {
		return ""
	}
	if maxItems > 0 && len(notes) > maxItems {
		notes = notes[len(notes)-maxItems:]
	}
	var b strings.Builder
	b.WriteString("<shared_board>\n")
	for _, n := range notes {
		if n.ID != "" {
			fmt.Fprintf(&b, "- [%s | %s | %s | @%s]: %s\n", n.ID, strings.ToUpper(n.Kind), n.Topic, n.Author, n.Body)
		} else {
			fmt.Fprintf(&b, "- [%s | %s | @%s]: %s\n", strings.ToUpper(n.Kind), n.Topic, n.Author, n.Body)
		}
	}
	b.WriteString("</shared_board>")
	return b.String()
}

func (c *Controller) makeBoardPostTool(author string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_post",
		Label:         "board_post",
		Description:   "Post a structured note to the shared /teamwork or /swarm agent communication board so peer workers, the orchestrator, and the user can coordinate findings, API contracts, warnings, decisions, or handoffs.",
		PromptSnippet: "Post a finding, interface contract, warning, decision, or handoff to the shared agent board.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff", "claim"], "description": "Category of the board note ('claim' declares active ownership of a module/task)." },
				"topic": { "type": "string", "description": "Short topic or component name (e.g. 'API Contract', 'Auth', 'Blocker')." },
				"body": { "type": "string", "description": "Concise note content for peer agents and the user." }
			},
			"required": ["topic", "body"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			if c.isSwarmPeerRetired(author) {
				return extension.AgentToolResult{}, fmt.Errorf("board_post rejected: peer %s has already retired", author)
			}
			var input struct {
				Kind  string `json:"kind"`
				Topic string `json:"topic"`
				Body  string `json:"body"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid board_post arguments: %w", err)
			}
			note, err := c.postBoardNote(input.Kind, input.Topic, input.Body, author)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return textResult(fmt.Sprintf("Posted note %s [%s | %s] to shared board.", note.ID, note.Kind, note.Topic), note), nil
		},
	}
}

func (c *Controller) makeBoardReadTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_read",
		Label:         "board_read",
		Description:   "Read notes posted by peer agents, the orchestrator, or the user on the shared /teamwork or /swarm communication board.",
		PromptSnippet: "Read shared notes posted by peer agents and the user.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff", "claim", "user"], "description": "Optional kind filter." },
				"topic": { "type": "string", "description": "Optional substring filter on topic or body." },
				"limit": { "type": "integer", "minimum": 1, "description": "Optional max number of most-recent notes to return (default 30)." }
			}
		}`),
		ExecutionMode: "parallel",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Kind  string `json:"kind"`
				Topic string `json:"topic"`
				Limit int    `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &input); err != nil {
					return extension.AgentToolResult{}, fmt.Errorf("invalid board_read arguments: %w", err)
				}
			}
			if input.Limit <= 0 {
				input.Limit = 30
			}
			notes := c.readBoardNotes(input.Kind, input.Topic, input.Limit)
			if len(notes) == 0 {
				return textResult("(shared board has no matching notes yet)", map[string]any{"notes": []coding.BoardNote{}}), nil
			}
			return textResult(formatBoardNotesContext(notes, input.Limit)+"\n\n"+marshalJSON(notes), map[string]any{"notes": notes}), nil
		},
	}
}

func (c *Controller) makeBoardSearchTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_search",
		Label:         "board_search",
		Description:   "Search the shared team board by keywords and optional kind (finding, interface, warning, decision, handoff, claim, user) to pull only relevant notes into context.",
		PromptSnippet: "Search shared board notes by keyword or kind.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": { "type": "string", "description": "Space-separated search keywords (case-insensitive)." },
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff", "claim", "user"], "description": "Optional kind filter." },
				"limit": { "type": "integer", "minimum": 1, "description": "Optional max matches to return (default 20)." }
			}
		}`),
		ExecutionMode: "parallel",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Query string `json:"query"`
				Kind  string `json:"kind"`
				Limit int    `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &input); err != nil {
					return extension.AgentToolResult{}, fmt.Errorf("invalid board_search arguments: %w", err)
				}
			}
			if input.Limit <= 0 {
				input.Limit = 20
			}
			notes := c.searchBoardNotes(input.Query, input.Kind, input.Limit)
			if len(notes) == 0 {
				return textResult("(no matching notes on shared board)", map[string]any{"notes": []coding.BoardNote{}}), nil
			}
			return textResult(formatBoardNotesContext(notes, input.Limit)+"\n\n"+marshalJSON(notes), map[string]any{"notes": notes}), nil
		},
	}
}

func (c *Controller) makeBoardEditTool(editor string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_edit",
		Label:         "board_edit",
		Description:   "Revise an existing note on the shared board in place by ID (e.g. N1) to keep findings, contracts, or claims current even after the original author retires.",
		PromptSnippet: "Edit an existing shared board note in place by ID.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": { "type": "string", "description": "Note ID to edit (e.g. 'N1')." },
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff", "claim"], "description": "Optional updated category." },
				"topic": { "type": "string", "description": "Optional updated topic." },
				"body": { "type": "string", "description": "Updated note content." }
			},
			"required": ["id"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			if c.isSwarmPeerRetired(editor) {
				return extension.AgentToolResult{}, fmt.Errorf("board_edit rejected: peer %s has already retired", editor)
			}
			var input struct {
				ID    string `json:"id"`
				Kind  string `json:"kind"`
				Topic string `json:"topic"`
				Body  string `json:"body"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid board_edit arguments: %w", err)
			}
			note, err := c.editBoardNote(input.ID, input.Kind, input.Topic, input.Body, editor)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return textResult(fmt.Sprintf("Updated board note %s [%s | %s].", note.ID, note.Kind, note.Topic), note), nil
		},
	}
}

func (c *Controller) makeBoardDeleteTool(actor string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_delete",
		Label:         "board_delete",
		Description:   "Delete a duplicate, resolved, or stale note from the shared board by ID (e.g. N1) so peers do not read outdated noise.",
		PromptSnippet: "Delete a stale or duplicate shared board note by ID.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": { "type": "string", "description": "Note ID to delete (e.g. 'N1')." }
			},
			"required": ["id"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			if c.isSwarmPeerRetired(actor) {
				return extension.AgentToolResult{}, fmt.Errorf("board_delete rejected: peer %s has already retired", actor)
			}
			var input struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid board_delete arguments: %w", err)
			}
			removed, err := c.deleteBoardNote(input.ID)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return textResult(fmt.Sprintf("Deleted board note %s [%s | %s].", removed.ID, removed.Kind, removed.Topic), removed), nil
		},
	}
}

func boardSearchRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardSearchTool()
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardSearchTool().Execute(ctx, id, args, upd)
	}
	return def
}

func boardEditRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardEditTool("root")
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardEditTool("root").Execute(ctx, id, args, upd)
	}
	return def
}

func boardDeleteRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardDeleteTool("root")
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardDeleteTool("root").Execute(ctx, id, args, upd)
	}
	return def
}

func boardPostRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardPostTool("root")
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardPostTool("root").Execute(ctx, id, args, upd)
	}
	return def
}

func boardReadRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardReadTool()
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardReadTool().Execute(ctx, id, args, upd)
	}
	return def
}
