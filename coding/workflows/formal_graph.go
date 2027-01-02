package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/smt"
)

// µPi: KAOS / Assume-Guarantee composition graph persisted per session under
// <agentDir>/artifacts/<sessionID>/spec-graph.json (+ spec-graph.md).

const (
	NodeKindComposite = "composite"
	NodeKindFormal    = "formal"
	NodeKindContract  = "contract"
	NodeKindUI        = "ui"
)

// DomainFact captures a verified fact from the existing codebase (Dom in KAOS).
type DomainFact struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Anchor  string `json:"anchor"` // file:line or symbol citation
}

// RecordedSMTCheck stores one harness-executed Z3 check tied to a node (and optionally an edge).
// Only the smt_check tool may append to this list; spec_graph cannot forge solver verdicts.
type RecordedSMTCheck struct {
	ID              string      `json:"id"`
	NodeID          string      `json:"nodeId"`
	EdgeID          string      `json:"edgeId,omitempty"`
	CheckKind       string      `json:"checkKind"` // refinement | compatibility | conflict | ambiguity | invariant | roundtrip_equiv
	Expect          smt.Verdict `json:"expect"`    // unsat | sat
	Verdict         smt.Verdict `json:"verdict"`
	Passed          bool        `json:"passed"`
	Description     string      `json:"description,omitempty"`
	ScriptHash      string      `json:"scriptHash"`
	SMT2            string      `json:"smt2"`
	NodeContentHash string      `json:"nodeContentHash"`
	Model           string      `json:"model,omitempty"`
	UnsatCore       string      `json:"unsatCore,omitempty"`
	Diagnostics     []string    `json:"diagnostics,omitempty"`
	DurationMs      int64       `json:"durationMs"`
	Z3Version       string      `json:"z3Version,omitempty"`
	RecordedAt      time.Time   `json:"recordedAt"`
}

// SpecRoundtripRecord captures the isolated NL <-> Formal roundtrip on one formal leaf.
// Only the formal_roundtrip tool may populate these fields.
type SpecRoundtripRecord struct {
	NodeContentHash     string      `json:"nodeContentHash"`
	BacktranslationText string      `json:"backtranslationText,omitempty"`
	EquivScriptHash     string      `json:"equivScriptHash,omitempty"`
	EquivVerdict        smt.Verdict `json:"equivVerdict,omitempty"`
	EquivPassed         bool        `json:"equivPassed"`
	EquivModel          string      `json:"equivModel,omitempty"`
	UserSignedOff       bool        `json:"userSignedOff"`
	UserFeedback        string      `json:"userFeedback,omitempty"`
	UpdatedAt           time.Time   `json:"updatedAt"`
}

// SpecNode is one node in the KAOS / Assume-Guarantee composition graph.
type SpecNode struct {
	ID          string               `json:"id"`
	ParentID    string               `json:"parentId,omitempty"`
	Title       string               `json:"title"`
	Kind        string               `json:"kind"` // composite | formal | contract | ui
	Assumptions []string             `json:"assumptions,omitempty"`
	Guarantees  []string             `json:"guarantees,omitempty"`
	Files       []string             `json:"files,omitempty"`
	ContentHash string               `json:"contentHash"`
	SMTChecks   []RecordedSMTCheck   `json:"smtChecks,omitempty"`
	Roundtrip   *SpecRoundtripRecord `json:"roundtrip,omitempty"`
}

// SpecEdge is a sibling Assume-Guarantee dependency (FromID's guarantee satisfies ToID's assumption).
type SpecEdge struct {
	ID          string `json:"id"`
	FromID      string `json:"fromId"`
	ToID        string `json:"toId"`
	Description string `json:"description,omitempty"`
	CheckID     string `json:"checkId,omitempty"`
}

// ClarificationRecord logs one solver-gated or scope-gated user decision.
type ClarificationRecord struct {
	ID                 string    `json:"id"`
	TriggerKind        string    `json:"triggerKind"` // smt_gap | smt_ambiguity | smt_conflict | scope_boundary
	CheckID            string    `json:"checkId,omitempty"`
	DomainFactsChecked []string  `json:"domainFactsChecked,omitempty"`
	Scenario           string    `json:"scenario"`
	Question           string    `json:"question"`
	Decision           string    `json:"decision"`
	ViaBranchDiscuss   bool      `json:"viaBranchDiscuss,omitempty"`
	BranchTurns        int       `json:"branchTurns,omitempty"`
	RecordedAt         time.Time `json:"recordedAt"`
}

// FormalDesignGraph is the full persisted KAOS / Assume-Guarantee graph for a session.
type FormalDesignGraph struct {
	Objective      string                `json:"objective,omitempty"`
	DomainFacts    []DomainFact          `json:"domainFacts,omitempty"`
	Nodes          []SpecNode            `json:"nodes,omitempty"`
	Edges          []SpecEdge            `json:"edges,omitempty"`
	Clarifications []ClarificationRecord `json:"clarifications,omitempty"`
	ArtifactPath   string                `json:"artifactPath,omitempty"`
	UpdatedAt      time.Time             `json:"updatedAt"`
}

func isValidNodeKind(kind string) bool {
	switch kind {
	case NodeKindComposite, NodeKindFormal, NodeKindContract, NodeKindUI:
		return true
	default:
		return false
	}
}

func computeSpecNodeHash(n SpecNode) string {
	payload := struct {
		ParentID    string   `json:"parentId"`
		Title       string   `json:"title"`
		Kind        string   `json:"kind"`
		Assumptions []string `json:"assumptions"`
		Guarantees  []string `json:"guarantees"`
	}{
		ParentID:    strings.TrimSpace(n.ParentID),
		Title:       strings.TrimSpace(n.Title),
		Kind:        strings.TrimSpace(n.Kind),
		Assumptions: normalizeStringSlice(n.Assumptions),
		Guarantees:  normalizeStringSlice(n.Guarantees),
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func normalizeStringSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (g *FormalDesignGraph) findNodeIndex(id string) int {
	for i := range g.Nodes {
		if g.Nodes[i].ID == id {
			return i
		}
	}
	return -1
}

func (g *FormalDesignGraph) findEdgeIndex(id string) int {
	for i := range g.Edges {
		if g.Edges[i].ID == id {
			return i
		}
	}
	return -1
}

func (g *FormalDesignGraph) findCheckByID(checkID string) (*RecordedSMTCheck, *SpecNode) {
	for i := range g.Nodes {
		for j := range g.Nodes[i].SMTChecks {
			if g.Nodes[i].SMTChecks[j].ID == checkID {
				return &g.Nodes[i].SMTChecks[j], &g.Nodes[i]
			}
		}
	}
	return nil, nil
}

func (g *FormalDesignGraph) hasParentCycle(nodeID, parentID string) bool {
	if parentID == "" {
		return false
	}
	seen := map[string]bool{nodeID: true}
	cur := parentID
	for cur != "" {
		if seen[cur] {
			return true
		}
		seen[cur] = true
		idx := g.findNodeIndex(cur)
		if idx < 0 {
			return false
		}
		cur = g.Nodes[idx].ParentID
	}
	return false
}

func (g *FormalDesignGraph) childrenOf(parentID string) []SpecNode {
	var out []SpecNode
	for _, n := range g.Nodes {
		if n.ParentID == parentID {
			out = append(out, n)
		}
	}
	return out
}

// ApprovalGaps returns every unmet formal-design readiness condition blocking plan approval.
// requireSignOff controls whether interactive user sign-off on back-translated scenarios is mandatory.
func (g *FormalDesignGraph) ApprovalGaps(requireSignOff bool) []string {
	if g == nil || len(g.Nodes) == 0 {
		return []string{"spec_graph has no nodes; decompose the deliverable into typed nodes via spec_graph first"}
	}
	var gaps []string
	if len(g.DomainFacts) == 0 {
		gaps = append(gaps, "spec_graph has no domain_facts (Dom); record verified codebase facts via spec_graph(set_domain_facts) first")
	}

	nodeByID := make(map[string]SpecNode, len(g.Nodes))
	for _, n := range g.Nodes {
		nodeByID[n.ID] = n
	}

	for _, n := range g.Nodes {
		if n.Kind == NodeKindFormal {
			freshPass := false
			freshFail := false
			for _, chk := range n.SMTChecks {
				if chk.NodeContentHash != n.ContentHash {
					continue
				}
				if chk.Passed {
					freshPass = true
				} else {
					freshFail = true
				}
			}
			if !freshPass {
				gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) has no fresh passing smt_check for current content hash %s", n.ID, n.Title, n.ContentHash))
			}
			if freshFail {
				gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) has an unresolved failing smt_check for current content hash %s", n.ID, n.Title, n.ContentHash))
			}
			if n.Roundtrip == nil || n.Roundtrip.NodeContentHash != n.ContentHash {
				gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) has no fresh spec roundtrip (run formal_roundtrip backtranslate -> check_equivalence -> sign_off)", n.ID, n.Title))
			} else {
				if strings.TrimSpace(n.Roundtrip.BacktranslationText) == "" {
					gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) is missing blind back-translation (formal_roundtrip backtranslate)", n.ID, n.Title))
				}
				if !n.Roundtrip.EquivPassed {
					gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) has not passed SMT roundtrip equivalence (formal_roundtrip check_equivalence)", n.ID, n.Title))
				}
				if requireSignOff && !n.Roundtrip.UserSignedOff {
					gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) has not been signed off by the user (formal_roundtrip sign_off)", n.ID, n.Title))
				}
			}
		}

		if n.Kind == NodeKindComposite {
			children := g.childrenOf(n.ID)
			if len(children) == 0 {
				gaps = append(gaps, fmt.Sprintf("composite node %q (%s) has no child nodes", n.ID, n.Title))
				continue
			}
			hasFormalChild := false
			for _, ch := range children {
				if ch.Kind == NodeKindFormal {
					hasFormalChild = true
					break
				}
			}
			if hasFormalChild {
				refPassed := false
				for _, chk := range n.SMTChecks {
					if chk.CheckKind == "refinement" && chk.NodeContentHash == n.ContentHash && chk.Passed {
						refPassed = true
						break
					}
				}
				if !refPassed {
					gaps = append(gaps, fmt.Sprintf("composite node %q (%s) has formal children but no fresh passing refinement smt_check", n.ID, n.Title))
				}
			}
		}
	}

	for _, e := range g.Edges {
		fromNode, okFrom := nodeByID[e.FromID]
		toNode, okTo := nodeByID[e.ToID]
		if !okFrom || !okTo {
			gaps = append(gaps, fmt.Sprintf("edge %q references missing node (%s -> %s)", e.ID, e.FromID, e.ToID))
			continue
		}
		if fromNode.Kind == NodeKindFormal && toNode.Kind == NodeKindFormal {
			compatPassed := false
			for _, chk := range toNode.SMTChecks {
				if chk.CheckKind == "compatibility" && chk.EdgeID == e.ID && chk.NodeContentHash == toNode.ContentHash && chk.Passed {
					compatPassed = true
					break
				}
			}
			if !compatPassed {
				for _, chk := range fromNode.SMTChecks {
					if chk.CheckKind == "compatibility" && chk.EdgeID == e.ID && chk.NodeContentHash == fromNode.ContentHash && chk.Passed {
						compatPassed = true
						break
					}
				}
			}
			if !compatPassed {
				gaps = append(gaps, fmt.Sprintf("formal edge %q (%s -> %s) has no fresh passing compatibility smt_check", e.ID, e.FromID, e.ToID))
			}
		}
	}

	return gaps
}

func renderSpecGraphMarkdown(g *FormalDesignGraph) string {
	if g == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Formal Composition Graph (KAOS / Assume-Guarantee)\n\n")
	if g.Objective != "" {
		fmt.Fprintf(&b, "**Objective:** %s\n\n", g.Objective)
	}
	if len(g.DomainFacts) > 0 {
		b.WriteString("## Domain Facts (Dom)\n\n")
		for _, f := range g.DomainFacts {
			fmt.Fprintf(&b, "- **%s**: %s (`%s`)\n", f.ID, f.Summary, f.Anchor)
		}
		b.WriteString("\n")
	}
	if len(g.Nodes) > 0 {
		b.WriteString("## Nodes\n\n")
		for _, n := range g.Nodes {
			parent := "root"
			if n.ParentID != "" {
				parent = n.ParentID
			}
			fmt.Fprintf(&b, "### %s — %s [`%s`, parent: `%s`, hash: `%s`]\n", n.ID, n.Title, n.Kind, parent, n.ContentHash)
			if len(n.Files) > 0 {
				fmt.Fprintf(&b, "- **Files:** %s\n", strings.Join(n.Files, ", "))
			}
			if len(n.Assumptions) > 0 {
				b.WriteString("- **Assumptions (A):**\n")
				for _, a := range n.Assumptions {
					fmt.Fprintf(&b, "  - %s\n", a)
				}
			}
			if len(n.Guarantees) > 0 {
				b.WriteString("- **Guarantees (G):**\n")
				for _, gr := range n.Guarantees {
					fmt.Fprintf(&b, "  - %s\n", gr)
				}
			}
			if len(n.SMTChecks) > 0 {
				b.WriteString("- **SMT Checks:**\n")
				for _, chk := range n.SMTChecks {
					fresh := "fresh"
					if chk.NodeContentHash != n.ContentHash {
						fresh = "STALE"
					}
					status := "FAIL"
					if chk.Passed {
						status = "PASS"
					}
					fmt.Fprintf(&b, "  - `%s` (%s): **%s** (verdict=%s, expect=%s, %s)\n", chk.ID, chk.CheckKind, status, chk.Verdict, chk.Expect, fresh)
				}
			}
			if n.Roundtrip != nil {
				fresh := "fresh"
				if n.Roundtrip.NodeContentHash != n.ContentHash {
					fresh = "STALE"
				}
				fmt.Fprintf(&b, "- **Spec Roundtrip (%s):** backtranslated=%v, equivPassed=%v, userSignedOff=%v\n",
					fresh, strings.TrimSpace(n.Roundtrip.BacktranslationText) != "", n.Roundtrip.EquivPassed, n.Roundtrip.UserSignedOff)
			}
			b.WriteString("\n")
		}
	}
	if len(g.Edges) > 0 {
		b.WriteString("## Sibling Assume-Guarantee Edges\n\n")
		for _, e := range g.Edges {
			chk := "undischarged"
			if e.CheckID != "" {
				chk = "check=" + e.CheckID
			}
			fmt.Fprintf(&b, "- **%s**: `%s` -> `%s` (%s) [%s]\n", e.ID, e.FromID, e.ToID, e.Description, chk)
		}
		b.WriteString("\n")
	}
	if len(g.Clarifications) > 0 {
		b.WriteString("## Locked Clarifications\n\n")
		for _, cl := range g.Clarifications {
			fmt.Fprintf(&b, "- **%s** (%s, check=%s): %s -> **%s**\n", cl.ID, cl.TriggerKind, cl.CheckID, cl.Question, cl.Decision)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (c *Controller) ensureFormalGraphLocked() *FormalDesignGraph {
	if c.formalGraph == nil {
		c.formalGraph = &FormalDesignGraph{}
		if c.plan != nil && c.plan.Title != "" {
			c.formalGraph.Objective = c.plan.Title
		}
	}
	return c.formalGraph
}

func (c *Controller) persistFormalGraphLocked() {
	if c.formalGraph == nil {
		return
	}
	c.formalGraph.UpdatedAt = time.Now().UTC()
	jsonPath := c.artifactPath("spec-graph.json")
	mdPath := c.artifactPath("spec-graph.md")
	c.formalGraph.ArtifactPath = jsonPath
	if raw, err := json.MarshalIndent(c.formalGraph, "", "  "); err == nil {
		_ = writeAtomicFile(jsonPath, raw)
	}
	if md := renderSpecGraphMarkdown(c.formalGraph); md != "" {
		_ = writeAtomicFile(mdPath, []byte(md))
	}
}

func (c *Controller) loadFormalGraphFromDiskLocked(dir string) {
	if raw, err := os.ReadFile(dir + "/spec-graph.json"); err == nil {
		var g FormalDesignGraph
		if json.Unmarshal(raw, &g) == nil {
			g.ArtifactPath = dir + "/spec-graph.json"
			c.formalGraph = &g
		}
	}
}

func specGraphTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "spec_graph",
		Label:         "spec_graph",
		Description:   "Build and inspect the session's KAOS / Assume-Guarantee composition graph (domain facts Dom, typed nodes formal/contract/ui/composite, and sibling edges). Editing a node's assumptions or guarantees automatically invalidates stale SMT and roundtrip verdicts.",
		PromptSnippet: "Manage the formal KAOS / Assume-Guarantee composition graph (domain_facts, typed nodes, edges, inspect).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["action"],
			"properties": {
				"action": {
					"type": "string",
					"enum": ["inspect", "set_domain_facts", "upsert_node", "remove_node", "upsert_edge", "remove_edge"],
					"description": "Graph operation to perform."
				},
				"objective": { "type": "string", "description": "Optional top-level deliverable objective." },
				"domain_facts": {
					"type": "array",
					"items": {
						"type": "object",
						"required": ["id", "summary", "anchor"],
						"properties": {
							"id": { "type": "string" },
							"summary": { "type": "string" },
							"anchor": { "type": "string", "description": "file:line or symbol anchor in the codebase." }
						}
					}
				},
				"node": {
					"type": "object",
					"properties": {
						"id": { "type": "string" },
						"parent_id": { "type": "string" },
						"title": { "type": "string" },
						"kind": { "type": "string", "enum": ["composite", "formal", "contract", "ui"] },
						"assumptions": { "type": "array", "items": { "type": "string" } },
						"guarantees": { "type": "array", "items": { "type": "string" } },
						"files": { "type": "array", "items": { "type": "string" } }
					}
				},
				"node_id": { "type": "string", "description": "Node ID to remove (for remove_node)." },
				"edge": {
					"type": "object",
					"properties": {
						"id": { "type": "string" },
						"from_id": { "type": "string" },
						"to_id": { "type": "string" },
						"description": { "type": "string" }
					}
				},
				"edge_id": { "type": "string", "description": "Edge ID to remove (for remove_edge)." }
			}
		}`),
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			var input struct {
				Action      string       `json:"action"`
				Objective   string       `json:"objective"`
				DomainFacts []DomainFact `json:"domain_facts"`
				Node        *struct {
					ID          string   `json:"id"`
					ParentID    string   `json:"parent_id"`
					Title       string   `json:"title"`
					Kind        string   `json:"kind"`
					Assumptions []string `json:"assumptions"`
					Guarantees  []string `json:"guarantees"`
					Files       []string `json:"files"`
				} `json:"node"`
				NodeID string `json:"node_id"`
				Edge   *struct {
					ID          string `json:"id"`
					FromID      string `json:"from_id"`
					ToID        string `json:"to_id"`
					Description string `json:"description"`
				} `json:"edge"`
				EdgeID string `json:"edge_id"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid spec_graph arguments: %w", err)
			}

			ctrl.mu.Lock()
			defer ctrl.mu.Unlock()
			g := ctrl.ensureFormalGraphLocked()
			if strings.TrimSpace(input.Objective) != "" {
				g.Objective = strings.TrimSpace(input.Objective)
			}

			switch input.Action {
			case "inspect":
				gaps := g.ApprovalGaps(ctrl.hasUILocked())
				summary := renderSpecGraphMarkdown(g)
				if len(gaps) > 0 {
					summary += "## Approval Readiness Gaps\n\n"
					for _, gap := range gaps {
						summary += "- " + gap + "\n"
					}
				} else {
					summary += "## Approval Readiness\n\nAll formal composition and roundtrip gates are satisfied.\n"
				}
				return textResult(summary, map[string]any{"graph": g, "gaps": gaps}), nil

			case "set_domain_facts":
				if len(input.DomainFacts) == 0 {
					return extension.AgentToolResult{}, errors.New("domain_facts must not be empty")
				}
				seen := map[string]bool{}
				clean := make([]DomainFact, 0, len(input.DomainFacts))
				for _, f := range input.DomainFacts {
					id := strings.TrimSpace(f.ID)
					sum := strings.TrimSpace(f.Summary)
					anchor := strings.TrimSpace(f.Anchor)
					if id == "" || sum == "" || anchor == "" {
						return extension.AgentToolResult{}, errors.New("each domain fact requires non-empty id, summary, and anchor")
					}
					if seen[id] {
						return extension.AgentToolResult{}, fmt.Errorf("duplicate domain fact id %q", id)
					}
					seen[id] = true
					clean = append(clean, DomainFact{ID: id, Summary: sum, Anchor: anchor})
				}
				g.DomainFacts = clean
				ctrl.persistFormalGraphLocked()
				return textResult(fmt.Sprintf("Recorded %d domain fact(s) in spec-graph.", len(clean)), map[string]any{"domainFacts": clean}), nil

			case "upsert_node":
				if input.Node == nil {
					return extension.AgentToolResult{}, errors.New("node object is required for upsert_node")
				}
				id := strings.TrimSpace(input.Node.ID)
				parentID := strings.TrimSpace(input.Node.ParentID)
				title := strings.TrimSpace(input.Node.Title)
				kind := strings.ToLower(strings.TrimSpace(input.Node.Kind))
				if id == "" || title == "" {
					return extension.AgentToolResult{}, errors.New("node id and title are required")
				}
				if !isValidNodeKind(kind) {
					return extension.AgentToolResult{}, fmt.Errorf("invalid node kind %q (want composite, formal, contract, or ui)", kind)
				}
				if parentID != "" {
					pIdx := g.findNodeIndex(parentID)
					if pIdx < 0 {
						return extension.AgentToolResult{}, fmt.Errorf("parent node %q does not exist", parentID)
					}
					if g.Nodes[pIdx].Kind != NodeKindComposite {
						return extension.AgentToolResult{}, fmt.Errorf("parent node %q has kind %q; only composite nodes may have children", parentID, g.Nodes[pIdx].Kind)
					}
					if g.hasParentCycle(id, parentID) {
						return extension.AgentToolResult{}, fmt.Errorf("setting parent %q for %q creates a cycle", parentID, id)
					}
				}
				guarantees := normalizeStringSlice(input.Node.Guarantees)
				if len(guarantees) == 0 {
					return extension.AgentToolResult{}, fmt.Errorf("node %q must declare at least one guarantee", id)
				}
				if kind != NodeKindComposite && len(g.childrenOf(id)) > 0 {
					return extension.AgentToolResult{}, fmt.Errorf("node %q has child nodes and must remain kind %q", id, NodeKindComposite)
				}
				node := SpecNode{
					ID:          id,
					ParentID:    parentID,
					Title:       title,
					Kind:        kind,
					Assumptions: normalizeStringSlice(input.Node.Assumptions),
					Guarantees:  guarantees,
					Files:       normalizeStringSlice(input.Node.Files),
				}
				node.ContentHash = computeSpecNodeHash(node)

				invalidated := false
				if idx := g.findNodeIndex(id); idx >= 0 {
					prev := g.Nodes[idx]
					node.SMTChecks = prev.SMTChecks
					node.Roundtrip = prev.Roundtrip
					if prev.ContentHash != node.ContentHash && (len(prev.SMTChecks) > 0 || prev.Roundtrip != nil) {
						invalidated = true
					}
					g.Nodes[idx] = node
				} else {
					g.Nodes = append(g.Nodes, node)
				}
				ctrl.persistFormalGraphLocked()
				msg := fmt.Sprintf("Upserted node %q (%s, kind=%s, hash=%s).", node.ID, node.Title, node.Kind, node.ContentHash)
				if invalidated {
					msg += " Content changed: prior SMT checks and roundtrip verdicts on this node are now STALE and must be re-verified."
				}
				return textResult(msg, node), nil

			case "remove_node":
				id := strings.TrimSpace(input.NodeID)
				if id == "" {
					return extension.AgentToolResult{}, errors.New("node_id is required for remove_node")
				}
				idx := g.findNodeIndex(id)
				if idx < 0 {
					return extension.AgentToolResult{}, fmt.Errorf("node %q not found", id)
				}
				if len(g.childrenOf(id)) > 0 {
					return extension.AgentToolResult{}, fmt.Errorf("cannot remove node %q while it still has children", id)
				}
				g.Nodes = slices.Delete(g.Nodes, idx, idx+1)
				keptEdges := g.Edges[:0]
				for _, e := range g.Edges {
					if e.FromID != id && e.ToID != id {
						keptEdges = append(keptEdges, e)
					}
				}
				g.Edges = keptEdges
				ctrl.persistFormalGraphLocked()
				return textResult(fmt.Sprintf("Removed node %q and any incident edges.", id), map[string]any{"removed": id}), nil

			case "upsert_edge":
				if input.Edge == nil {
					return extension.AgentToolResult{}, errors.New("edge object is required for upsert_edge")
				}
				id := strings.TrimSpace(input.Edge.ID)
				fromID := strings.TrimSpace(input.Edge.FromID)
				toID := strings.TrimSpace(input.Edge.ToID)
				desc := strings.TrimSpace(input.Edge.Description)
				if id == "" || fromID == "" || toID == "" {
					return extension.AgentToolResult{}, errors.New("edge id, from_id, and to_id are required")
				}
				if fromID == toID {
					return extension.AgentToolResult{}, errors.New("edge cannot connect a node to itself")
				}
				if g.findNodeIndex(fromID) < 0 {
					return extension.AgentToolResult{}, fmt.Errorf("edge from_id %q does not exist", fromID)
				}
				if g.findNodeIndex(toID) < 0 {
					return extension.AgentToolResult{}, fmt.Errorf("edge to_id %q does not exist", toID)
				}
				edge := SpecEdge{ID: id, FromID: fromID, ToID: toID, Description: desc}
				if idx := g.findEdgeIndex(id); idx >= 0 {
					edge.CheckID = g.Edges[idx].CheckID
					g.Edges[idx] = edge
				} else {
					g.Edges = append(g.Edges, edge)
				}
				ctrl.persistFormalGraphLocked()
				return textResult(fmt.Sprintf("Upserted edge %q (%s -> %s).", edge.ID, edge.FromID, edge.ToID), edge), nil

			case "remove_edge":
				id := strings.TrimSpace(input.EdgeID)
				if id == "" {
					return extension.AgentToolResult{}, errors.New("edge_id is required for remove_edge")
				}
				idx := g.findEdgeIndex(id)
				if idx < 0 {
					return extension.AgentToolResult{}, fmt.Errorf("edge %q not found", id)
				}
				g.Edges = slices.Delete(g.Edges, idx, idx+1)
				ctrl.persistFormalGraphLocked()
				return textResult(fmt.Sprintf("Removed edge %q.", id), map[string]any{"removed": id}), nil

			default:
				return extension.AgentToolResult{}, fmt.Errorf("unknown spec_graph action %q", input.Action)
			}
		},
	}
}

func (c *Controller) hasUILocked() bool {
	return isRealUI(c.lastUI)
}
