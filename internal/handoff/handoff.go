// Package handoff lands a finished run on its board card.
//
// It composes the three things a handoff needs: the workspace's mapping from
// the cluster, a credential, and a board adapter. The run workflow calls it
// through one activity, so the workflow never learns about GitHub, Secrets, or
// installation tokens.
//
// Every mutation is treated as unconfirmed until the adapter reads the card
// back, because no tracker offers a conditional write or an idempotency key.
package handoff

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
)

// ProviderGitHub is the only provider this slice supports.
const ProviderGitHub = "github"

// ErrPermanent marks a failure a retry cannot fix: configuration nobody has
// created yet, a card or column the board does not have, or a mutation the
// board did not confirm. The activity turns it into a non-retryable Temporal
// error, so a run records the observation instead of retrying for minutes.
var ErrPermanent = errors.New("handoff: permanent failure")

// Mapping is a workspace's board mapping pinned at create. A run carries it so
// a merge during the run cannot land the card on another project or column.
type Mapping struct {
	ProjectNumber string
	SuccessColumn string
	FailureColumn string
}

// Column returns the column a run in status should land in.
func (m Mapping) Column(status string) string {
	if status == "succeeded" {
		return m.SuccessColumn
	}
	return m.FailureColumn
}

// Request is one handoff.
type Request struct {
	// WorkspaceID selects the Secret and, in fallback mode, the ConfigMap.
	WorkspaceID string
	// Provider names the tracker. Only github is supported in this slice.
	Provider string
	// Ref is the card the run was created for.
	Ref board.ItemRef
	// Status is the run's terminal status.
	Status string
	// RunID is the run's id. It is the marker a retried comment looks for.
	RunID string
	// BudgetUSD is what the run was allowed to spend.
	BudgetUSD float64
	// Mapping is the mapping pinned into the run at create. Nil means the run
	// predates pinning, and the handoff falls back to the workspace's
	// ConfigMap for one release.
	Mapping *Mapping
	// Artifact is the run's own output for the comment. Handoff fills it from
	// the pod log; a zero value records that no output was attached.
	Artifact Artifact
	// Coding marks a run that implements a card and may open a pull request.
	// It changes the "no pull request" sentence, not the move or the marker.
	Coding bool
	// Outcome is the wrapper's structured failure/success marker, when one
	// was parsed. A failed outcome names the stage and bounded reason in the
	// card comment.
	Outcome *RunOutcome
	// Verification is the verifier's structured result when a verify run
	// produced one. Verifier toggles the identity lines in the comment.
	Verification  *Verification
	VerifierAgent string
	VerifierModel string
	VerifierImage string
	TargetRunID   string
	TargetCommit  string
	// Lessons are the traceability refs for the lessons the run cited. The
	// workflow carries them so the comment names each id and reviewer.
	Lessons []lesson.LessonRef
	// PullRequest is the draft pull request the run opened, when one exists.
	// It is read back from the wrapper's marker by the workflow.
	PullRequest *PullRequest
	// TargetPullRequest is the pull request a verify run checked. Required
	// checks are evaluated against it when set.
	TargetPullRequest *PullRequest
	// Repository is the run's resolved owner/name repository, used to look up
	// required check statuses when the PR URL does not name one.
	Repository string
	// RequiredChecks are the workspace's declared GitHub check names pinned at
	// create. Empty omits the readiness line from the card comment.
	RequiredChecks []string
	// RequiredChecksReadiness is filled by Handoff for the comment. Callers do
	// not set it; Body reads it when rendering the readiness line.
	RequiredChecksReadiness *checkstatus.Readiness
	// EvidenceRouting is filled by Handoff when verification or required-check
	// evidence routes a succeeded verify run to the failure/rework column.
	EvidenceRouting string
	// StartedColumn is the column the card was in when the run started, which
	// is the stage the run served. Empty for a run that does not serve a card
	// stage, such as a public create or a child run.
	//
	// A card still there is the run's to move. A card somewhere else has been
	// moved by a person while the run was live, and that move wins: the handoff
	// records the intent and moves nothing, so a slow run cannot drag a card
	// back out of the review a person put it in.
	StartedColumn string
	// HumanColumns are the squad's human stage columns pinned at create. A
	// handoff never moves a card out of one, whatever the run was created with:
	// a person decides when a card leaves a human stage, so the platform's own
	// move can never be the delivery a gate reads as an approval. A public
	// create and a child run carry no started column; this is what keeps them
	// out of a gate column too.
	HumanColumns []string
	// KeptColumn is the column the handoff found the card in when it declined
	// to move it. Handoff fills it; a caller does not set it.
	KeptColumn string
	// KeptAtHuman reports that the card was kept because it sits at a human
	// stage column, not because a person moved it away from its started
	// column. Handoff fills it.
	KeptAtHuman bool
	// CardKey, ClaimID and FencingToken fence the board writes and the handoff
	// decision. Empty/zero means a run created before the card claim existed.
	CardKey      string
	ClaimID      string
	FencingToken int64
	// OccurredAt is the workflow's deterministic terminal time. A retried
	// handoff uses the same instant, so its decision entry keeps the same
	// digest. Zero falls back to the activity's clock for direct callers.
	OccurredAt time.Time
}

// Outcome records what the handoff did, for the workflow log and for tests.
type Outcome struct {
	// Column is the column the run asked the card to be in.
	Column string
	// Moved reports whether a move was attempted.
	Moved bool
	// Commented reports whether a comment was attempted.
	Commented bool
	// Kept reports that the handoff left the card where it found it: either a
	// person moved it away from the column the run started in, or it sits at a
	// human stage column the handoff never moves a card out of.
	Kept bool
	// KeptAtHuman reports that the card was kept because it sits at a human
	// stage column.
	KeptAtHuman bool
	// Found is the column the card was in when the handoff read it.
	Found string
}

// humanColumn reports whether column is one of the workspace's human stage
// columns. Comparison is on the trimmed display name the board reports, which
// is what the squad's stage list names and what the handoff read back.
func humanColumn(columns []string, column string) bool {
	column = strings.TrimSpace(column)
	if column == "" {
		return false
	}
	for _, candidate := range columns {
		if strings.TrimSpace(candidate) == column {
			return true
		}
	}
	return false
}

// HandoffDecisions is the ledger seam the handoff uses.
type HandoffDecisions interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

// Tokens turns a workspace's credentials into a usable token.
type Tokens interface {
	Token(ctx context.Context, creds githubapp.Credentials) (string, error)
}

// CheckStatusReader reads observed check_run statuses for a repository head.
type CheckStatusReader interface {
	List(ctx context.Context, repository, headSHA string) ([]checkstatus.Check, error)
}

// Service performs handoffs. Its fields are interfaces so the workflow tests
// can replace every dependency.
type Service struct {
	// Configs is the deprecated per-workspace ConfigMap reader. It is used
	// only for a run with no pinned mapping, for one release.
	Configs boardconfig.Provider
	// Secrets reads the workspace's board Secret. A pinned mapping needs only
	// this, so the ConfigMap can disappear after the migration.
	Secrets boardconfig.CredentialProvider
	Tokens  Tokens
	// Namespace holds the board Secret. It is used only to name the object in
	// an error a person has to act on.
	Namespace string
	NewBoard  func(ws boardconfig.Workspace, token string) board.Board
	// NewCardReader reads a card's title and body for a coding run. Nil
	// rejects a coding run before its pod.
	NewCardReader func(token string) board.CardReader
	// Logs reads the run pod's log for the card artifact. Nil, an empty log,
	// or a read failure records the absence and still posts the comment.
	Logs Logs
	// GrafanaURL is the web base for a run's trace link. Empty omits the
	// link rather than guessing an address.
	GrafanaURL string
	// Logger records the one-time fallback warning. Nil discards it.
	Logger *slog.Logger
	// Claims verifies the card fence before a board mutation or ledger write.
	// Nil keeps a pre-claim handoff working.
	Claims cardclaim.Store
	// Decisions appends the handoff_recorded entry. Nil discards it.
	Decisions HandoffDecisions
	// Checks reads observed GitHub check_run statuses for the required-check
	// readiness line. Nil reports configured required checks as not ready
	// with the reason that check statuses are unavailable.
	Checks CheckStatusReader

	// deprecated remembers which workspaces have already logged the fallback,
	// so the line appears once per workspace rather than once per run.
	deprecated sync.Map
}

// verifyClaim checks the card fencing token before one side effect. A stale
// token is permanent: the same write can never become current by retrying.
func (s *Service) verifyClaim(ctx context.Context, req Request) error {
	if s.Claims == nil || req.CardKey == "" || req.FencingToken == 0 {
		return nil
	}
	claimID := strings.TrimSpace(req.ClaimID)
	if claimID == "" {
		claimID = req.CardKey
	}
	if _, err := s.Claims.Verify(ctx, cardclaim.VerifyRequest{
		CardKey:      req.CardKey,
		ClaimID:      claimID,
		FencingToken: req.FencingToken,
	}); err != nil {
		if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) || errors.Is(err, cardclaim.ErrInvalid) {
			return permanentf("card claim %s is stale (token %d): %v", req.CardKey, req.FencingToken, err)
		}
		return err
	}
	return nil
}

// Handoff resolves the workspace, moves the card, and comments on it.
//
// A card already in the target column is not moved again; the comment still
// runs, because the adapter skips it when the marker is already present.
//
// Every error is either permanent (see ErrPermanent) or transient. A transient
// error is worth another attempt; a permanent one is a fact to record, and the
// activity says so to Temporal.
func (s *Service) Handoff(ctx context.Context, req Request) (Outcome, error) {
	if req.Provider != ProviderGitHub {
		return Outcome{}, permanentf("provider %q is not supported", req.Provider)
	}
	if s.Tokens == nil || s.NewBoard == nil {
		return Outcome{}, permanentf("service is not configured")
	}

	mapping, creds, err := s.resolve(ctx, req)
	if err != nil {
		return Outcome{}, err
	}
	if mapping.ProjectNumber != req.Ref.Board {
		return Outcome{}, permanentf(
			"card %s belongs to project %s, but workspace %q is configured for project %s",
			req.Ref.Item, req.Ref.Board, req.WorkspaceID, mapping.ProjectNumber,
		)
	}

	column := mapping.Column(req.Status)
	if strings.TrimSpace(column) == "" {
		return Outcome{}, permanentf("workspace %q has no column for status %q", req.WorkspaceID, req.Status)
	}

	// The artifact is best effort: a missing pod log must not cost the card
	// its move or its existing comment facts. Reading it here, before any
	// board mutation, keeps the move-then-comment order unchanged.
	req.Artifact = s.readArtifact(ctx, req.RunID)
	if req.PullRequest == nil {
		// The workflow records the marker in Run.PullRequest; a caller that
		// did not pass it still gets the line from the same log read.
		req.PullRequest = req.Artifact.PullRequest
	}
	if req.Verification == nil {
		req.Verification = req.Artifact.Verification
	}
	if req.Outcome == nil {
		req.Outcome = req.Artifact.Outcome
	}
	if req.TargetCommit == "" && req.Artifact.HeadCommit != "" {
		req.TargetCommit = req.Artifact.HeadCommit
	}
	if len(req.Lessons) == 0 && len(req.Artifact.Lessons) > 0 {
		// A caller that did not carry the refs still gets the ids from the
		// marker. Reviewed-by is only known from the refs.
		for _, id := range req.Artifact.Lessons {
			req.Lessons = append(req.Lessons, lesson.LessonRef{ID: id})
		}
	}
	if strings.EqualFold(strings.TrimSpace(req.Status), "succeeded") && len(req.RequiredChecks) > 0 {
		req.RequiredChecksReadiness = s.evaluateRequiredChecks(ctx, req)
	}
	// A succeeded verify run reaches the review gate only with passing
	// evidence. A failed verification or not-ready required checks routes to
	// the stage's failure/rework column instead, while the comment keeps both
	// the run's status and the reason it was routed.
	if column == mapping.SuccessColumn &&
		(req.Verification != nil || strings.TrimSpace(req.TargetRunID) != "" || req.TargetPullRequest != nil) {
		reason := ""
		if req.Verification == nil {
			reason = "verification evidence is missing"
		} else if result := strings.TrimSpace(req.Verification.Result); !strings.EqualFold(result, "pass") {
			reason = fmt.Sprintf("verification result is %q", result)
		}
		if reason == "" && req.RequiredChecksReadiness != nil && !req.RequiredChecksReadiness.Ready {
			reason = "required checks are not ready"
		}
		if reason != "" {
			if failure := strings.TrimSpace(mapping.FailureColumn); failure != "" && failure != column {
				column = failure
				req.EvidenceRouting = fmt.Sprintf("routed to %q because %s", failure, reason)
			}
		}
	}

	// Credential minting stays retryable: GitHub answers 5xx for a busy
	// installation as readily as it rejects a key, and the bound on attempts
	// still ends the handoff.
	token, err := s.Tokens.Token(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
		Token:          creds.Token,
	})
	if err != nil {
		return Outcome{}, fmt.Errorf("credential for workspace %q: %w", req.WorkspaceID, err)
	}

	adapter := s.NewBoard(boardconfig.Workspace{Name: req.WorkspaceID, Credentials: creds}, token)
	item, err := adapter.Read(ctx, req.Ref)
	if err != nil {
		// A card the token cannot see is a scoping fact, not a transient
		// failure: the run's error says which Secret and project to check.
		if errors.Is(err, board.ErrItemAbsent) || errors.Is(err, board.ErrAccessDenied) {
			return Outcome{}, permanentf(
				"cannot read card %s with board Secret %s: the token cannot see project %s: %v",
				req.Ref.Item, s.secretName(req.WorkspaceID), mapping.ProjectNumber, err,
			)
		}
		return Outcome{}, classify(fmt.Errorf("read card %s: %w", req.Ref.Item, err))
	}

	outcome := Outcome{Column: column}
	// A project draft issue has no issue behind it, and the comment API takes
	// only an issue or a pull request. Refusing here, before the move, leaves
	// the card where the board has it; failing at the comment would move the
	// card and then explain nothing.
	if item.Draft {
		return Outcome{}, permanentf(
			"card %s is a project draft issue, which has no issue to comment on; "+
				"create the card as an issue in a repository and add it to the project",
			req.Ref.Item,
		)
	}
	outcome.Found = item.Column
	// A card sitting at a human stage column is never the platform's to move,
	// whatever kind of run this is: the column is pinned at create, and a person
	// decides when the card leaves it. Keeping it here is what stops the
	// platform's own delivery from ever being the move a gate reads as an
	// approval, including for a public create or a child run that carries no
	// started column. The list is the one this run pinned when it was created; a
	// human column that a later squad republish adds or renames is not in it
	// (see the caveat on gate.go's trust argument and in docs/squad.md).
	if item.Column != column && humanColumn(req.HumanColumns, item.Column) {
		outcome.Kept = true
		outcome.KeptAtHuman = true
		req.KeptColumn = item.Column
		req.KeptAtHuman = true
	}
	// A card that moved while the run was live belongs to the person who moved
	// it. The run's own status still lands in the comment, so the board says
	// what the work did; the column is not overwritten.
	if started := strings.TrimSpace(req.StartedColumn); started != "" && item.Column != started && !outcome.Kept {
		outcome.Kept = true
		req.KeptColumn = item.Column
	}
	if item.Column != column && !outcome.Kept {
		if err := s.verifyClaim(ctx, req); err != nil {
			return outcome, err
		}
		if err := adapter.Move(ctx, req.Ref, column); err != nil {
			return outcome, classify(fmt.Errorf("move card %s to %q: %w", req.Ref.Item, column, err))
		}
		outcome.Moved = true
	}
	if err := s.verifyClaim(ctx, req); err != nil {
		return outcome, err
	}
	if err := adapter.Comment(ctx, req.Ref, bodyWithMarker(Body(req), req.RunID), handoffMarker(req.RunID)); err != nil {
		return outcome, classify(fmt.Errorf("comment on card %s: %w", req.Ref.Item, err))
	}
	outcome.Commented = true
	if s.Decisions != nil && req.RunID != "" {
		if err := s.verifyClaim(ctx, req); err != nil {
			return outcome, err
		}
		occurred := req.OccurredAt.UTC()
		if occurred.IsZero() {
			occurred = time.Now().UTC()
		}
		entry := ledger.Entry{
			ID:           "handoff:" + req.RunID + ":" + column,
			Kind:         "handoff_recorded",
			OccurredAt:   occurred,
			CardKey:      req.CardKey,
			CardProvider: req.Provider,
			CardProject:  req.Ref.Board,
			CardItem:     req.Ref.Item,
			RunID:        req.RunID,
			Outcome:      map[string]any{"column": column, "moved": outcome.Moved, "commented": outcome.Commented, "kept": outcome.Kept},
			SourceRunID:  req.RunID,
		}
		if entry.CardKey == "" {
			entry.CardKey = "card-" + req.WorkspaceID + "-" + req.Ref.Board + "-" + req.Ref.Item
		}
		if req.PullRequest != nil {
			entry.PullRequestURL = req.PullRequest.URL
			entry.PullRequestNumber = int64(req.PullRequest.Number)
			if entry.PullRequestNumber > 0 {
				if repo := repositoryFromPRURL(req.PullRequest.URL); repo != "" {
					entry.PullRequestRepo = repo
				}
			}
			if req.PullRequest.HeadCommit != "" {
				entry.Outcome = map[string]any{
					"column": column, "moved": outcome.Moved, "commented": outcome.Commented,
					"kept": outcome.Kept, "head_commit": req.PullRequest.HeadCommit,
				}
			}
		}
		if _, err := s.Decisions.Append(ctx, entry); err != nil {
			return outcome, classify(fmt.Errorf("record handoff decision for run %s: %w", req.RunID, err))
		}
	}
	return outcome, nil
}

// resolve returns the board mapping and credential for one handoff.
//
// A run created after the board settings landed carries its mapping, so only
// the Secret is read: a merge that changed the mapping cannot move this card.
// A run created before pinning falls back to the workspace's ConfigMap for one
// release, with a warning once per workspace.
func (s *Service) resolve(ctx context.Context, req Request) (Mapping, boardconfig.Credentials, error) {
	if req.Mapping != nil {
		mapping := *req.Mapping
		if s.Secrets == nil {
			return Mapping{}, boardconfig.Credentials{}, permanentf("board credentials are not configured")
		}
		creds, err := s.Secrets.Credentials(ctx, req.WorkspaceID)
		if err != nil {
			// Name the Secret and the project, not just the Kubernetes read
			// error: the person fixing it needs to know which credential and
			// which project to check.
			resolved := fmt.Errorf(
				"resolve workspace %q: board Secret %s for project %s could not be read: %w",
				req.WorkspaceID, s.secretName(req.WorkspaceID), mapping.ProjectNumber, err,
			)
			// A missing object is the owner's to create; any other read
			// failure is worth another attempt.
			if errors.Is(err, boardconfig.ErrNotConfigured) {
				return Mapping{}, boardconfig.Credentials{}, permanent(resolved)
			}
			return Mapping{}, boardconfig.Credentials{}, resolved
		}
		return mapping, creds, nil
	}

	if s.Configs == nil {
		return Mapping{}, boardconfig.Credentials{}, permanentf(
			"workspace %q has no pinned board mapping and no ConfigMap reader is configured", req.WorkspaceID)
	}
	ws, err := s.Configs.Resolve(ctx, req.WorkspaceID)
	if err != nil {
		resolved := fmt.Errorf("resolve workspace %q: %w", req.WorkspaceID, err)
		if errors.Is(err, boardconfig.ErrNotConfigured) {
			return Mapping{}, boardconfig.Credentials{}, permanent(resolved)
		}
		return Mapping{}, boardconfig.Credentials{}, resolved
	}
	s.logFallback(req.WorkspaceID)
	return Mapping{
		ProjectNumber: ws.ProjectNumber,
		SuccessColumn: ws.SuccessColumn,
		FailureColumn: ws.FailureColumn,
	}, ws.Credentials, nil
}

// secretName names the board Secret in an error, including its namespace when
// the service knows it.
func (s *Service) secretName(workspaceID string) string {
	name := boardconfig.Prefix + workspaceID
	if s.Namespace == "" {
		return name
	}
	return s.Namespace + "/" + name
}

// logFallback records the one-release deprecation once per workspace.
func (s *Service) logFallback(workspaceID string) {
	if _, loaded := s.deprecated.LoadOrStore(workspaceID, struct{}{}); loaded {
		return
	}
	if s.Logger != nil {
		s.Logger.Warn("board mapping is not pinned on the run; using the deprecated ConfigMap",
			"workspace_id", workspaceID,
			"configmap", boardconfig.Prefix+workspaceID,
			"remedy", "add board: to factory.yaml so new runs pin their mapping",
		)
	}
}

// classify marks an error permanent when another attempt cannot change it.
//
// The three board sentinels are that class. ErrUnconfirmed means a mutation
// may have applied even though its response was lost, so the run's error
// records the ambiguity rather than claiming an outcome; a missing card or
// column is a configuration fact. Anything else, such as a transport failure
// before a read, is worth retrying.
func classify(err error) error {
	for _, sentinel := range []error{board.ErrUnconfirmed, board.ErrColumnAbsent, board.ErrItemAbsent} {
		if errors.Is(err, sentinel) {
			return permanent(err)
		}
	}
	return err
}

// permanentf builds a permanent error whose message names what is wrong.
func permanentf(format string, args ...any) error {
	return permanent(fmt.Errorf(format, args...))
}

// permanent marks err as one a retry cannot fix. The marker stays out of the
// message: a run's error field is read by a person, and "permanent failure"
// tells them nothing the reason does not.
func permanent(err error) error {
	return permanentError{err: err}
}

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }

func (e permanentError) Unwrap() error { return e.err }

// Is lets errors.Is(err, ErrPermanent) answer true while leaving the wrapped
// reason, and its own sentinel, intact.
func (permanentError) Is(target error) bool { return target == ErrPermanent }

// artifactTimeout bounds the pod-log read so a slow API server cannot consume
// the handoff's one-minute activity budget. A timeout is just another reason
// the output is absent; the card still gets its comment.
const artifactTimeout = 5 * time.Second

// readArtifact reads the run pod's head for the trace line and its tail for
// the completion. Every failure becomes a reason in the comment, never a
// handoff error.
func (s *Service) readArtifact(ctx context.Context, runID string) Artifact {
	if strings.TrimSpace(runID) == "" {
		return Artifact{Absent: "the run has no id, so no pod log could be found"}
	}
	if s.Logs == nil {
		return Artifact{Absent: "the run pod's log reader is not configured"}
	}
	readCtx, cancel := context.WithTimeout(ctx, artifactTimeout)
	defer cancel()

	pod := "run-" + runID
	// Read the tail first: the answer matters more than the link, and a slow
	// head read must not consume the whole budget before the tail is tried.
	tail, tailErr := s.Logs.Tail(readCtx, pod, MaxArtifactLogBytes)
	head, headErr := s.Logs.Head(readCtx, pod, MaxArtifactTraceBytes)
	if tailErr != nil {
		// The answer read failed, but a successful head can still supply the
		// trace link; the missing-output reason stays honest.
		missing := Artifact{Absent: "the run pod's log could not be read"}
		if headErr == nil {
			missing.TraceURL = traceURL(head.Text, "", s.GrafanaURL)
		}
		return missing
	}
	headLog := ""
	if headErr == nil {
		headLog = head.Text
	}
	return buildArtifact(headLog, tail.Text, tail.Truncated, s.GrafanaURL)
}

// handoffMarker is the hidden marker that makes a terminal comment
// idempotent. It is distinct from the run id alone, because a start comment
// also names the run id; matching that would suppress the terminal comment.
func handoffMarker(runID string) string {
	return "agentarch-handoff:" + runID
}

func bodyWithMarker(body, runID string) string {
	return body + "\n\n<!-- " + handoffMarker(runID) + " -->"
}

// Body is the comment text. It names the run id because that id is also the
// dedupe marker, and it names the cost because a person watching a board cares
// what the work spent. The run's answer follows in a collapsed block; when it
// is missing, the comment says why instead of leaving the reader to guess.
func Body(req Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent run `%s` finished **%s**.\n\n", req.RunID, req.Status)
	fmt.Fprintf(&b, "- Run: `%s`\n", req.RunID)
	fmt.Fprintf(&b, "- Workspace: `%s`\n", req.WorkspaceID)
	if req.BudgetUSD > 0 {
		fmt.Fprintf(&b, "- Budget: $%.4f\n", req.BudgetUSD)
	}
	switch {
	case req.KeptAtHuman && req.KeptColumn != "":
		fmt.Fprintf(&b,
			"- The card is in `%s`, a human stage, so the run moved nothing: a person decides when a card leaves that stage.\n",
			req.KeptColumn,
		)
	case req.KeptColumn != "":
		fmt.Fprintf(&b,
			"- The card is in `%s`, not the column this run started in, so the run moved nothing: "+
				"a person moved it while the run was live, and their move wins.\n",
			req.KeptColumn,
		)
	}
	if req.PullRequest != nil && req.PullRequest.URL != "" {
		fmt.Fprintf(&b, "- Pull request: <%s>\n", req.PullRequest.URL)
	}
	if req.Outcome != nil && req.Outcome.Result == outcomeFailed {
		stage := req.Outcome.Stage
		if stage == "" {
			stage = "unknown"
		}
		reason := strings.ReplaceAll(strings.TrimSpace(req.Outcome.Reason), "`", "'")
		if reason == "" {
			reason = "no reason was reported"
		}
		fmt.Fprintf(&b, "- Outcome: **failed** at stage `%s`: %s\n", stage, reason)
	} else if req.Status != "succeeded" {
		if reason := strings.TrimSpace(req.Artifact.FailureReason); reason != "" {
			reason = strings.Join(strings.Fields(strings.ReplaceAll(reason, "`", "'")), " ")
			fmt.Fprintf(&b, "- Reason: %s\n", reason)
		}
	}
	if req.Verification != nil {
		result := req.Verification.Result
		if result == "" {
			result = "unknown"
		}
		fmt.Fprintf(&b, "- Verification: **%s**", result)
		if req.VerifierAgent != "" || req.VerifierModel != "" {
			identity := req.VerifierAgent
			if req.VerifierModel != "" {
				if identity != "" {
					identity += " / "
				}
				identity += req.VerifierModel
			}
			fmt.Fprintf(&b, " by %s", identity)
		}
		if req.TargetCommit != "" {
			fmt.Fprintf(&b, " on target commit `%s`", req.TargetCommit)
		}
		if req.TargetRunID != "" {
			fmt.Fprintf(&b, " (target run `%s`)", req.TargetRunID)
		}
		b.WriteString("\n")
		if len(req.Verification.Findings) > 0 {
			fmt.Fprintf(&b, "- Findings: `%s`\n", strings.ReplaceAll(string(req.Verification.Findings), "`", "'"))
		}
	}
	if readiness := req.RequiredChecksReadiness; readiness != nil {
		fmt.Fprintf(&b, "- Required checks: %s\n", readinessLine(*readiness))
	}
	if routing := strings.TrimSpace(req.EvidenceRouting); routing != "" {
		fmt.Fprintf(&b, "- Evidence routing: %s\n", routing)
	}
	if line := lessonsLine(req); line != "" {
		fmt.Fprintf(&b, "- Lessons: %s\n", line)
	}
	if report := req.Artifact.Report; report != nil {
		writeReport(&b, report)
	}
	if req.Artifact.Answer != "" {
		b.WriteString("\n")
		b.WriteString(artifactBlock(req.Artifact))
		return b.String()
	}
	reason := req.Artifact.Absent
	if reason == "" {
		reason = "the run's output was not captured"
	}
	if req.Coding && req.PullRequest == nil {
		reason = "the run produced no pull request"
	}
	fmt.Fprintf(&b, "- Output: not attached (%s)\n", reason)
	if req.Artifact.TraceURL != "" {
		fmt.Fprintf(&b, "- Trace: <%s>\n", req.Artifact.TraceURL)
	}
	return b.String()
}

// evaluateRequiredChecks reads the latest observed check statuses for the
// pull request head and compares them with the pinned required check names.
// A missing store, head, repository, or a lookup error fails closed as not
// ready rather than letting an unanswered check look green.
func (s *Service) evaluateRequiredChecks(ctx context.Context, req Request) *checkstatus.Readiness {
	required := checkstatus.NormalizeRequired(req.RequiredChecks)
	if len(required) == 0 {
		return nil
	}
	readiness := checkstatus.Readiness{Required: required}
	pull := req.TargetPullRequest
	if pull == nil {
		pull = req.PullRequest
	}
	if pull == nil {
		readiness.Missing = required
		readiness.Note = "no linked pull request"
		return &readiness
	}
	head := strings.TrimSpace(req.TargetCommit)
	if head == "" && pull != nil {
		head = strings.TrimSpace(pull.HeadCommit)
	}
	repository := strings.TrimSpace(req.Repository)
	if fromURL := repositoryFromPRURL(pull.URL); fromURL != "" {
		repository = fromURL
	}
	if head == "" || repository == "" || s.Checks == nil {
		readiness.Missing = required
		switch {
		case s.Checks == nil:
			readiness.Note = "check status store is not configured"
		case head == "":
			readiness.Note = "pull request head commit is unknown"
		default:
			readiness.Note = "repository is unknown"
		}
		return &readiness
	}
	checks, err := s.Checks.List(ctx, repository, head)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("required check status lookup failed",
				"repository", repository, "head_commit", head, "error", err)
		}
		readiness.Missing = required
		readiness.Note = "check status lookup unavailable"
		return &readiness
	}
	evaluated := checkstatus.Evaluate(required, checks)
	evaluated.Required = required
	return &evaluated
}

// readinessLine renders one bounded line for the card comment. Check names
// are trusted workspace configuration but are still kept on one line and
// stripped of backticks so they cannot alter the comment structure.
func readinessLine(readiness checkstatus.Readiness) string {
	if readiness.Ready {
		return "**ready**"
	}
	parts := make([]string, 0, 5)
	for _, item := range []struct {
		label string
		names []string
	}{
		{"missing", readiness.Missing},
		{"pending", readiness.Pending},
		{"skipped", readiness.Skipped},
		{"failed", readiness.Failed},
	} {
		if len(item.names) > 0 {
			parts = append(parts, item.label+": "+boundedCheckNames(item.names))
		}
	}
	if note := strings.TrimSpace(readiness.Note); note != "" {
		parts = append(parts, note)
	}
	if len(parts) == 0 {
		parts = append(parts, "not ready")
	}
	return "**not ready** — " + strings.Join(parts, "; ")
}

func boundedCheckNames(names []string) string {
	cleaned := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "`", "'"), "\n", " "))
		if name != "" {
			cleaned = append(cleaned, name)
		}
	}
	text := strings.Join(cleaned, ", ")
	const maxRunes = 800
	runes := []rune(text)
	if len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
	}
	return text
}

// writeReport renders the bounded text-only agent report on the card. HTML
// angle brackets are escaped so untrusted report text cannot become markup.
func writeReport(b *strings.Builder, report *Report) {
	summary := sanitizeReportMarkdown(report.Summary)
	if summary != "" {
		b.WriteString("\n### Agent report\n\n")
		b.WriteString(summary)
		b.WriteString("\n")
	}
	writeReportDetail(b, "Checks", report.Checks)
	writeReportDetail(b, "Changes", report.Changes)
	writeReportDetail(b, "Commits", report.Commits)
	writeReportDetail(b, "Agent notes", report.Notes)
}

func writeReportDetail(b *strings.Builder, title, value string) {
	text := sanitizeReportMarkdown(value)
	if text == "" {
		return
	}
	fence := fenceFor(text)
	fmt.Fprintf(b, "\n<details>\n<summary>%s</summary>\n\n%stext\n%s\n%s\n\n</details>\n",
		title, fence, text, fence)
}

func sanitizeReportMarkdown(raw string) string {
	text := strings.TrimSpace(credscan.Redact(strings.ReplaceAll(raw, "\r\n", "\n")))
	if text == "" {
		return ""
	}
	text = strings.ReplaceAll(text, "<", "&lt;")
	text = strings.ReplaceAll(text, ">", "&gt;")
	return text
}

// lessonsLine formats the cited lessons for the one-line comment trace. Each
// entry names its id and, when the ref carries it, the reviewer.
func lessonsLine(req Request) string {
	refs := req.Lessons
	if len(refs) == 0 {
		for _, id := range req.Artifact.Lessons {
			refs = append(refs, lesson.LessonRef{ID: id})
		}
	}
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		id := strings.TrimSpace(ref.ID)
		if id == "" {
			continue
		}
		if reviewer := strings.TrimSpace(ref.ReviewedBy); reviewer != "" {
			parts = append(parts, fmt.Sprintf("%s (reviewed by %s)", id, reviewer))
		} else {
			parts = append(parts, id)
		}
	}
	return strings.Join(parts, ", ")
}

// repositoryFromPRURL returns owner/repo from a GitHub pull request URL, or
// empty when the URL does not have that shape.
func repositoryFromPRURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "https://")
	trimmed = strings.TrimPrefix(trimmed, "http://")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 5 || !strings.Contains(parts[0], "github") || parts[3] != "pull" {
		return ""
	}
	return parts[1] + "/" + parts[2]
}
