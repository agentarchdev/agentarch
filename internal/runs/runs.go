// Package runs models a run and stores the records the control plane owns.
//
// A Run carries the public fields of api/openapi/control-plane.yaml plus the
// request identifiers the workload needs. It never carries the virtual key:
// the store keeps that separately and only the create response exposes it.
//
// The lifecycle status has one writer: the run workflow. The in-memory store
// holds the record and the virtual key until the workflow's revoke activity
// deletes the key; the projection reads status back through a Temporal query.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/principal"
)

// QueryName is the workflow query that returns a View. The workflow handler
// and the Temporal projection both use it.
const QueryName = "run"

// ApprovalSignalName is the Temporal signal that carries an approval decision
// to a run waiting for one. The HTTP endpoint and the workflow share it.
const ApprovalSignalName = "approval"

// Status is a run state from the contract's Run.status enum.
type Status string

const (
	StatusQueued             Status = "queued"
	StatusPending            Status = "pending"
	StatusRunning            Status = "running"
	StatusWaitingForApproval Status = "waiting_for_approval"
	StatusSucceeded          Status = "succeeded"
	StatusFailed             Status = "failed"
	StatusCanceled           Status = "canceled"
	StatusBudgetExhausted    Status = "budget_exhausted"
)

// Terminal reports whether the status is final. A terminal run accepts no
// further cancellation.
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusCanceled, StatusBudgetExhausted:
		return true
	default:
		return false
	}
}

// ApprovalDecision is a caller's answer to an approval-gated run.
type ApprovalDecision string

const (
	// ApprovalApprove lets the workflow create the Sandbox.
	ApprovalApprove ApprovalDecision = "approve"
	// ApprovalReject ends the run canceled.
	ApprovalReject ApprovalDecision = "reject"
)

// Valid reports whether the decision is one the workflow understands.
func (d ApprovalDecision) Valid() bool {
	return d == ApprovalApprove || d == ApprovalReject
}

// ConfigSource pins where a run's factory snapshot came from. It is copied
// from the snapshot's provenance annotations at create, so a run stays
// auditable after its snapshot is pruned from the cluster.
type ConfigSource struct {
	Repository string `json:"repository,omitempty"`
	Commit     string `json:"commit,omitempty"`
}

// ExternalRef names the board item a run belongs to.
//
// It is create-only: the request hash makes a replay with a different
// reference an idempotency conflict, and no endpoint re-points a run.
type ExternalRef struct {
	Provider string `json:"provider"`
	Board    string `json:"board"`
	Item     string `json:"item"`
}

// EnvVar is one environment entry the resolved runtime bundle contributes.
// Value and SecretName/SecretKey are mutually exclusive; the key's value never
// enters the run record.
type EnvVar struct {
	Name       string `json:"name"`
	Value      string `json:"value,omitempty"`
	SecretName string `json:"secret_name,omitempty"`
	SecretKey  string `json:"secret_key,omitempty"`
}

// Resources is one agent container's resource profile. The bundle owns it;
// the run carries the resolved copy so an edited catalogue cannot change an
// in-flight pod.
type Resources struct {
	Requests ResourceList `json:"requests"`
	Limits   ResourceList `json:"limits"`
}

// ResourceList is one half of a resource profile.
type ResourceList struct {
	CPU              string `json:"cpu"`
	Memory           string `json:"memory"`
	EphemeralStorage string `json:"ephemeral_storage,omitempty"`
}

// PullRequest is the pull request a coding run opened. It is read-only: the
// wrapper prints it, the workflow records it, and no create input sets it.
type PullRequest struct {
	URL        string `json:"url"`
	Number     int    `json:"number,omitempty"`
	Branch     string `json:"branch,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
	HeadCommit string `json:"head_commit,omitempty"`
}

// AgentConfig is the agent definition resolved at create. A run copies it into
// workflow state, so a definition edited after the create cannot change an
// in-flight run.
type AgentConfig struct {
	Name    string `json:"name"`
	Runtime string `json:"runtime"`
	Image   string `json:"image,omitempty"`
	// TeamImage marks an image runtime.yaml pinned. The adapter then runs the
	// image's own entrypoint instead of the catalogue template's command.
	TeamImage bool     `json:"team_image,omitempty"`
	Model     string   `json:"model"`
	Compute   string   `json:"compute,omitempty"`
	Skills    []string `json:"skills,omitempty"`
	// Instructions is the trusted workspace prompt. Card text is separate and
	// untrusted.
	Instructions string   `json:"instructions,omitempty"`
	Env          []EnvVar `json:"env,omitempty"`
	// Kind is "shell" or "coding". The adapter selects the image entrypoint
	// and the workspace volume from it, and create applies its cap.
	Kind string `json:"kind,omitempty"`
	// MaxExecutionSeconds is the platform-owned cap a coding bundle declares.
	MaxExecutionSeconds int        `json:"max_execution_seconds,omitempty"`
	Resources           *Resources `json:"resources,omitempty"`
	// Checks are the verify agent's effective commands. A verify run executes
	// them as AGENTARCH_VERIFY_COMMANDS; a coding run renders them into the
	// task file as acceptance criteria through the same environment variable.
	Checks []string `json:"checks,omitempty"`
	// GateCommands are the coding agent's effective gate commands, injected as
	// AGENTARCH_GATE_COMMANDS.
	GateCommands []string `json:"gate_commands,omitempty"`
	// GateFixAttempts is the bounded in-pod gate-fix retry count.
	GateFixAttempts int `json:"gate_fix_attempts,omitempty"`
	// Lessons are the lessons selected for this run from the pinned snapshot.
	// They travel to the coding wrapper as the advisory task-file section and
	// AGENTARCH_LESSONS; they are not part of the public run read.
	Lessons []lesson.Selected `json:"lessons,omitempty"`
}

// Coding reports whether the resolved agent runs a coding harness.
func (a AgentConfig) Coding() bool { return a.Kind == "coding" }

// Verify reports whether the resolved agent runs the read-only verifier.
func (a AgentConfig) Verify() bool { return a.Kind == "verify" }

// VerificationResult is the verifier's structured pass/fail outcome and
// bounded findings. It is read-only on the run record.
type VerificationResult struct {
	Result   string          `json:"result"`
	Findings json.RawMessage `json:"findings,omitempty"`
}

// PR feedback sources. A follow-up run is started only for one of these
// bounded external facts; the feedback text itself is untrusted input.
const (
	FeedbackSourceCheckRun         = "check_run"
	FeedbackSourceReviewChangesReq = "review_changes_requested"
	FeedbackSourceRework           = "rework"
	FeedbackSourceMerged           = "pull_request_merged"
	FeedbackSourceSpecialist       = "specialist_workflow"
	FeedbackSourceMergeConflict    = "pull_request_conflict"
	FeedbackSourceBaseStale        = "pull_request_base_stale"
	MaxPRFeedbackRunes             = 4000
	MaxPRFeedbackFieldRunes        = 300
	// MaxPRFeedbackSourceLabelRunes bounds the single-line source label used
	// in user-visible auto-fix comments.
	MaxPRFeedbackSourceLabelRunes = 160
	// RunBranchPrefix is the namespace of every server-generated run branch.
	// A follow-up may name only a branch in this namespace.
	RunBranchPrefix = "agentarch/run-"
)

// ValidRunBranch reports whether branch is a linked agentarch/run-* branch
// whose suffix cannot be reinterpreted by git. It is the one server-side rule
// for feedback-selected branches; the coding wrapper applies the same rule.
func ValidRunBranch(branch string) bool {
	branch = strings.TrimSpace(branch)
	if !strings.HasPrefix(branch, RunBranchPrefix) || len(branch) > 200 {
		return false
	}
	rest := strings.TrimPrefix(branch, RunBranchPrefix)
	if rest == "" || strings.Contains(rest, "..") || strings.HasSuffix(rest, ".lock") {
		return false
	}
	for _, r := range rest {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// PRFeedback is the bounded feedback a follow-up coding run is asked to
// address. It travels into the run Secret's environment as
// AGENTARCH_FEEDBACK and is rendered by the wrapper as untrusted text, never
// as a rule. No field can choose a repository, branch, token or permission.
type PRFeedback struct {
	// Number is the per-card update number (1..3) this run serves.
	Number            int    `json:"number,omitempty"`
	Source            string `json:"source"`
	Repository        string `json:"repository,omitempty"`
	PullRequestNumber int    `json:"pull_request_number,omitempty"`
	Branch            string `json:"branch,omitempty"`
	HeadSHA           string `json:"head_sha,omitempty"`
	CheckName         string `json:"check_name,omitempty"`
	CheckConclusion   string `json:"check_conclusion,omitempty"`
	CheckApp          string `json:"check_app,omitempty"`
	CheckAppID        int64  `json:"check_app_id,omitempty"`
	CheckAppSlug      string `json:"check_app_slug,omitempty"`
	CheckAppName      string `json:"check_app_name,omitempty"`
	CheckSuiteApp     string `json:"check_suite_app,omitempty"`
	CheckSuiteAppID   int64  `json:"check_suite_app_id,omitempty"`
	CheckSuiteAppSlug string `json:"check_suite_app_slug,omitempty"`
	CheckSuiteAppName string `json:"check_suite_app_name,omitempty"`
	ReviewID          int64  `json:"review_id,omitempty"`
	ReviewState       string `json:"review_state,omitempty"`
	Reviewer          string `json:"reviewer,omitempty"`
	OriginalRunID     string `json:"original_run_id,omitempty"`
	Actor             string `json:"actor,omitempty"`
	ActorType         string `json:"actor_type,omitempty"`
	Text              string `json:"text,omitempty"`
}

// SourceLabel returns a bounded single-line description of the feedback source
// for user-visible card and pull-request comments. Check names, conclusions
// and reviewer logins are untrusted text, so control and format characters
// are removed, whitespace collapses to single spaces, Markdown/HTML
// metacharacters and marker-token colons are escaped, and the result is
// bounded.
func (f PRFeedback) SourceLabel() string {
	switch strings.TrimSpace(f.Source) {
	case FeedbackSourceReviewChangesReq:
		if reviewer := compactFeedbackField(f.Reviewer, 80); reviewer != "" {
			return boundFeedbackLabel("changes-requested review by "+reviewer, MaxPRFeedbackSourceLabelRunes)
		}
		return "changes-requested review"
	case FeedbackSourceRework:
		return "board review rework"
	case FeedbackSourceSpecialist:
		return "specialist workflow failure"
	case FeedbackSourceMergeConflict:
		return "pull request merge conflict"
	case FeedbackSourceBaseStale:
		return "pull request behind base"
	case FeedbackSourceCheckRun:
		name := compactFeedbackField(f.CheckName, 100)
		conclusion := compactFeedbackField(f.CheckConclusion, 40)
		switch {
		case name != "" && conclusion != "":
			return boundFeedbackLabel("failed check "+name+" ("+conclusion+")", MaxPRFeedbackSourceLabelRunes)
		case name != "":
			return boundFeedbackLabel("failed check "+name, MaxPRFeedbackSourceLabelRunes)
		case conclusion != "":
			return boundFeedbackLabel("failed check ("+conclusion+")", MaxPRFeedbackSourceLabelRunes)
		default:
			return "failed check_run"
		}
	default:
		if source := compactFeedbackField(f.Source, 80); source != "" {
			return boundFeedbackLabel(source, MaxPRFeedbackSourceLabelRunes)
		}
		return "pull-request feedback"
	}
}

// compactFeedbackField sanitizes one untrusted label component. Control and
// Unicode format characters become spaces, whitespace collapses, the plain
// text is bounded before escaping, and HTML metacharacters become entities so
// no raw tag or HTML comment can form. Colon also becomes an entity because
// comment dedupe matches marker tokens (for example "pr-fix:...") as raw
// substrings, so an untrusted name must not be able to embed a marker token.
// Escaping happens after plain truncation, and boundFeedbackLabel never splits
// an entity produced here.
func compactFeedbackField(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, value)
	plain := boundFeedbackLabel(strings.Join(strings.Fields(value), " "), limit)
	return strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		":", "&#58;",
	).Replace(plain)
}

// boundFeedbackLabel truncates value to at most limit runes and appends an
// ellipsis when needed. It treats the HTML entities produced by
// compactFeedbackField as indivisible tokens, so truncation cannot leave a
// broken entity or a partial tag.
func boundFeedbackLabel(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}
	var out strings.Builder
	used := 0
	for len(value) > 0 {
		token, size := nextFeedbackLabelToken(value)
		runes := utf8.RuneCountInString(token)
		if used+runes > limit-1 {
			break
		}
		out.WriteString(token)
		used += runes
		value = value[size:]
	}
	out.WriteString("…")
	return out.String()
}

func nextFeedbackLabelToken(value string) (string, int) {
	for _, entity := range []string{"&amp;", "&lt;", "&gt;", "&#58;"} {
		if strings.HasPrefix(value, entity) {
			return entity, len(entity)
		}
	}
	_, size := utf8.DecodeRuneInString(value)
	return value[:size], size
}

// Run is one agent run.
type Run struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"-"`
	// Repository is the platform-allowed repository this run clones. It stays
	// hidden from the public read and is persisted for token refresh.
	Repository  string       `json:"-"`
	ProjectID   string       `json:"-"`
	SpecID      string       `json:"-"`
	Agent       string       `json:"-"`
	Model       string       `json:"-"`
	Status      Status       `json:"status"`
	KeyAlias    string       `json:"key_alias,omitempty"`
	PodName     string       `json:"pod_name,omitempty"`
	TraceID     string       `json:"trace_id,omitempty"`
	BudgetUSD   float64      `json:"budget_usd,omitempty"`
	ExternalRef *ExternalRef `json:"external_ref,omitempty"`
	// Parent, Stage, Role and ClaimID describe a run the card workflow
	// started: the card that owns it, the stage it serves, the roster role
	// that asked for it, and the claim that limits a card to one workflow.
	// They stay empty on a public create, whose body does not carry them.
	Parent  string `json:"parent,omitempty"`
	Stage   string `json:"stage,omitempty"`
	Role    string `json:"role,omitempty"`
	ClaimID string `json:"claim_id,omitempty"`
	// Attempt is the card attempt that started the run: the first round of
	// work is 1, and every rework adds one. It scopes the run's idempotency
	// key, so a rework of a stage is a second run rather than a replay.
	Attempt int     `json:"attempt,omitempty"`
	Error   *string `json:"error,omitempty"`
	// TimeoutSeconds is the execution window the run was created with, after
	// the workspace policy's default applied. It is read-only and counts from
	// the moment the Sandbox reports running.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// ConfigSource is the checkout the run's snapshot came from. It is nil
	// when the snapshot carried no provenance (an older snapshot), never an
	// invented value.
	ConfigSource *ConfigSource `json:"config_source,omitempty"`
	// ApprovedBy names the approval, once the platform can identify a person.
	// It stays empty while the user verifier is a static bearer token with no
	// subject; the audit claim is only that someone holding that token
	// approved.
	ApprovedBy string `json:"approved_by,omitempty"`
	// RequestedBy is the resolved principal that asked for this run: a
	// workspace member, the workspace itself, or a service actor.
	RequestedBy principal.Principal `json:"requested_by,omitzero"`
	// ConfigVersion is the factory snapshot digest the run resolved at create.
	ConfigVersion string `json:"config_version,omitempty"`
	// ModelSource is "agent" when the agent's default applied and "request"
	// when the create named a model.
	ModelSource string `json:"model_source,omitempty"`
	// Compute is the resolved runtime.yaml compute mode pinned at create. It
	// is read-only and always ephemeral in this slice.
	Compute   string    `json:"compute,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Definition is the resolved agent pinned into the run. It is never part
	// of a read response; the workflow carries it to the pod.
	Definition AgentConfig `json:"-"`
	// PullRequest is the draft pull request a coding run opened. It is
	// read-only and absent until the run's artifact is read.
	PullRequest *PullRequest `json:"pull_request,omitempty"`
	// Lessons are the traceability references for the lessons this run cited.
	// They are read-only: no create input sets them, and the public read shows
	// the refs without the lesson text or full record.
	Lessons []lesson.LessonRef `json:"lessons,omitempty"`
	// Verification target fields pin the implementing run, exact commit and
	// pull request a verifier checks. They are read-only and empty on
	// non-verify runs.
	TargetRunID       string       `json:"target_run_id,omitempty"`
	TargetCommit      string       `json:"target_commit,omitempty"`
	TargetPullRequest *PullRequest `json:"target_pull_request,omitempty"`
	// Verification is the structured result a verify run produced.
	Verification *VerificationResult `json:"verification,omitempty"`
	// PlanSummary, TaskTitles, BriefDigest and TurnReason are bounded plan
	// context copied from CardState at StartRun. They are stored in run
	// metadata from P3 and are never part of the public run read.
	PlanSummary string   `json:"-"`
	TaskTitles  []string `json:"-"`
	BriefDigest string   `json:"-"`
	TurnReason  string   `json:"-"`
	// Branch, PRUpdate and PRFeedback carry a bounded follow-up requested by
	// pull-request feedback. Feedback carries bounded review/rework context for
	// any coding run. They stay hidden from the public run read; the wrapper
	// receives the branch and feedback through the pod environment.
	Branch     string      `json:"-"`
	PRUpdate   bool        `json:"-"`
	PRFeedback *PRFeedback `json:"-"`
	Feedback   string      `json:"-"`
	// Queued is the pinned dispatch payload for a queued run. Nil for a run
	// that was started immediately.
	Queued *QueuedDispatch `json:"-"`
}

// Creation is the outcome of a create attempt.
//
// Replayed is true when the idempotency key already held an identical request,
// in which case Key is the key minted the first time and Run is the stored
// record. The key never appears on a read.
type Creation struct {
	Run      Run
	Key      string
	Replayed bool
	// Stored reports that the run record exists in the store. It is the one
	// fact a caller needs after a failed create: a store error with Stored
	// false left nothing behind, so a caller holding budget may let it go.
	// The store sets it from the write itself, never from the error.
	Stored bool
}

// Store keeps run records and the idempotency outcomes that make retries safe.
type Store interface {
	// Replay returns the stored creation when idempotencyKey already holds an
	// identical requestHash, without minting or storing anything. A different
	// hash returns ErrIdempotencyConflict. A record left behind by a discarded
	// run is removed and reported as no outcome. The create handler calls this
	// before it reads the current factory snapshot, so a replay answers with
	// the stored body even after the agent it named was removed or renamed.
	Replay(ctx context.Context, idempotencyKey, requestHash string) (Creation, bool, error)
	// Create makes the idempotency decision and stores a new run.
	//
	// When idempotencyKey holds an identical requestHash, Create returns the
	// stored creation without calling mint. A different hash returns
	// ErrIdempotencyConflict. Otherwise Create calls mint once, stores the run
	// with its key, and returns the creation.
	Create(
		ctx context.Context,
		r Run,
		idempotencyKey, requestHash string,
		mint func(context.Context) (string, error),
	) (Creation, error)
	// Get returns the stored run.
	Get(ctx context.Context, id string) (Run, error)
	// All returns every stored run, in no particular order. Create uses it to
	// find an active coding run in the same workspace.
	All(ctx context.Context) ([]Run, error)
	// Update replaces the stored run.
	Update(ctx context.Context, r Run) error
	// Key returns the virtual key minted for id. It is used by revoke and by
	// the idempotent replay of create; it is never part of a read response.
	Key(ctx context.Context, id string) (string, error)
	// Discard removes the run and its idempotency record. The create handler
	// uses it when the workflow could not be started, so a retry starts a
	// fresh run instead of replaying one no workflow will finish.
	Discard(ctx context.Context, id, idempotencyKey string) error
	// ReleaseIdempotency removes the idempotency record for id but keeps the
	// run record and its key. The create handler uses it when the start failed
	// and the key could not be revoked: a retry must start a fresh run, while
	// the unrecovered key must stay discoverable through its run record.
	ReleaseIdempotency(ctx context.Context, id, idempotencyKey string) error
}

// Lease is a held cross-replica create lock. Release deletes the lease when
// this owner still holds it; releasing more than once is safe. Validate
// reports ErrLeaseLost when the owner can no longer prove it holds the lease,
// so callers must not persist or start work after a failed validation.
// FencingToken identifies this owner to the store's transactional checks; it
// is never a virtual key and must not be logged.
type Lease interface {
	Release()
	Validate(ctx context.Context) error
	FencingToken() string
}

// Locker is an optional Store capability for stores shared by several
// control-plane replicas. LockCreate serializes run creation for one
// Idempotency-Key, and LockWorkspaceCoding serializes coding-run creation for
// one workspace, from the replay check through workflow start and any failed
// start cleanup. A crash releases the lease when it expires.
type Locker interface {
	LockCreate(ctx context.Context, idempotencyKey string) (Lease, error)
	LockWorkspaceCoding(ctx context.Context, workspaceID string) (Lease, error)
}

type workspaceLeaseContextKey struct{}

// WithWorkspaceLease attaches a held coding-workspace lease to ctx. A store
// that supports fencing revalidates the lease token in the same transaction
// that persists a coding run, so a stale owner cannot write after another
// replica has taken the workspace lease over.
func WithWorkspaceLease(ctx context.Context, lease Lease) context.Context {
	if lease == nil {
		return ctx
	}
	return context.WithValue(ctx, workspaceLeaseContextKey{}, lease)
}

func workspaceLeaseFromContext(ctx context.Context) Lease {
	lease, _ := ctx.Value(workspaceLeaseContextKey{}).(Lease)
	return lease
}

// CodingRunLister is an optional Store capability that returns only the
// stored coding runs for one workspace, so the one-active-coding-run guard
// does not scan every run in a shared store.
type CodingRunLister interface {
	CodingRuns(ctx context.Context, workspaceID string) ([]Run, error)
}

// Projection supplies the status the client reads. The Temporal-backed
// implementation in temporal.go is the one the control plane serves.
type Projection interface {
	Get(ctx context.Context, id string) (Run, error)
}

// StartRequest is everything the control plane hands the run workflow when a
// run is created.
type StartRequest struct {
	// Run is the immutable run record. Status is pending; the workflow owns
	// every transition after this point. It carries the effective budget
	// (Run.BudgetUSD) and execution window (Run.TimeoutSeconds) the create
	// computed, so the workflow never reads the policy tree.
	Run Run
	// Namespace is where the run's Sandbox lives.
	Namespace string
	// Timeout bounds the pod and the claims token.
	Timeout time.Duration
	// Board is the workspace's board mapping pinned at create, or nil when
	// the workspace declares none. The workflow carries it, so a merge during
	// the run cannot change where the card lands.
	Board *BoardConfig
	// HumanColumns are the squad's human stage columns pinned at create. The
	// handoff never moves a card out of one, whatever kind of run it is: a
	// public create and a child run carry no started column, and a person
	// still decides when a card leaves a human stage. A human stage column is
	// named here whether or not it lists approvers.
	HumanColumns []string
	// RequiredChecks are the workspace's declared GitHub check names pinned at
	// create. The handoff reports them as ready or not ready on the card.
	RequiredChecks []string
	// ApprovalTimeout is how long the workflow waits for an approval decision
	// before it cancels the run. Zero means the workspace has no approval
	// gate. The window is a number, not the tree: a mid-run merge cannot
	// change an in-flight run.
	ApprovalTimeout time.Duration
	// SkillsConfigMap is the immutable ConfigMap the run mounts at /skills.
	// Pinning the name means a publish during the run cannot change content.
	SkillsConfigMap string
	// MCPServers are the declared endpoints and credential slots. Only slot
	// names travel; the adapter reads the platform-owned Secrets and renders
	// mcp.json into the run Secret, so no credential enters workflow input or
	// the run record.
	MCPServers map[string]mcpconfig.Server
	// Repository is the owner/name a coding run clones. It is platform
	// configuration; a team file cannot name one.
	Repository string
	// Lessons are the full selected lessons for the run. The workflow copies
	// them into sandbox.RunRequest.Lessons, and the run record carries only
	// their refs in Run.Lessons.
	Lessons []lesson.Selected
	// CardKey and FencingToken are the card claim fence the run carries. Empty
	// and zero mean a run with no card claim, which is the pre-claim path.
	CardKey      string
	FencingToken int64
	// Branch, PRUpdate and PRFeedback are set only for a follow-up run a card
	// starts from pull-request feedback or a board rework that reuses the
	// linked pull request. Feedback carries bounded review/rework context for
	// any coding run.
	Branch     string
	PRUpdate   bool
	PRFeedback *PRFeedback
	Feedback   string
}

// BoardConfig is a workspace's board mapping copied into a run at create.
//
// It is not part of the public run record: the run's external reference names
// the card, and the mapping is platform configuration. It travels through
// workflow input instead of a fresh read at handoff.
type BoardConfig struct {
	Provider      string `json:"provider"`
	ProjectNumber string `json:"project_number"`
	SuccessColumn string `json:"success_column"`
	FailureColumn string `json:"failure_column"`
}

// Column returns the column a run in status lands in for this mapping.
func (b BoardConfig) Column(status string) string {
	if status == "succeeded" {
		return b.SuccessColumn
	}
	return b.FailureColumn
}

// Workflow starts and cancels run workflows. The Temporal implementation
// lives in internal/workflow; handlers depend on this seam so tests need no
// server.
type Workflow interface {
	// Start starts the workflow for req.Run. Starting an already-running run
	// returns the existing execution instead of an error.
	Start(ctx context.Context, req StartRequest) error
	// Cancel requests cancellation of the workflow named by runID.
	Cancel(ctx context.Context, runID string) error
	// Approve signals an approval decision to the workflow named by runID.
	// The workflow ignores it when the run has no approval gate.
	Approve(ctx context.Context, runID string, decision ApprovalDecision, reason string) error
}

// View is the run workflow's query result.
//
// StatusHistory is diagnostic: it records each status the workflow wrote, in
// order, so tests and operators can see the sequence without replaying
// history.
type View struct {
	Run           Run      `json:"run"`
	StatusHistory []Status `json:"status_history,omitempty"`
}

var (
	// ErrNotFound reports a run id the store does not hold.
	ErrNotFound = errors.New("runs: run not found")
	// ErrIdempotencyConflict reports an Idempotency-Key reused with a
	// different request body.
	ErrIdempotencyConflict = errors.New("runs: idempotency key reused with a different request")
	// ErrLeaseLost reports that a cross-replica create lease is no longer
	// held by this owner.
	ErrLeaseLost = errors.New("runs: create lease lost")
)

// MemoryStore is the single-process Store for unit tests and in-process
// callers. A restart forgets the records and their keys; the control plane
// uses PostgresStore for durable shared state.
type MemoryStore struct {
	mu          sync.Mutex
	runs        map[string]*record
	idempotency map[string]*idempotencyRecord
}

type record struct {
	run Run
	key string
}

type idempotencyRecord struct {
	runID       string
	key         string
	requestHash string
}

var (
	_ Store      = (*MemoryStore)(nil)
	_ Projection = (*MemoryStore)(nil)
)

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		runs:        make(map[string]*record),
		idempotency: make(map[string]*idempotencyRecord),
	}
}

// Replay implements Store. It holds the lock so it sees one consistent
// idempotency decision with Create.
func (s *MemoryStore) Replay(ctx context.Context, idempotencyKey, requestHash string) (Creation, bool, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replayLocked(idempotencyKey, requestHash)
}

// replayLocked is the idempotency decision Create and Replay share. It removes
// an idempotency record whose run was discarded, so a retry can start fresh.
func (s *MemoryStore) replayLocked(idempotencyKey, requestHash string) (Creation, bool, error) {
	existing, ok := s.idempotency[idempotencyKey]
	if !ok {
		return Creation{}, false, nil
	}
	if existing.requestHash != requestHash {
		return Creation{}, false, ErrIdempotencyConflict
	}
	stored, ok := s.runs[existing.runID]
	if !ok {
		// A failed start can leave the idempotency record behind after its
		// run was discarded. Treat it as no outcome so the retry mints a
		// fresh key instead of failing forever on a run that no longer
		// exists.
		delete(s.idempotency, idempotencyKey)
		return Creation{}, false, nil
	}
	return Creation{Run: stored.run, Key: stored.key, Replayed: true, Stored: true}, true, nil
}

// Create implements Store. It holds the lock while minting so two writers
// cannot mint two keys for one idempotency key; the slice has one replica and
// a stubbed minter, and Phase 3 revisits the locking when the client does I/O.
func (s *MemoryStore) Create(
	ctx context.Context,
	r Run,
	idempotencyKey, requestHash string,
	mint func(context.Context) (string, error),
) (Creation, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if creation, found, err := s.replayLocked(idempotencyKey, requestHash); err != nil || found {
		return creation, err
	}

	if mint == nil {
		return Creation{}, errors.New("runs: Create requires a mint function")
	}
	key, err := mint(ctx)
	if err != nil {
		return Creation{}, err
	}
	if key == "" {
		return Creation{}, errors.New("runs: mint returned an empty key")
	}

	s.runs[r.ID] = &record{run: r, key: key}
	s.idempotency[idempotencyKey] = &idempotencyRecord{
		runID:       r.ID,
		key:         key,
		requestHash: requestHash,
	}
	return Creation{Run: r, Key: key, Stored: true}, nil
}

// Get implements Store and Projection.
func (s *MemoryStore) Get(_ context.Context, id string) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, ok := s.runs[id]
	if !ok {
		return Run{}, ErrNotFound
	}
	return stored.run, nil
}

// All implements Store.
func (s *MemoryStore) All(_ context.Context) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	all := make([]Run, 0, len(s.runs))
	for _, stored := range s.runs {
		all = append(all, stored.run)
	}
	return all, nil
}

// Update implements Store.
func (s *MemoryStore) Update(_ context.Context, r Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, ok := s.runs[r.ID]
	if !ok {
		return ErrNotFound
	}
	stored.run = r
	return nil
}

// Key implements Store.
func (s *MemoryStore) Key(_ context.Context, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, ok := s.runs[id]
	if !ok || stored.key == "" {
		return "", ErrNotFound
	}
	return stored.key, nil
}

// Discard implements Store. It is safe to call for a run that is already
// gone.
func (s *MemoryStore) Discard(_ context.Context, id, idempotencyKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.runs, id)
	if existing, ok := s.idempotency[idempotencyKey]; ok && existing.runID == id {
		delete(s.idempotency, idempotencyKey)
	}
	return nil
}

// ReleaseIdempotency implements Store. It is safe to call for a run that is
// already gone.
func (s *MemoryStore) ReleaseIdempotency(_ context.Context, id, idempotencyKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.idempotency[idempotencyKey]; ok && existing.runID == id {
		delete(s.idempotency, idempotencyKey)
	}
	return nil
}
