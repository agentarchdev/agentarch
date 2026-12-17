package runtimebuild

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	yaml "go.yaml.in/yaml/v3"
)

// Default worker lease and sweep lease durations.
const (
	DefaultLeaseTTL   = 2 * time.Minute
	DefaultSweepLease = 5 * time.Minute
)

// ErrDisabled is returned by read methods when the runtime builder is not
// effectively enabled (runtimeBuilder.enabled=false or provider=none).
var ErrDisabled = errors.New("runtime builder is not enabled in this deployment")

// Service owns runtime build creation, cancellation, pin retries, the base
// update sweep and the worker's dispatch/poll/pin loop. The API process calls
// the request-facing methods; only the WORKFLOW_WORKER process runs Tick.
type Service struct {
	Store       Store
	Config      Config
	Reader      ConfigRepositoryReader
	Builder     Builder
	PinProposer *PinProposer
	Now         func() time.Time
	Owner       string
	LeaseTTL    time.Duration
	AppSecret   string
	// Worker reports whether this process may dispatch builds, poll runs and
	// propose pins. The API process sets it from WORKFLOW_WORKER; service
	// construction defaults it to true for tests and worker processes.
	Worker bool
}

// NewService returns a service with defaults applied.
func NewService(cfg Config, store Store, reader ConfigRepositoryReader, builder Builder, proposer *PinProposer, owner string) *Service {
	if strings.TrimSpace(owner) == "" {
		owner = "runtime-builder"
	}
	return &Service{
		Store:       store,
		Config:      cfg.Normalize(),
		Reader:      reader,
		Builder:     builder,
		PinProposer: proposer,
		Now:         func() time.Time { return time.Now().UTC() },
		Owner:       owner,
		LeaseTTL:    DefaultLeaseTTL,
		Worker:      true,
	}
}

func (s *Service) enabled() bool { return s.cfg().EffectiveEnabled() }

// Enabled reports whether the runtime builder is enabled in this deployment.
func (s *Service) Enabled() bool { return s.enabled() }

func disabledFailure() *FailureError {
	return &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
		Reason: "bad_request", Message: ErrDisabled.Error()}
}

func workerDisabledFailure() *FailureError {
	return &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
		Reason: "bad_request", Message: "runtime builder worker is not enabled in this process"}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) leaseTTL() time.Duration {
	if s.LeaseTTL > 0 {
		return s.LeaseTTL
	}
	return DefaultLeaseTTL
}

func (s *Service) cfg() Config { return s.Config.Normalize() }

// Create validates and persists a queued build request.
func (s *Service) Create(ctx context.Context, req CreateRequest, requestedBy RequestedBy, idempotencyKey string) (Build, *FailureError) {
	cfg := s.cfg()
	if !cfg.EffectiveEnabled() {
		return Build{}, disabledFailure()
	}
	if !cfg.Configured() {
		return Build{}, &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
			Reason: "bad_request", Message: "runtime builder is not configured: set the platform harness base and builder values"}
	}
	if s.Reader == nil {
		return Build{}, &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
			Reason: "bad_request", Message: "runtime builder has no config-repository reader"}
	}
	prepared, failure := ValidateCreate(ctx, cfg, s.Reader, req, requestedBy)
	if failure != nil {
		return Build{}, failure
	}
	build, _, err := s.Store.CreateBuild(ctx, prepared, idempotencyKey, s.now())
	if err != nil {
		switch {
		case errors.Is(err, ErrIdempotencyConflict):
			return Build{}, &FailureError{Status: http.StatusConflict, Stage: StageValidation,
				Reason: "bad_request", Message: "Idempotency-Key was reused with a different request body"}
		case errors.Is(err, ErrActiveConflict):
			return Build{}, &FailureError{Status: http.StatusConflict, Stage: StageValidation,
				Reason: "bad_request", Message: "another build is already active for this runtime"}
		}
		return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "persist runtime build failed"}
	}
	return build, nil
}

// Get returns one build record.
func (s *Service) Get(ctx context.Context, id string) (Build, error) {
	if !s.enabled() {
		return Build{}, ErrDisabled
	}
	return s.Store.GetBuild(ctx, id)
}

// List returns bounded, filtered build records.
func (s *Service) List(ctx context.Context, filter ListFilter) (BuildList, *FailureError) {
	if !s.enabled() {
		return BuildList{}, disabledFailure()
	}
	normalized, failure := NormalizeListFilter(filter)
	if failure != nil {
		return BuildList{}, failure
	}
	list, err := s.Store.ListBuilds(ctx, normalized)
	if err != nil {
		if errors.Is(err, ErrInvalidCursor) {
			return BuildList{}, NewValidationError("bad_request", "invalid pagination cursor")
		}
		return BuildList{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "list runtime builds failed"}
	}
	return list, nil
}

// Cancel requests cancellation. A queued build is canceled locally; a
// dispatched build also asks GitHub to cancel the workflow run. Terminal
// builds return a 409 failure. Pin state is never mutated.
func (s *Service) Cancel(ctx context.Context, id string) (Build, *FailureError) {
	if !s.enabled() {
		return Build{}, disabledFailure()
	}
	now := s.now()
	build, err := s.Store.CancelBuild(ctx, id, now)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Build{}, &FailureError{Status: http.StatusNotFound, Stage: StageValidation,
				Reason: "bad_request", Message: "runtime build not found"}
		}
		if errors.Is(err, ErrNotCancelable) {
			return Build{}, &FailureError{Status: http.StatusConflict, Stage: StageValidation,
				Reason: "bad_request", Message: "runtime build is already terminal and cannot be canceled"}
		}
		return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "cancel runtime build failed"}
	}
	if build.CancelPending && build.WorkflowRunID != 0 && s.Builder != nil && s.Worker {
		if err := s.Builder.CancelRun(ctx, build.WorkflowRunID); err == nil {
			_ = s.Store.ClearCancelPending(ctx, build.ID, now)
			build.CancelPending = false
		}
	}
	return build, nil
}

// RetryPin re-emits the pin PR for a build whose image succeeded but pin
// proposal failed. It reuses the stored digest, never rebuilds, and is
// idempotent for a build whose pin is already open.
func (s *Service) RetryPin(ctx context.Context, id string) (Build, *FailureError) {
	if !s.enabled() {
		return Build{}, disabledFailure()
	}
	now := s.now()
	lease := s.leaseTTL()
	if !s.Worker {
		// Leave the lease expired so a worker process claims the pin attempt on
		// its next tick; the API process never finalizes pins.
		lease = 0
	}
	build, retried, err := s.Store.RetryPin(ctx, id, s.Owner, now, lease)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			return Build{}, &FailureError{Status: http.StatusNotFound, Stage: StagePin,
				Reason: "pin_pr_failed", Message: "runtime build not found"}
		case errors.Is(err, ErrPinNotRetryable):
			return Build{}, &FailureError{Status: http.StatusConflict, Stage: StagePin,
				Reason: "pin_pr_failed", Message: "runtime build has no verified image with a failed pin to retry"}
		case errors.Is(err, ErrLeaseLost):
			current, getErr := s.Get(ctx, id)
			if errors.Is(getErr, ErrDisabled) {
				return Build{}, disabledFailure()
			}
			if getErr != nil {
				return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StagePin,
					Reason: "pin_pr_failed", Message: "load runtime build failed"}
			}
			return current, nil
		}
		return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StagePin,
			Reason: "pin_pr_failed", Message: "retry runtime build pin failed"}
	}
	if !retried || !s.Worker {
		return build, nil
	}
	updated, perr := s.finalizePin(ctx, build)
	if perr != nil {
		return Build{}, perr
	}
	return updated, nil
}

// RunOnce performs one worker tick: cancel pending GitHub runs, recover
// interrupted pin attempts, dispatch queued builds, and poll active runs.
func (s *Service) RunOnce(ctx context.Context) error {
	if !s.enabled() || !s.Worker {
		return nil
	}
	now := s.now()
	lease := s.leaseTTL()
	// Cancel pending (bounded).
	for i := 0; i < 20; i++ {
		build, ok, err := s.Store.TakeCancelPending(ctx, s.Owner, now, lease)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if s.Builder != nil && build.WorkflowRunID != 0 {
			_ = s.Builder.CancelRun(ctx, build.WorkflowRunID)
		}
		_ = s.Store.FinishCancel(ctx, build.ID, s.Owner, now)
	}
	// Recover interrupted pin attempts.
	for i := 0; i < 20; i++ {
		build, ok, err := s.Store.ClaimPinning(ctx, s.Owner, now, lease)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if _, perr := s.finalizePin(ctx, build); perr != nil {
			// finalizePin records pin failure on the record; keep going.
			_ = perr
		}
	}
	// Dispatch queued builds subject to concurrency.
	for i := 0; i < 20; i++ {
		build, ok, err := s.Store.ClaimQueued(ctx, s.Owner, now, lease, s.cfg().Concurrency)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		s.dispatch(ctx, build)
	}
	// Poll active workflow runs.
	for i := 0; i < 20; i++ {
		build, ok, err := s.Store.ClaimPoll(ctx, s.Owner, now, lease)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		s.poll(ctx, build)
	}
	return nil
}

// PollOnce forces one worker cycle and returns the named build's latest
// record, for the internal operations/test route.
func (s *Service) PollOnce(ctx context.Context, id string) (Build, *FailureError) {
	if !s.enabled() {
		return Build{}, disabledFailure()
	}
	if !s.Worker {
		return Build{}, workerDisabledFailure()
	}
	if _, err := s.Store.GetBuild(ctx, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Build{}, &FailureError{Status: http.StatusNotFound, Stage: StagePoll,
				Reason: "github_api_failed", Message: "runtime build not found"}
		}
		return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StagePoll,
			Reason: "github_api_failed", Message: "load runtime build failed"}
	}
	if err := s.RunOnce(ctx); err != nil {
		return Build{}, &FailureError{Status: http.StatusInternalServerError, Stage: StagePoll,
			Reason: "github_api_failed", Message: Scrub(err.Error())}
	}
	build, err := s.Store.GetBuild(ctx, id)
	if err != nil {
		return Build{}, &FailureError{Status: http.StatusNotFound, Stage: StagePoll,
			Reason: "github_api_failed", Message: "runtime build not found"}
	}
	return build, nil
}

func (s *Service) dispatch(ctx context.Context, build Build) {
	now := s.now()
	if s.Builder == nil {
		s.failLeased(ctx, build, StageDispatch, "app_not_configured", nil, "", "runtime builder has no build host configured", now)
		return
	}
	run, err := s.Builder.Dispatch(ctx, build)
	if err != nil {
		reason, message := ClassifyDispatchError(err)
		s.failLeased(ctx, build, StageDispatch, reason, nil, "", message, now)
		return
	}
	_, err = s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		b.Status = StatusDispatching
		b.AddStage(StageDispatch, "workflow dispatched", now)
		if run.ID != 0 {
			b.WorkflowRunID = run.ID
			b.WorkflowRunURL = run.HTMLURL
		}
		if b.DispatchStartedAt == nil {
			b.DispatchStartedAt = timePtr(now)
		}
		next := now.Add(s.cfg().PollInterval)
		b.PollAfter = &next
		b.LeaseOwner = ""
		b.LeaseUntil = nil
		return nil
	})
	_ = err
}

func (s *Service) failLeased(ctx context.Context, build Build, stage, reason string, step *int, platform, message string, now time.Time) {
	_, _ = s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		b.SetFailure(stage, reason, step, platform, message, now)
		return nil
	})
}

func (s *Service) poll(ctx context.Context, build Build) {
	now := s.now()
	cfg := s.cfg()
	if s.Builder == nil {
		s.failLeased(ctx, build, StagePoll, "github_api_failed", nil, "", "runtime builder has no build host configured", now)
		return
	}
	timeout := cfg.BuildTimeout
	// Count a poll attempt only when a dispatch was started; a recovered
	// build without a timestamp gets one now.
	startedAt := now
	if build.DispatchStartedAt != nil {
		startedAt = *build.DispatchStartedAt
	}

	runID := build.WorkflowRunID
	var run WorkflowRun
	if runID == 0 {
		foundRun, found, err := s.Builder.FindRun(ctx, build.ID)
		if err != nil {
			s.failLeased(ctx, build, StagePoll, "github_api_failed", nil, "", Scrub(err.Error()), now)
			return
		}
		if !found {
			if now.Sub(startedAt) > timeout {
				s.failLeased(ctx, build, StageRunner, "timeout", nil, "", "workflow run was not found before the build timeout", now)
				return
			}
			s.reschedule(ctx, build, now, "waiting for workflow run to appear")
			return
		}
		runID = foundRun.ID
		run = foundRun
	} else {
		got, err := s.Builder.GetRun(ctx, runID)
		if err != nil {
			s.failLeased(ctx, build, StagePoll, "github_api_failed", nil, "", Scrub(err.Error()), now)
			return
		}
		run = got
	}

	if !RunFinished(run) {
		if now.Sub(startedAt) > timeout {
			_ = s.Builder.CancelRun(ctx, runID)
			s.failLeased(ctx, build, StageRunner, "timeout", nil, "", "workflow run exceeded the build timeout", now)
			return
		}
		_, _ = s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
			if b.Status == StatusDispatching {
				b.Status = StatusBuilding
				b.AddStage(StageRunner, "workflow run in progress", now)
			}
			b.WorkflowRunID = runID
			if run.HTMLURL != "" {
				b.WorkflowRunURL = run.HTMLURL
			}
			next := now.Add(cfg.PollInterval)
			b.PollAfter = &next
			b.LeaseOwner = ""
			b.LeaseUntil = nil
			return nil
		})
		return
	}

	// Finished: download the log and result artifact once.
	logText, jobID := s.fetchLog(ctx, runID, build, cfg)
	artifacts, err := s.Builder.ListArtifacts(ctx, runID)
	if err != nil {
		s.failWithLog(ctx, build, logText, jobID, StagePoll, "artifact_download_failed", nil, "", Scrub(err.Error()), now)
		return
	}
	var artifact *WorkflowArtifact
	for i := range artifacts {
		if artifacts[i].Name == ArtifactName && !artifacts[i].Expired {
			artifact = &artifacts[i]
			break
		}
	}
	conclusion := strings.ToLower(run.Conclusion)
	if artifact == nil {
		switch conclusion {
		case "success":
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "artifact_missing", nil, "",
				"workflow succeeded but uploaded no runtime-build-result artifact", now)
		case "cancelled", "canceled":
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "canceled", nil, "",
				"workflow run was canceled", now)
		case "timed_out":
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "timeout", nil, "",
				"workflow run timed out", now)
		default:
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "workflow_failed", nil, "",
				"workflow run failed with conclusion "+run.Conclusion, now)
		}
		return
	}
	archive, err := s.Builder.DownloadArtifact(ctx, *artifact, 2<<20)
	if err != nil {
		s.failWithLog(ctx, build, logText, jobID, StagePoll, "artifact_download_failed", nil, "", Scrub(err.Error()), now)
		return
	}
	result, err := ParseResultArtifact(archive, 2<<20)
	if err != nil {
		s.failWithLog(ctx, build, logText, jobID, StageRunner, "result_invalid", nil, "", Scrub(err.Error()), now)
		return
	}
	if logText == "" && result.LogsExcerpt != "" {
		logText = ScrubAndBound(result.LogsExcerpt, cfg.LogLimitBytes)
	}
	// The workflow run's conclusion is authoritative when it failed without
	// a structured result failure.
	if conclusion != "success" && result.Status == ResultSuccess {
		switch conclusion {
		case "cancelled", "canceled":
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "canceled", nil, "", "workflow run was canceled", now)
		case "timed_out":
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "timeout", nil, "", "workflow run timed out", now)
		default:
			s.failWithLog(ctx, build, logText, jobID, StageRunner, "workflow_failed", nil, "",
				"workflow run failed with conclusion "+run.Conclusion, now)
		}
		return
	}
	if failure := ValidateResult(build, result); failure != nil {
		s.failWithLog(ctx, build, logText, jobID, failure.Stage, failure.Reason, failure.Step, failure.Platform, failure.Message, now)
		return
	}

	// Persist the verified image, then propose the pin.
	updated, err := s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		b.Image.Digest = result.ImageDigest
		b.Image.PlatformDigests = result.PlatformDigests
		b.ProvenanceRef = result.ProvenanceRef
		b.SBOMRef = result.SBOMRef
		b.Signature = NormalizeSignatureStatus(result.SignatureStatus)
		b.SignatureRef = result.SignatureRef
		b.WorkflowJobID = jobID
		b.ArtifactID = artifact.ID
		b.WorkflowRunID = runID
		if run.HTMLURL != "" {
			b.WorkflowRunURL = run.HTMLURL
		}
		b.LogText = logText
		if b.BuiltAt == nil {
			b.BuiltAt = timePtr(now)
		}
		b.Status = StatusPinning
		b.Stage = StagePin
		b.Pin.State = PinPending
		b.Pin.Repository = b.Recipe.Repository
		b.PinError = ""
		b.AddStage(StagePin, "image verified; proposing pin", now)
		return nil
	})
	if err != nil {
		return // lease lost or canceled: ignore the late artifact
	}
	_, _ = s.finalizePin(ctx, updated)
}

func (s *Service) reschedule(ctx context.Context, build Build, now time.Time, detail string) {
	cfg := s.cfg()
	_, _ = s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		if build.WorkflowRunID != 0 {
			b.WorkflowRunID = build.WorkflowRunID
		}
		if b.DispatchStartedAt == nil {
			b.DispatchStartedAt = timePtr(now)
		}
		if detail != "" && (len(b.StageHistory) == 0 || b.StageHistory[len(b.StageHistory)-1].Detail != detail) {
			b.AddStage(StageRunner, detail, now)
		}
		next := now.Add(cfg.PollInterval)
		b.PollAfter = &next
		b.LeaseOwner = ""
		b.LeaseUntil = nil
		return nil
	})
}

func (s *Service) fetchLog(ctx context.Context, runID int64, build Build, cfg Config) (string, int64) {
	jobs, err := s.Builder.ListJobs(ctx, runID)
	if err != nil || len(jobs) == 0 {
		return "", 0
	}
	chosen := jobs[0]
	for _, job := range jobs {
		if strings.EqualFold(job.Conclusion, "failure") ||
			strings.EqualFold(job.Conclusion, "success") {
			chosen = job
			break
		}
	}
	raw, err := s.Builder.GetJobLog(ctx, chosen.ID, cfg.LogLimitBytes)
	if err != nil {
		return "", chosen.ID
	}
	return ScrubAndBound(raw, cfg.LogLimitBytes), chosen.ID
}

func (s *Service) failWithLog(ctx context.Context, build Build, logText string, jobID int64, stage, reason string, step *int, platform, message string, now time.Time) {
	_, _ = s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		if logText != "" {
			b.LogText = logText
		}
		if jobID != 0 {
			b.WorkflowJobID = jobID
		}
		b.SetFailure(stage, reason, step, platform, message, now)
		return nil
	})
}

// finalizePin invokes the pin proposer and records the outcome. The build
// must be leased by this service under StatusPinning.
func (s *Service) finalizePin(ctx context.Context, build Build) (Build, *FailureError) {
	if !s.Worker {
		return build, nil
	}
	now := s.now()
	if s.PinProposer == nil {
		updated, _ := s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
			b.Pin.State = PinFailed
			b.PinError = "pin proposer is not configured"
			b.SetFailure(StagePin, "pin_pr_failed", nil, "", "pin proposer is not configured", now)
			return nil
		})
		return updated, nil
	}
	proposal, perr := s.PinProposer.Propose(ctx, build)
	if perr != nil {
		message := Scrub(Truncate(perr.Message, MaxFailureMessage))
		updated, _ := s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
			b.Pin.State = PinFailed
			b.Pin.Repository = b.Recipe.Repository
			b.PinError = message
			b.SetFailure(StagePin, perr.Reason, nil, "", message, now)
			return nil
		})
		return updated, nil
	}
	updated, err := s.Store.UpdateLeased(ctx, build.ID, s.Owner, now, s.leaseTTL(), func(b *Build) error {
		b.Status = StatusSucceeded
		b.Stage = StageComplete
		b.TerminalAt = timePtr(now)
		b.Failure = nil
		b.Pin.State = proposal.State
		if b.Pin.State == "" {
			b.Pin.State = PinOpen
		}
		b.Pin.Repository = proposal.Repository
		b.Pin.Branch = proposal.Branch
		b.Pin.PRURL = proposal.PRURL
		b.Pin.PRNumber = proposal.PRNumber
		b.PinError = ""
		b.LeaseOwner = ""
		b.LeaseUntil = nil
		b.AddStage(StageComplete, "pin pull request open", now)
		return nil
	})
	if err != nil {
		return Build{}, nil
	}
	if len(proposal.Superseded) > 0 {
		_ = s.Store.MarkPinsSuperseded(ctx, proposal.Repository, proposal.Superseded, now)
	}
	return updated, nil
}

// BaseUpdate runs one base-change sweep. When the configured platform base
// matches the recorded current base it is a no-op (detect once). dry_run
// reports affected recipes without writing records or advancing state.
func (s *Service) BaseUpdate(ctx context.Context, req BaseUpdateRequest) (BaseUpdateReport, *FailureError) {
	cfg := s.cfg()
	if !cfg.EffectiveEnabled() {
		return BaseUpdateReport{}, disabledFailure()
	}
	if !cfg.Configured() {
		return BaseUpdateReport{}, &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
			Reason: "bad_request", Message: "runtime builder is not configured: set the platform harness base"}
	}
	newBase := cfg.HarnessBase
	if requested := strings.TrimSpace(req.BaseDigest); requested != "" {
		if requested != splitDigest(cfg.HarnessBase) {
			return BaseUpdateReport{}, NewValidationError("bad_request",
				"base_digest %q does not match the configured platform harness base digest %s",
				requested, splitDigest(cfg.HarnessBase))
		}
	}
	if s.Reader == nil {
		return BaseUpdateReport{}, &FailureError{Status: http.StatusServiceUnavailable, Stage: StageValidation,
			Reason: "bad_request", Message: "runtime builder has no config-repository reader"}
	}
	now := s.now()
	owner := s.Owner + ":base-sweep"
	claimed, err := s.Store.ClaimBaseSweep(ctx, owner, now, DefaultSweepLease)
	if err != nil {
		return BaseUpdateReport{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "claim base sweep lock failed"}
	}
	if !claimed {
		return BaseUpdateReport{BaseDigest: splitDigest(newBase), DryRun: req.DryRun, Changed: false,
			Affected: []BaseUpdateAction{}, Skipped: []BaseUpdateSkipped{{Runtime: "*", Reason: "base sweep already in progress"}}}, nil
	}
	state, err := s.Store.GetBaseState(ctx)
	if err != nil {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return BaseUpdateReport{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "read runtime base state failed"}
	}
	report := BaseUpdateReport{
		BaseDigest: splitDigest(newBase),
		Previous:   state.CurrentBaseDigest,
		DryRun:     req.DryRun,
		Affected:   []BaseUpdateAction{},
		Skipped:    []BaseUpdateSkipped{},
	}
	if state.CurrentBaseDigest == splitDigest(newBase) {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		if state.AppliedAt != nil {
			report.AppliedAt = state.AppliedAt
		}
		report.Changed = false
		return report, nil
	}
	report.Changed = true

	defaultBranch, err := s.Reader.DefaultBranch(ctx, cfg.ConfigRepository)
	if err != nil {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return BaseUpdateReport{}, &FailureError{Status: http.StatusBadGateway, Stage: StageRecipeFetch,
			Reason: "fetch_failed", Message: Scrub(err.Error())}
	}
	defaultHead, err := s.Reader.BranchHead(ctx, cfg.ConfigRepository, defaultBranch)
	if err != nil {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return BaseUpdateReport{}, &FailureError{Status: http.StatusBadGateway, Stage: StageRecipeFetch,
			Reason: "fetch_failed", Message: Scrub(err.Error())}
	}
	names, err := s.Reader.ListRecipes(ctx, cfg.ConfigRepository, defaultHead)
	if err != nil {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return BaseUpdateReport{}, &FailureError{Status: http.StatusBadGateway, Stage: StageRecipeFetch,
			Reason: "fetch_failed", Message: Scrub(err.Error())}
	}
	requestedBy := RequestedBy{Subject: "system:runtime-builder"}
	retryableSkip := false
	for _, name := range names {
		recipePath := RecipeFileName(name)
		raw, err := s.Reader.ReadRecipe(ctx, cfg.ConfigRepository, defaultHead, recipePath)
		if err != nil {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "recipe_fetch_failed"})
			retryableSkip = true
			continue
		}
		var header struct {
			Name string `yaml:"name"`
			Base string `yaml:"base"`
		}
		if err := yaml.Unmarshal(raw, &header); err != nil {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "recipe_invalid"})
			continue
		}
		if header.Name != name {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "recipe_name_mismatch"})
			continue
		}
		headerBase := strings.TrimSpace(header.Base)
		if factory.IsPlaceholderHarnessBase(headerBase) {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "placeholder_base"})
			continue
		}
		baseRef, parseErr := factory.ParseImageReference(headerBase)
		configuredRef, configuredErr := factory.ParseImageReference(newBase)
		if parseErr != nil || configuredErr != nil {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "recipe_invalid"})
			continue
		}
		if baseRef.Repository != configuredRef.Repository {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "base_not_harness"})
			continue
		}
		oldDigest := baseRef.Digest
		if oldDigest == configuredRef.Digest {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "current_base"})
			continue
		}
		if _, errs := factory.ValidateRecipe(recipePath, raw, factory.RecipeValidationOptions{
			HarnessBase: header.Base, ExpectedName: name,
		}); len(errs) > 0 {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "recipe_invalid"})
			continue
		}
		pinExists, err := s.Reader.PathExists(ctx, cfg.ConfigRepository, defaultHead, PinFileName(name))
		if err != nil {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "pin_check_failed"})
			retryableSkip = true
			continue
		}
		if !pinExists {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "never_pinned"})
			continue
		}
		prepared, failure := PrepareBaseUpdate(cfg, cfg.ConfigRepository, defaultHead, name, recipePath,
			oldDigest, newBase, raw, requestedBy)
		if failure != nil {
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: failure.Reason})
			continue
		}
		if req.DryRun {
			report.Affected = append(report.Affected, BaseUpdateAction{
				Runtime: name, PreviousBaseDigest: oldDigest, Action: "would_create",
			})
			continue
		}
		idempotencyKey := "base-update:" + name + ":" + splitDigest(newBase) + ":" + shortDigest(prepared.RecipeDigest)
		build, created, err := s.Store.CreateBuild(ctx, prepared, idempotencyKey, now)
		if err != nil {
			retryableSkip = true
			if errors.Is(err, ErrActiveConflict) {
				report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "active_build"})
				continue
			}
			report.Skipped = append(report.Skipped, BaseUpdateSkipped{Runtime: name, Reason: "build_create_failed"})
			continue
		}
		action := BaseUpdateAction{
			Runtime: name, PreviousBaseDigest: oldDigest, BuildID: build.ID, Status: build.Status,
		}
		if created {
			action.Action = "created"
		} else {
			action.Action = "existing"
		}
		report.Affected = append(report.Affected, action)
	}
	if req.DryRun {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return report, nil
	}
	if retryableSkip {
		// Keep the previous current_base_digest so the next sweep (or a manual
		// trigger) retries the skipped recipes for this base change.
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return report, nil
	}
	applied := timePtr(now)
	if err := s.Store.CompleteBaseSweep(ctx, owner, now, BaseState{
		CurrentBaseDigest: splitDigest(newBase),
		LastSeenDigest:    splitDigest(newBase),
		AppliedAt:         applied,
	}); err != nil {
		_ = s.Store.ReleaseBaseSweep(ctx, owner)
		return BaseUpdateReport{}, &FailureError{Status: http.StatusInternalServerError, Stage: StageValidation,
			Reason: "bad_request", Message: "record runtime base state failed"}
	}
	report.AppliedAt = applied
	return report, nil
}

func splitDigest(reference string) string {
	_, digest := splitReference(reference)
	return digest
}
