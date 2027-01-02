package workflows

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: Persisted Audit Continuity Ledger shared by /swarm, /teamwork, /goal, and /verify
// auditors. Round 1 performs a full frozen-rubric audit; Round 2+ performs a scoped delta
// re-audit over open blockers and new regressions so aggressive safety-aligned models
// converge monotonically instead of spiraling into endless speculative hardening loops.

// AuditFindingEntry records one blocking finding tracked across audit rounds.
type AuditFindingEntry struct {
	ID        string `json:"id"`
	Round     int    `json:"round"`
	ClauseRef string `json:"clauseRef"`
	Evidence  string `json:"evidence"`
	Status    string `json:"status"` // "open" | "resolved"
}

// AuditRoundRecord captures one completed auditor invocation.
type AuditRoundRecord struct {
	Round      int                 `json:"round"`
	AuditorID  string              `json:"auditorId,omitempty"`
	Decision   string              `json:"decision"`
	Summary    string              `json:"summary"`
	DiffHash   string              `json:"diffHash,omitempty"`
	Blocking   []AuditFindingEntry `json:"blocking,omitempty"`
	Advisories []string            `json:"advisories,omitempty"`
	RecordedAt time.Time           `json:"recordedAt"`
}

// AuditLedger persists audit history, open/resolved blockers, and non-blocking advisories.
type AuditLedger struct {
	Scope            string              `json:"scope"`
	NextFindingNum   int                 `json:"nextFindingNum"`
	Rounds           []AuditRoundRecord  `json:"rounds,omitempty"`
	OpenBlockers     []AuditFindingEntry `json:"openBlockers,omitempty"`
	ResolvedBlockers []AuditFindingEntry `json:"resolvedBlockers,omitempty"`
	Advisories       []string            `json:"advisories,omitempty"`
	LastDiffHash     string              `json:"lastDiffHash,omitempty"`
	UpdatedAt        time.Time           `json:"updatedAt"`
}

func loadAuditLedger(path, scope string) *AuditLedger {
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			var l AuditLedger
			if json.Unmarshal(raw, &l) == nil {
				if l.Scope == "" {
					l.Scope = scope
				}
				return &l
			}
		}
	}
	return &AuditLedger{Scope: scope}
}

func saveAuditLedger(path string, ledger *AuditLedger) {
	if path == "" || ledger == nil {
		return
	}
	ledger.UpdatedAt = time.Now().UTC()
	if raw, err := json.MarshalIndent(ledger, "", "  "); err == nil {
		_ = writeAtomicFile(path, raw)
	}
}

// recordAuditRound updates ledger with a judge's verdict and returns the recorded round.
func recordAuditRound(ledger *AuditLedger, auditorID, diffHash string, v *subagents.Verdict) AuditRoundRecord {
	if ledger == nil {
		return AuditRoundRecord{}
	}
	roundNum := len(ledger.Rounds) + 1
	rec := AuditRoundRecord{
		Round:      roundNum,
		AuditorID:  auditorID,
		Decision:   "none",
		DiffHash:   diffHash,
		RecordedAt: time.Now().UTC(),
	}
	if v != nil {
		rec.Decision = v.Decision
		rec.Summary = v.Summary
		rec.Advisories = append([]string(nil), v.AdvisoryFindings...)
	}

	// Merge unique non-blocking advisories so later rounds never promote them to blockers.
	existingAdv := make(map[string]bool, len(ledger.Advisories))
	for _, a := range ledger.Advisories {
		existingAdv[a] = true
	}
	for _, a := range rec.Advisories {
		if !existingAdv[a] {
			ledger.Advisories = append(ledger.Advisories, a)
			existingAdv[a] = true
		}
	}

	if v != nil && v.Passed() {
		for _, ob := range ledger.OpenBlockers {
			ob.Status = "resolved"
			ledger.ResolvedBlockers = append(ledger.ResolvedBlockers, ob)
		}
		ledger.OpenBlockers = nil
	} else if v != nil {
		var nextOpen []AuditFindingEntry
		if len(v.BlockingFindings) > 0 {
			for _, bf := range v.BlockingFindings {
				ledger.NextFindingNum++
				entry := AuditFindingEntry{
					ID:        fmt.Sprintf("F%d", ledger.NextFindingNum),
					Round:     roundNum,
					ClauseRef: bf.ClauseRef,
					Evidence:  bf.Evidence,
					Status:    "open",
				}
				nextOpen = append(nextOpen, entry)
			}
		} else if strings.TrimSpace(v.Summary) != "" {
			ledger.NextFindingNum++
			nextOpen = append(nextOpen, AuditFindingEntry{
				ID:        fmt.Sprintf("F%d", ledger.NextFindingNum),
				Round:     roundNum,
				ClauseRef: "audit_summary",
				Evidence:  strings.TrimSpace(v.Summary),
				Status:    "open",
			})
		}
		// Prior blockers not carried forward in this round are marked resolved.
		for _, prev := range ledger.OpenBlockers {
			stillOpen := false
			for _, cur := range nextOpen {
				if strings.EqualFold(prev.ClauseRef, cur.ClauseRef) && strings.EqualFold(prev.Evidence, cur.Evidence) {
					stillOpen = true
					break
				}
			}
			if !stillOpen {
				prev.Status = "resolved"
				ledger.ResolvedBlockers = append(ledger.ResolvedBlockers, prev)
			}
		}
		rec.Blocking = nextOpen
		ledger.OpenBlockers = nextOpen
	}

	if diffHash != "" {
		ledger.LastDiffHash = diffHash
	}
	ledger.Rounds = append(ledger.Rounds, rec)
	return rec
}

// formatAuditContinuitySection renders the scoped rubric & Round 1 vs Round 2+ delta
// rules that keep auditors aligned with feature intent and monotonically convergent.
func formatAuditContinuitySection(ledger *AuditLedger, frozenRubric string) string {
	var b strings.Builder

	if trimmed := strings.TrimSpace(frozenRubric); trimmed != "" {
		b.WriteString("Frozen Contract / Approved Scope Rubric (sole authoritative acceptance criteria — including any explicit Out of Scope exclusions):\n")
		b.WriteString(trimmed)
		b.WriteString("\n\n")
	}

	roundNum := 1
	if ledger != nil {
		roundNum = len(ledger.Rounds) + 1
	}

	b.WriteString("Audit Alignment & Proportionality Rules (STRICT):\n")
	b.WriteString("1. Audit ONLY against the Frozen Contract / Original Objective and real build/test results — NEVER fail on rhetorical adjectives (e.g. \"complete\", \"immutable\", \"fail-closed\") in a coordinator's summary prose when the frozen contract does not require that extra edge case.\n")
	b.WriteString("2. Every item in blocking_findings MUST cite the exact violated clause_ref from the frozen contract/objective (or \"build/test failure\" / \"regression\").\n")
	b.WriteString("3. Put defense-in-depth hardening, extra DTO strictness, or hostile-provider/adversarial-runtime probes not required by the frozen contract into advisory_findings (non-blocking) — NEVER into blocking_findings. If no blocking findings remain, call verdict with decision \"pass\".\n")

	if ledger != nil && len(ledger.Rounds) > 0 {
		fmt.Fprintf(&b, "\nAudit Continuity — Round %d (DELTA / REGRESSION RE-AUDIT):\n", roundNum)
		b.WriteString("Previous audit round(s) already performed the full rubric audit. Your mandate in Round 2+ is STRICTLY scoped to:\n")
		b.WriteString("  (a) Verify that every Open Blocker listed below has been fixed.\n")
		b.WriteString("  (b) Verify that the fixes introduced no regressions (broken build/tests or breaking an explicit frozen contract clause).\n")
		b.WriteString("DO NOT launch a new open-ended adversarial hunt on already-audited code, and DO NOT promote prior advisories into blocking findings.\n")

		if len(ledger.OpenBlockers) > 0 {
			b.WriteString("\nOpen Blockers from prior round to verify:\n")
			for _, f := range ledger.OpenBlockers {
				fmt.Fprintf(&b, "- %s (Round %d) [%s]: %s\n", f.ID, f.Round, f.ClauseRef, f.Evidence)
			}
		}
		if len(ledger.ResolvedBlockers) > 0 {
			start := 0
			if len(ledger.ResolvedBlockers) > 10 {
				start = len(ledger.ResolvedBlockers) - 10
			}
			b.WriteString("\nAlready-Resolved Blockers (do not re-litigate unless regressed):\n")
			for _, f := range ledger.ResolvedBlockers[start:] {
				fmt.Fprintf(&b, "- %s (Round %d) [%s]: %s\n", f.ID, f.Round, f.ClauseRef, truncateText(f.Evidence, 160))
			}
		}
		if len(ledger.Advisories) > 0 {
			start := 0
			if len(ledger.Advisories) > 10 {
				start = len(ledger.Advisories) - 10
			}
			b.WriteString("\nPrior Non-Blocking Advisories (do NOT promote to blockers):\n")
			for _, a := range ledger.Advisories[start:] {
				fmt.Fprintf(&b, "- %s\n", truncateText(a, 160))
			}
		}
	} else {
		b.WriteString("\nAudit Round 1 (Full Frozen-Rubric Audit): verify every required clause of the frozen contract once thoroughly, separating genuine contract blockers (blocking_findings) from optional hardening (advisory_findings).\n")
	}

	return b.String()
}

// loadSessionPlanRubric reads the session's persisted plan.md (truncated safely) so
// swarm/teamwork/goal auditors can ground their checks in the approved plan's scope and exclusions.
func (c *Controller) loadSessionPlanRubric() string {
	path := c.artifactPath("plan.md")
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > 16000 {
		text = text[:16000] + "\n...[plan.md truncated]..."
	}
	return text
}
