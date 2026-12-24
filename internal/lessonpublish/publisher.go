package lessonpublish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/lessonapp"
)

// Publication statuses recorded in PublishOutcome.
const (
	StatusPublished   = "published"
	StatusAlreadyOpen = "already_open"
	StatusRejected    = "rejected"
	StatusFailed      = "failed"
)

// Publication modes recorded in PublishOutcome.
const (
	ModeCreated    = "created"
	ModeReaffirmed = "reaffirmed"
	ModeSuperseded = "superseded"
)

// Retirement statuses recorded in the retire record.
const (
	RetireStatusRetired     = "retired"
	RetireStatusNoCandidate = "no_candidate"
	RetireStatusFailed      = "failed"
)

// Fixed publication wording from the specification and plan.
const (
	AlreadyOpenFormat = "lesson candidate for %s is already open at #%d; no duplicate"
	WithdrawnMessage  = "Review dismissed; lesson candidate withdrawn."
)

// Input is one validated lesson candidate plus the trusted provenance the PR
// body needs. The lesson turn never supplies the provenance fields.
type Input struct {
	RejectionID    string           `json:"rejection_id"`
	Workspace      string           `json:"workspace"`
	Role           string           `json:"role"`
	Trigger        string           `json:"trigger"`
	AppliesTo      lesson.AppliesTo `json:"applies_to"`
	Text           string           `json:"text"`
	ExpiresInDays  int              `json:"expires_in_days"`
	Supersedes     string           `json:"supersedes,omitempty"`
	EvidenceDigest string           `json:"evidence_digest"`
	Model          string           `json:"model"`
	KeyAlias       string           `json:"key_alias"`
	RunID          string           `json:"run_id"`
	ClaimID        string           `json:"claim_id,omitempty"`
	CardURL        string           `json:"card_url,omitempty"`
	PullRequest    string           `json:"pull_request,omitempty"`
	ReviewID       string           `json:"review_id,omitempty"`
	ReviewURL      string           `json:"review_url,omitempty"`
	DeliveryID     string           `json:"delivery_id,omitempty"`
	Reviewer       string           `json:"reviewer"`
	ReviewedAt     time.Time        `json:"reviewed_at"`
	Reason         string           `json:"reason,omitempty"`
	Now            time.Time        `json:"now,omitempty"`
}

// Result is the outcome of one publish attempt, before it is recorded as a
// PublishOutcome.
type Result struct {
	Status   string `json:"status"`
	Mode     string `json:"mode,omitempty"`
	LessonID string `json:"lesson_id,omitempty"`
	Path     string `json:"path,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	PRNumber int    `json:"pr_number,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Message  string `json:"message,omitempty"`
}

// RetireInput names the candidate retirement should withdraw.
type RetireInput struct {
	RejectionID string `json:"rejection_id"`
	PRNumber    int    `json:"pr_number,omitempty"`
	PRURL       string `json:"pr_url,omitempty"`
}

// RetireResult is the outcome of one retirement attempt.
type RetireResult struct {
	Status  string `json:"status"`
	PRURL   string `json:"pr_url,omitempty"`
	Message string `json:"message,omitempty"`
}

// DismissalCheck reports whether an explicit review dismissal is recorded for
// a rejection. Publish re-reads it immediately before the first remote write
// and again after creating the draft PR. A nil check fails closed.
type DismissalCheck func(ctx context.Context, rejectionID string) (bool, error)

// Publisher turns a validated candidate into at most one draft lesson PR.
type Publisher struct {
	Client     *Client
	Repository string
	Now        func() time.Time
	// Dismissed is the explicit dismissal check used by Publish. It must be
	// wired in production; a nil check fails closed before any write.
	Dismissed DismissalCheck
}

func (p *Publisher) repository() string {
	if p != nil && strings.TrimSpace(p.Repository) != "" {
		return strings.TrimSpace(p.Repository)
	}
	return lessonapp.ConfigRepository
}

func (p *Publisher) now(input time.Time) time.Time {
	if !input.IsZero() {
		return input.UTC().Truncate(time.Second)
	}
	if p != nil && p.Now != nil {
		return p.Now().UTC().Truncate(time.Second)
	}
	return time.Now().UTC().Truncate(time.Second)
}

func (p *Publisher) failure(lessonID string, err error) Result {
	return Result{
		Status:   StatusFailed,
		LessonID: lessonID,
		Message:  fmt.Sprintf("lesson candidate %s was not published: %v", lessonID, err),
	}
}

func (p *Publisher) dismissed(ctx context.Context, rejectionID string) (bool, error) {
	if p == nil || p.Dismissed == nil {
		return false, errors.New("lessonpublish: review dismissal check is not configured")
	}
	dismissed, err := p.Dismissed(ctx, rejectionID)
	if err != nil {
		return false, err
	}
	return dismissed, nil
}

func appendWithdrawn(body string) string {
	if strings.Contains(body, WithdrawnMessage) {
		return body
	}
	if strings.TrimSpace(body) == "" {
		return WithdrawnMessage
	}
	return strings.TrimRight(body, "\n") + "\n\n" + WithdrawnMessage
}

// Publish validates the candidate against the configuration repository's
// current default branch, then creates one branch, writes one file and opens
// one draft PR. Operational failures return a failed result for the workflow
// to record; there is no retry loop and no ready, approve, merge or delete
// call anywhere in this path.
func (p *Publisher) Publish(ctx context.Context, in Input) (Result, error) {
	id, err := prepareInput(&in, p.now(in.Now))
	if err != nil {
		return Result{Status: StatusRejected, LessonID: id, Message: err.Error()}, nil
	}
	branch, err := BranchForRejection(in.RejectionID)
	if err != nil {
		return Result{Status: StatusRejected, LessonID: id, Message: err.Error()}, nil
	}
	if p == nil || p.Client == nil {
		return Result{Status: StatusFailed, LessonID: id,
			Message: fmt.Sprintf("lesson candidate %s was not published: the publisher is not configured", id)}, nil
	}
	repository := p.repository()
	open, err := p.Client.ListOpenPRs(ctx, repository)
	if err != nil {
		return p.failure(id, err), nil
	}
	if pr, ok := findOpenPR(open, branch); ok {
		return Result{
			Status:   StatusAlreadyOpen,
			LessonID: id,
			PRURL:    pr.HTMLURL,
			PRNumber: pr.Number,
			Branch:   branch,
			Message:  fmt.Sprintf(AlreadyOpenFormat, in.RejectionID, pr.Number),
		}, nil
	}
	defaultBranch, headSHA, err := p.Client.GetDefaultBranchHead(ctx, repository)
	if err != nil {
		return p.failure(id, err), nil
	}
	existing, totalBytes, err := p.loadExisting(ctx, repository, defaultBranch, in.Workspace)
	if err != nil {
		return p.failure(id, err), nil
	}
	shared, _, err := p.loadExisting(ctx, repository, defaultBranch, lesson.SharedWorkspace)
	if err != nil {
		return p.failure(id, err), nil
	}
	roles, stages, err := p.loadSquad(ctx, repository, defaultBranch, in.Workspace)
	if err != nil {
		return p.failure(id, err), nil
	}
	plan, rejectionMessage := planLesson(in, id, existing, shared, totalBytes, roles, stages)
	if rejectionMessage != "" {
		return Result{
			Status: StatusRejected, LessonID: id, Path: plan.path, Message: rejectionMessage,
		}, nil
	}
	// Re-read the explicit dismissal signal immediately before the first
	// remote write. A dismissal that arrived during the reads stops the
	// publish with no branch, file or pull request.
	dismissed, err := p.dismissed(ctx, in.RejectionID)
	if err != nil {
		return p.failure(id, fmt.Errorf("check review dismissal: %w", err)), nil
	}
	if dismissed {
		return Result{
			Status:   StatusRejected,
			LessonID: plan.lessonID,
			Path:     plan.path,
			Branch:   branch,
			Message:  fmt.Sprintf("lesson candidate %s was not published: review was dismissed", plan.lessonID),
		}, nil
	}
	if err := p.Client.CreateBranch(ctx, repository, branch, headSHA); err != nil {
		return p.failure(id, err), nil
	}
	if err := p.Client.PutFile(ctx, repository, branch, plan.path, plan.commitMessage, plan.content, plan.sha); err != nil {
		return p.failure(id, err), nil
	}
	body := BuildPRBody(in, plan.lessonID)
	pr, err := p.Client.CreateDraftPR(ctx, repository, CreateDraftPRInput{
		Title: PRTitle(in.Text),
		Body:  body,
		Head:  branch,
		Base:  defaultBranch,
	})
	if err != nil {
		return p.failure(id, err), nil
	}
	// Re-read the dismissal after creating the draft PR. A dismissal that
	// raced the write closes the just-created draft instead of leaving an
	// open orphan for a dismissed review.
	dismissed, err = p.dismissed(ctx, in.RejectionID)
	if err != nil {
		return Result{
			Status:   StatusFailed,
			LessonID: plan.lessonID,
			Path:     plan.path,
			PRURL:    pr.HTMLURL,
			PRNumber: pr.Number,
			Branch:   branch,
			Message: fmt.Sprintf(
				"lesson candidate %s was not published: check review dismissal after creating draft pull request #%d: %v",
				plan.lessonID, pr.Number, err,
			),
		}, nil
	}
	if dismissed {
		if closeErr := p.Client.CloseDraftPR(ctx, repository, pr.Number, appendWithdrawn(body)); closeErr != nil {
			return Result{
				Status:   StatusFailed,
				LessonID: plan.lessonID,
				Path:     plan.path,
				PRURL:    pr.HTMLURL,
				PRNumber: pr.Number,
				Branch:   branch,
				Message: fmt.Sprintf(
					"lesson candidate %s was not published: review was dismissed but closing draft pull request #%d failed: %v",
					plan.lessonID, pr.Number, closeErr,
				),
			}, nil
		}
		return Result{
			Status:   StatusRejected,
			LessonID: plan.lessonID,
			Path:     plan.path,
			PRURL:    pr.HTMLURL,
			PRNumber: pr.Number,
			Branch:   branch,
			Message: fmt.Sprintf(
				"lesson candidate %s was not published: review was dismissed and draft pull request #%d was closed",
				plan.lessonID, pr.Number,
			),
		}, nil
	}
	return Result{
		Status:   StatusPublished,
		Mode:     plan.mode,
		LessonID: plan.lessonID,
		Path:     plan.path,
		PRURL:    pr.HTMLURL,
		PRNumber: pr.Number,
		Branch:   branch,
		Message:  fmt.Sprintf("published lesson %s in draft pull request #%d", plan.lessonID, pr.Number),
	}, nil
}

// Retire closes an open draft lesson PR for the rejection. It never touches a
// merged, closed, non-draft or missing PR, and never deletes a file.
func (p *Publisher) Retire(ctx context.Context, in RetireInput) (RetireResult, error) {
	id := strings.TrimSpace(in.RejectionID)
	if id == "" {
		return RetireResult{Status: RetireStatusFailed, Message: "lesson retirement needs a rejection id"}, nil
	}
	branch, err := BranchForRejection(id)
	if err != nil {
		return RetireResult{Status: RetireStatusFailed, Message: err.Error()}, nil
	}
	if p == nil || p.Client == nil {
		return RetireResult{
			Status:  RetireStatusFailed,
			Message: fmt.Sprintf("lesson candidate for %s was not retired: the publisher is not configured", id),
		}, nil
	}
	open, err := p.Client.ListOpenPRs(ctx, p.repository())
	if err != nil {
		return RetireResult{
			Status:  RetireStatusFailed,
			Message: fmt.Sprintf("lesson candidate for %s was not retired: %v", id, err),
		}, nil
	}
	sort.Slice(open, func(i, j int) bool { return open[i].Number < open[j].Number })
	var target *PullRequest
	if in.PRNumber > 0 {
		for i := range open {
			if open[i].Number == in.PRNumber {
				if !matchOpenPR(open[i], branch) {
					return RetireResult{
						Status: RetireStatusFailed,
						PRURL:  open[i].HTMLURL,
						Message: fmt.Sprintf(
							"lesson candidate for %s was not retired: pull request #%d does not match the rejection",
							id, in.PRNumber,
						),
					}, nil
				}
				target = &open[i]
				break
			}
		}
		if target == nil {
			return RetireResult{
				Status:  RetireStatusNoCandidate,
				PRURL:   in.PRURL,
				Message: fmt.Sprintf("lesson candidate for %s is not open; nothing to retire", id),
			}, nil
		}
	} else {
		for i := range open {
			if matchOpenPR(open[i], branch) {
				target = &open[i]
				break
			}
		}
		if target == nil {
			return RetireResult{
				Status:  RetireStatusNoCandidate,
				Message: fmt.Sprintf("lesson candidate for %s was not published; nothing to retire", id),
			}, nil
		}
	}
	if target.Merged || target.MergedAt != nil ||
		(target.State != "" && !strings.EqualFold(target.State, "open")) {
		return RetireResult{
			Status:  RetireStatusNoCandidate,
			PRURL:   target.HTMLURL,
			Message: fmt.Sprintf("pull request #%d is not open; nothing retired", target.Number),
		}, nil
	}
	if !target.Draft {
		return RetireResult{
			Status:  RetireStatusNoCandidate,
			PRURL:   target.HTMLURL,
			Message: fmt.Sprintf("pull request #%d is not a draft; left open", target.Number),
		}, nil
	}
	body := appendWithdrawn(target.Body)
	if err := p.Client.CloseDraftPR(ctx, p.repository(), target.Number, body); err != nil {
		return RetireResult{
			Status:  RetireStatusFailed,
			PRURL:   target.HTMLURL,
			Message: fmt.Sprintf("lesson candidate for %s was not retired: %v", id, err),
		}, nil
	}
	return RetireResult{
		Status:  RetireStatusRetired,
		PRURL:   target.HTMLURL,
		Message: WithdrawnMessage,
	}, nil
}

// prepareInput validates the safe, deterministic parts of the input and
// returns the deterministic lesson id. A malformed rejection id still yields
// an empty id, which the result records without creating anything.
func prepareInput(in *Input, now time.Time) (string, error) {
	lessonID, err := LessonID(in.RejectionID)
	if err != nil {
		return "", err
	}
	if err := ValidateWorkspace(in.Workspace); err != nil {
		return lessonID, err
	}
	if _, err := BranchForRejection(in.RejectionID); err != nil {
		return lessonID, err
	}
	if strings.TrimSpace(in.Role) == "" {
		return lessonID, errors.New("lesson candidate has no role")
	}
	if strings.TrimSpace(in.Trigger) == "" {
		return lessonID, errors.New("lesson candidate has no trigger")
	}
	if strings.TrimSpace(in.Text) == "" {
		return lessonID, errors.New("lesson candidate has no text")
	}
	if in.ExpiresInDays == 0 {
		in.ExpiresInDays = lesson.DefaultExpiryDays
	}
	if in.ExpiresInDays < 1 || in.ExpiresInDays > lesson.MaxExpiryDays {
		return lessonID, fmt.Errorf("lesson candidate expires_in_days must be between 1 and %d", lesson.MaxExpiryDays)
	}
	if in.ReviewedAt.IsZero() {
		in.ReviewedAt = now
	} else {
		in.ReviewedAt = in.ReviewedAt.UTC()
	}
	in.Now = now
	return lessonID, nil
}

func sourceFromInput(in Input) lesson.Source {
	return lesson.Source{
		RunID:       strings.TrimSpace(in.RunID),
		ClaimID:     strings.TrimSpace(in.ClaimID),
		CardURL:     strings.TrimSpace(in.CardURL),
		PullRequest: strings.TrimSpace(in.PullRequest),
		ReviewID:    strings.TrimSpace(in.ReviewID),
		ReviewURL:   strings.TrimSpace(in.ReviewURL),
		DeliveryID:  strings.TrimSpace(in.DeliveryID),
		ReviewedBy:  strings.TrimSpace(in.Reviewer),
		ReviewedAt:  in.ReviewedAt.UTC(),
	}
}

func sourceEqual(a, b lesson.Source) bool {
	return a.RunID == b.RunID && a.ClaimID == b.ClaimID && a.CardURL == b.CardURL &&
		a.PullRequest == b.PullRequest && a.ReviewID == b.ReviewID &&
		a.ReviewURL == b.ReviewURL && a.DeliveryID == b.DeliveryID &&
		a.ReviewedBy == b.ReviewedBy && a.ReviewedAt.Equal(b.ReviewedAt)
}

type existingLesson struct {
	file   RemoteFile
	lesson lesson.Lesson
}

func (p *Publisher) loadExisting(
	ctx context.Context, repository, ref, workspace string,
) ([]existingLesson, int, error) {
	files, err := p.Client.ListLessonFiles(ctx, repository, ref, workspace)
	if err != nil {
		return nil, 0, err
	}
	if len(files) > lesson.MaxFiles+1 {
		return nil, 0, fmt.Errorf("lesson directory has %d files, more than the bounded read allows", len(files))
	}
	prefix := lessonDir(workspace) + "/"
	existing := make([]existingLesson, 0, len(files))
	seen := make(map[string]bool, len(files))
	total := 0
	for _, listed := range files {
		filePath := strings.TrimSpace(listed.Path)
		if !strings.HasPrefix(filePath, prefix) || !strings.HasSuffix(strings.ToLower(filePath), ".yaml") {
			filePath = prefix + listed.Name
		}
		if err := ValidateRepoPath(filePath); err != nil {
			return nil, 0, err
		}
		file, err := p.Client.ReadFile(ctx, repository, ref, filePath)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, 0, fmt.Errorf("listed lesson file %s disappeared", filePath)
			}
			return nil, 0, err
		}
		if file.Path == "" {
			file.Path = filePath
		}
		var decoded lesson.Lesson
		if err := decodeLessonYAML(file.Content, &decoded); err != nil {
			return nil, 0, fmt.Errorf("existing lesson %s is invalid: %w", file.Path, err)
		}
		fileID := strings.TrimSuffix(pathBase(file.Path), ".yaml")
		if err := lesson.CheckID(decoded.ID); err != nil {
			return nil, 0, fmt.Errorf("existing lesson %s: id: %w", file.Path, err)
		}
		if decoded.ID != fileID {
			return nil, 0, fmt.Errorf("existing lesson %s: id %q must match its filename", file.Path, decoded.ID)
		}
		if decoded.Workspace != workspace {
			return nil, 0, fmt.Errorf("existing lesson %s: workspace %q must match %q",
				file.Path, decoded.Workspace, workspace)
		}
		if seen[decoded.ID] {
			return nil, 0, fmt.Errorf("existing lesson id %q is duplicated", decoded.ID)
		}
		seen[decoded.ID] = true
		total += len(file.Content)
		existing = append(existing, existingLesson{file: file, lesson: decoded})
	}
	edges := make(map[string]string, len(existing))
	for _, item := range existing {
		if item.lesson.Supersedes == "" || item.lesson.Supersedes == item.lesson.ID {
			continue
		}
		if !seen[item.lesson.Supersedes] {
			return nil, 0, fmt.Errorf("existing lesson %s: supersedes unknown lesson %q",
				item.file.Path, item.lesson.Supersedes)
		}
		edges[item.lesson.ID] = item.lesson.Supersedes
	}
	if cycles := lesson.SupersedesCycles(edges); len(cycles) > 0 {
		return nil, 0, fmt.Errorf("existing lesson supersedes graph forms a cycle: %s",
			strings.Join(cycles[0], " -> "))
	}
	sort.Slice(existing, func(i, j int) bool { return existing[i].lesson.ID < existing[j].lesson.ID })
	return existing, total, nil
}

func pathBase(filePath string) string {
	filePath = strings.TrimRight(filePath, "/")
	if index := strings.LastIndex(filePath, "/"); index >= 0 {
		return filePath[index+1:]
	}
	return filePath
}

func decodeLessonYAML(raw []byte, out *lesson.Lesson) error {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("must contain exactly one YAML document")
		}
		return err
	}
	return nil
}

func (p *Publisher) loadSquad(
	ctx context.Context, repository, ref, workspace string,
) (map[string]bool, map[string]bool, error) {
	roles := make(map[string]bool)
	stages := make(map[string]bool)
	file, err := p.Client.ReadFile(ctx, repository, ref, workspace+"/squad.yaml")
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return roles, stages, nil
		}
		return nil, nil, err
	}
	var raw struct {
		Leader  string `yaml:"leader"`
		Members []struct {
			Role string `yaml:"role"`
		} `yaml:"members"`
		Stages []struct {
			Column string `yaml:"column"`
		} `yaml:"stages"`
	}
	if err := yaml.Unmarshal(file.Content, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode %s/squad.yaml: %w", workspace, err)
	}
	for _, member := range raw.Members {
		if role := strings.TrimSpace(member.Role); role != "" {
			roles[role] = true
		}
	}
	for _, stage := range raw.Stages {
		if column := strings.TrimSpace(stage.Column); column != "" {
			stages[column] = true
		}
	}
	return roles, stages, nil
}

type lessonPlan struct {
	mode          string
	lessonID      string
	path          string
	content       []byte
	sha           string
	commitMessage string
}

func activeExisting(existing []existingLesson, now time.Time) map[string]existingLesson {
	superseded := make(map[string]bool)
	for _, item := range existing {
		if item.lesson.ExpiresAt.IsZero() || !now.Before(item.lesson.ExpiresAt) {
			continue
		}
		if item.lesson.Supersedes != "" && item.lesson.Supersedes != item.lesson.ID {
			superseded[item.lesson.Supersedes] = true
		}
	}
	active := make(map[string]existingLesson)
	for _, item := range existing {
		id := item.lesson.ID
		if item.lesson.ExpiresAt.IsZero() || !now.Before(item.lesson.ExpiresAt) || superseded[id] {
			continue
		}
		active[id] = item
	}
	return active
}

func sortedActive(active map[string]existingLesson) []existingLesson {
	list := make([]existingLesson, 0, len(active))
	for _, item := range active {
		list = append(list, item)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].lesson.ID < list[j].lesson.ID })
	return list
}

func planLesson(
	in Input,
	derivedID string,
	existing, shared []existingLesson,
	totalBytes int,
	roles, stages map[string]bool,
) (lessonPlan, string) {
	now := in.Now.UTC()
	source := sourceFromInput(in)
	findings := validateCandidate(in, source, now, roles, stages)
	if len(findings) > 0 {
		return lessonPlan{}, "lesson candidate is invalid: " + strings.Join(findings, "; ")
	}

	active := activeExisting(existing, now)
	activeList := sortedActive(active)
	activeShared := activeExisting(shared, now)
	sharedList := sortedActive(activeShared)

	for _, item := range shared {
		if item.lesson.ID == derivedID {
			return lessonPlan{}, fmt.Sprintf("lesson %s already exists at %s", derivedID, item.file.Path)
		}
	}
	signature := lessonSignature(in.Role, in.Trigger, in.Text)
	for _, item := range sharedList {
		if lessonSignature(item.lesson.Role, item.lesson.Trigger, item.lesson.Text) == signature {
			return lessonPlan{}, fmt.Sprintf(
				"text matches shared lesson %s; edit shared lessons in a reviewed change to lessons/",
				item.lesson.ID)
		}
	}
	if in.Supersedes != "" {
		if target, ok := activeShared[in.Supersedes]; ok {
			return lessonPlan{}, fmt.Sprintf(
				"shared lesson %s cannot be superseded by a workspace candidate; edit the shared lesson in a reviewed change",
				target.lesson.ID)
		}
	}

	var signatureMatches []existingLesson
	for _, item := range activeList {
		if lessonSignature(item.lesson.Role, item.lesson.Trigger, item.lesson.Text) == signature {
			signatureMatches = append(signatureMatches, item)
		}
	}
	if len(signatureMatches) > 0 {
		if len(signatureMatches) > 1 {
			return lessonPlan{}, "supersedes ambiguous: multiple active lessons match the same signature"
		}
		target := signatureMatches[0]
		if in.Supersedes != "" && in.Supersedes != target.lesson.ID {
			return lessonPlan{}, fmt.Sprintf(
				"supersedes ambiguous: text matches active lesson %s, not %s",
				target.lesson.ID, in.Supersedes)
		}
		return planReaffirmation(in, target, source, totalBytes, now)
	}

	var sharedRoleTrigger []existingLesson
	for _, item := range sharedList {
		if item.lesson.Role == in.Role && item.lesson.Trigger == in.Trigger {
			sharedRoleTrigger = append(sharedRoleTrigger, item)
		}
	}
	if len(sharedRoleTrigger) > 0 {
		ids := make([]string, 0, len(sharedRoleTrigger))
		for _, item := range sharedRoleTrigger {
			ids = append(ids, item.lesson.ID)
		}
		return lessonPlan{}, fmt.Sprintf(
			"role %q and trigger %q already have active shared lesson(s) %s; edit the shared lesson in a reviewed change",
			in.Role, in.Trigger, strings.Join(ids, ", "))
	}

	if in.Supersedes != "" {
		target, ok := active[in.Supersedes]
		if !ok {
			return lessonPlan{}, fmt.Sprintf(
				"supersedes %q does not name an active lesson in workspace %s",
				in.Supersedes, in.Workspace)
		}
		return planNewLesson(in, derivedID, target.lesson.ID, ModeSuperseded,
			existing, totalBytes, source, now)
	}

	var sameRoleTrigger []existingLesson
	for _, item := range activeList {
		if item.lesson.Role == in.Role && item.lesson.Trigger == in.Trigger {
			sameRoleTrigger = append(sameRoleTrigger, item)
		}
	}
	if len(sameRoleTrigger) == 0 {
		return planNewLesson(in, derivedID, "", ModeCreated, existing, totalBytes, source, now)
	}
	if len(sameRoleTrigger) == 1 && sameScope(sameRoleTrigger[0].lesson.AppliesTo, in.AppliesTo) {
		return planNewLesson(in, derivedID, sameRoleTrigger[0].lesson.ID, ModeSuperseded,
			existing, totalBytes, source, now)
	}
	ids := make([]string, 0, len(sameRoleTrigger))
	for _, item := range sameRoleTrigger {
		ids = append(ids, item.lesson.ID)
	}
	return lessonPlan{}, fmt.Sprintf(
		"supersedes ambiguous: role %q and trigger %q already have active lesson(s) %s with a different scope; set supersedes explicitly",
		in.Role, in.Trigger, strings.Join(ids, ", "))
}

func validateCandidate(
	in Input, source lesson.Source, now time.Time, roles, stages map[string]bool,
) []string {
	var findings []string
	add := func(field, message string) {
		findings = append(findings, field+": "+message)
	}
	for _, violation := range lesson.CheckString("role", in.Role, true) {
		add("role", violation.Message)
	}
	if err := lesson.CheckRole(in.Role, roles); err != nil {
		add("role", err.Error())
	}
	for _, violation := range lesson.CheckString("trigger", in.Trigger, false) {
		add("trigger", violation.Message)
	}
	if err := lesson.CheckTrigger(in.Trigger); err != nil {
		add("trigger", err.Error())
	}
	for i, stage := range in.AppliesTo.Stages {
		field := fmt.Sprintf("applies_to.stages[%d]", i)
		for _, violation := range lesson.CheckString(field, stage, true) {
			add(field, violation.Message)
		}
		if err := lesson.CheckStage(stage, stages); err != nil {
			add(field, err.Error())
		}
	}
	for i, pattern := range in.AppliesTo.Paths {
		field := fmt.Sprintf("applies_to.paths[%d]", i)
		if err := lesson.CheckPath(pattern); err != nil {
			add(field, err.Error())
		}
	}
	for _, violation := range lesson.LintText(in.Text) {
		add("text", violation.Message)
	}
	for _, violation := range lesson.CheckSource(0, source, now) {
		add(violation.Field, violation.Message)
	}
	if in.Supersedes != "" {
		for _, violation := range lesson.CheckString("supersedes", in.Supersedes, false) {
			add("supersedes", violation.Message)
		}
		if err := lesson.CheckSupersedes("", in.Supersedes); err != nil {
			add("supersedes", err.Error())
		}
	}
	return findings
}

func planReaffirmation(
	in Input, target existingLesson, source lesson.Source, totalBytes int, now time.Time,
) (lessonPlan, string) {
	updated := target.lesson
	updated.Sources = append([]lesson.Source(nil), target.lesson.Sources...)
	found := false
	for _, existingSource := range updated.Sources {
		if sourceEqual(existingSource, source) {
			found = true
			break
		}
	}
	if !found {
		updated.Sources = append(updated.Sources, source)
	}
	requested := now.Add(time.Duration(in.ExpiresInDays) * 24 * time.Hour)
	latestAllowed := updated.CreatedAt.Add(lesson.MaxExpiryDays * 24 * time.Hour)
	if requested.After(latestAllowed) {
		requested = latestAllowed
	}
	if requested.After(updated.ExpiresAt) {
		updated.ExpiresAt = requested
	}
	if violations := lesson.CheckTimes(updated.CreatedAt, updated.ExpiresAt, now); len(violations) > 0 {
		return lessonPlan{}, fmt.Sprintf("reaffirmed lesson %s is invalid: %s", updated.ID, violations[0].Message)
	}
	raw, err := yaml.Marshal(&updated)
	if err != nil {
		return lessonPlan{}, fmt.Sprintf("encode reaffirmed lesson: %v", err)
	}
	filePath := target.file.Path
	if filePath == "" {
		filePath = in.Workspace + "/lessons/" + updated.ID + ".yaml"
	}
	if len(raw) > lesson.MaxFileBytes {
		return lessonPlan{}, fmt.Sprintf("%s: lesson file is %d bytes, at most %d bytes",
			filePath, len(raw), lesson.MaxFileBytes)
	}
	newTotal := totalBytes - len(target.file.Content) + len(raw)
	if newTotal > lesson.MaxWorkspaceBytes {
		return lessonPlan{}, fmt.Sprintf("%s/lessons: workspace lessons total %d bytes, at most %d bytes",
			in.Workspace, newTotal, lesson.MaxWorkspaceBytes)
	}
	if strings.TrimSpace(target.file.SHA) == "" {
		return lessonPlan{}, fmt.Sprintf("existing lesson %s has no blob sha", filePath)
	}
	return lessonPlan{
		mode:          ModeReaffirmed,
		lessonID:      updated.ID,
		path:          filePath,
		content:       raw,
		sha:           target.file.SHA,
		commitMessage: "lesson: reaffirm " + updated.ID,
	}, ""
}

func planNewLesson(
	in Input, lessonID, supersedes, mode string,
	existing []existingLesson, totalBytes int, source lesson.Source, now time.Time,
) (lessonPlan, string) {
	if existingCount := len(existing) + 1; existingCount > lesson.MaxFiles {
		return lessonPlan{}, fmt.Sprintf("%s/lessons: %d lesson files, at most %d; prune before publishing",
			in.Workspace, existingCount, lesson.MaxFiles)
	}
	for _, item := range existing {
		if item.lesson.ID == lessonID {
			return lessonPlan{}, fmt.Sprintf("lesson %s already exists at %s", lessonID, item.file.Path)
		}
	}
	filePath, err := LessonPath(in.Workspace, lessonID)
	if err != nil {
		return lessonPlan{path: filePath}, err.Error()
	}
	createdAt := now
	expiresAt := createdAt.Add(time.Duration(in.ExpiresInDays) * 24 * time.Hour)
	record := lesson.Lesson{
		ID:         lessonID,
		Workspace:  in.Workspace,
		Role:       in.Role,
		Trigger:    in.Trigger,
		AppliesTo:  in.AppliesTo,
		Sources:    []lesson.Source{source},
		Text:       in.Text,
		CreatedAt:  createdAt,
		ExpiresAt:  expiresAt,
		Author:     lesson.AuthorLessonTurn,
		Supersedes: supersedes,
	}
	if violations := lesson.CheckTimes(createdAt, expiresAt, now); len(violations) > 0 {
		return lessonPlan{path: filePath}, violations[0].Message
	}
	if err := lesson.CheckSupersedes(lessonID, supersedes); err != nil {
		return lessonPlan{path: filePath}, err.Error()
	}
	raw, err := yaml.Marshal(&record)
	if err != nil {
		return lessonPlan{path: filePath}, fmt.Sprintf("encode lesson: %v", err)
	}
	if len(raw) > lesson.MaxFileBytes {
		return lessonPlan{path: filePath}, fmt.Sprintf("%s: lesson file is %d bytes, at most %d bytes",
			filePath, len(raw), lesson.MaxFileBytes)
	}
	if totalBytes+len(raw) > lesson.MaxWorkspaceBytes {
		return lessonPlan{path: filePath}, fmt.Sprintf(
			"%s/lessons: workspace lessons total %d bytes, at most %d bytes",
			in.Workspace, totalBytes+len(raw), lesson.MaxWorkspaceBytes)
	}
	commit := "lesson: add " + lessonID
	if mode == ModeSuperseded && supersedes != "" {
		commit = fmt.Sprintf("lesson: supersede %s with %s", supersedes, lessonID)
	}
	return lessonPlan{
		mode:          mode,
		lessonID:      lessonID,
		path:          filePath,
		content:       raw,
		commitMessage: commit,
	}, ""
}

func findOpenPR(open []PullRequest, branch string) (PullRequest, bool) {
	sorted := append([]PullRequest(nil), open...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Number < sorted[j].Number })
	for _, pr := range sorted {
		if matchOpenPR(pr, branch) {
			return pr, true
		}
	}
	return PullRequest{}, false
}

// matchOpenPR requires the deterministic lesson branch. Matching body text
// alone could close a human-created draft that merely references the
// rejection.
func matchOpenPR(pr PullRequest, branch string) bool {
	return strings.TrimSpace(pr.Head.Ref) == branch
}
