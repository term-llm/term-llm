package gitcommit

import "context"

// Recovery is a server-generated snapshot of a rejected push or a proposed rebase.
// The client refers to a snapshot by operation ID; it cannot supply or change the OIDs.
type Recovery struct {
	State          string         `json:"state"` // behind, review, question, manual, blocked
	Branch         string         `json:"branch"`
	Remote         string         `json:"remote"`
	Target         string         `json:"target"`
	HeadOID        string         `json:"head_oid"`
	RemoteOID      string         `json:"remote_oid"`
	PlanHash       string         `json:"plan_hash"`
	Ahead          int            `json:"ahead"`
	Behind         int            `json:"behind"`
	CandidateOID   string         `json:"candidate_oid,omitempty"`
	SigningPolicy  string         `json:"signing_policy,omitempty"` // digest only, never key or signer settings
	Summary        string         `json:"summary,omitempty"`
	Losses         []string       `json:"losses,omitempty"`
	Question       string         `json:"question,omitempty"`
	QuestionCommit string         `json:"question_commit,omitempty"`
	Hunks          []RecoveryHunk `json:"hunks,omitempty"`
	Tests          string         `json:"tests,omitempty"` // passed, failed, not_run
	TestMessage    string         `json:"test_message,omitempty"`
}

// CanApprove reports whether the reviewed candidate is eligible for publication.
func (r Recovery) CanApprove() bool {
	return r.State == "review" && r.CandidateOID != "" && (r.Tests == "passed" || r.Tests == "not_run")
}

type RecoveryHunk struct {
	ID       string  `json:"id"`
	Path     string  `json:"path"`
	Commit   string  `json:"commit"`
	Base     string  `json:"base"`
	Local    string  `json:"local"`
	Incoming string  `json:"incoming"`
	Before   string  `json:"before,omitempty"`
	After    string  `json:"after,omitempty"`
	Result   *string `json:"result,omitempty"`
}

type RecoveryPrompt struct {
	Subject          string         `json:"subject"`
	Hunks            []RecoveryHunk `json:"hunks"`
	Instruction      string         `json:"instruction,omitempty"`
	PreviousSummary  string         `json:"previous_summary,omitempty"`
	PreviousQuestion string         `json:"previous_question,omitempty"`
}

type RecoveryAnswer struct {
	Summary  string            `json:"summary"`
	Losses   []string          `json:"losses"`
	Question string            `json:"question"`
	Results  map[string]string `json:"results"`
}

type RecoveryOptions struct {
	Instruction string
	Edits       map[string]string
	Resolve     func(context.Context, RecoveryPrompt) (RecoveryAnswer, error)
	Check       func(ctx context.Context, worktree, remoteOID, candidateOID string) (tests, message string)
}
