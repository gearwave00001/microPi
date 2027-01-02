package extension

import "context"

// µPi: BranchDiscussUIContext opens a /btw-style read-only side-conversation overlay
// to explore an ambiguity openly with the user, then summarizes the agreed requirements
// back to the calling tool as its response.

// BranchDiscussTurn records one turn from an interactive branch discussion.
type BranchDiscussTurn struct {
	Role string `json:"role"` // "user" | "assistant"
	Text string `json:"text"`
}

// BranchDiscussRequest configures a /btw-style branch discussion overlay.
type BranchDiscussRequest struct {
	Title           string `json:"title,omitempty"`
	Topic           string `json:"topic"`
	Context         string `json:"context,omitempty"`
	InitialMessage  string `json:"initialMessage,omitempty"`
	SummarizePrompt string `json:"summarizePrompt,omitempty"`
}

// BranchDiscussResponse carries the distilled requirements summary and transcript
// returned once the user finishes the branch discussion.
type BranchDiscussResponse struct {
	Cancelled  bool                `json:"cancelled,omitempty"`
	Turns      int                 `json:"turns,omitempty"`
	Summary    string              `json:"summary,omitempty"`
	Transcript []BranchDiscussTurn `json:"transcript,omitempty"`
}

// BranchDiscussUIContext is an optional UIContext extension implemented by hosts that
// can run an interactive /btw-style branch discussion and summarize its conclusion.
type BranchDiscussUIContext interface {
	BranchDiscuss(ctx context.Context, req BranchDiscussRequest) (BranchDiscussResponse, error)
}
