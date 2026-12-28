package cardworkflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

const (
	GateVerdictPass    = "pass"
	GateVerdictFail    = "fail"
	GateVerdictUnknown = "unknown"

	MaxGateEvidenceDiffRunes     = 2000
	MaxGateEvidenceFindingsRunes = 1000
)

// PRDiffReader reads a redacted, bounded diff summary for a pull request.
type PRDiffReader interface {
	DiffSummary(ctx context.Context, workspace, repository string, number int) (string, string, error)
}

// CheckStatusReader reads stored checks for one repository head.
type CheckStatusReader interface {
	List(ctx context.Context, repository, headSHA string) ([]checkstatus.Check, error)
}

// GateVerificationEvidence is the latest verification result shown at a gate.
type GateVerificationEvidence struct {
	Result       string `json:"result"`
	Findings     string `json:"findings,omitempty"`
	TargetCommit string `json:"target_commit,omitempty"`
	RunID        string `json:"run_id,omitempty"`
	Stale        bool   `json:"stale,omitempty"`
}

// GateSpecialistEvidence is one specialist workflow result shown at a gate.
type GateSpecialistEvidence struct {
	Workflow string `json:"workflow"`
	ResultID string `json:"result_id,omitempty"`
	Status   string `json:"status"`
	Stale    bool   `json:"stale,omitempty"`
}

// GateEvidence is the bounded review evidence summary shown on a human gate.
// It is assembled from existing linked PR, verify-run and required-check data;
// it never carries a raw patch beyond its bounded summary or a credential.
type GateEvidence struct {
	Verdict        string                    `json:"verdict"`
	PullRequestURL string                    `json:"pull_request_url,omitempty"`
	HeadSHA        string                    `json:"head_sha,omitempty"`
	DiffSummary    string                    `json:"diff_summary,omitempty"`
	DiffDigest     string                    `json:"diff_digest,omitempty"`
	DiffTruncated  bool                      `json:"diff_truncated,omitempty"`
	Verification   *GateVerificationEvidence `json:"verification,omitempty"`
	Checks         *checkstatus.Readiness    `json:"checks,omitempty"`
	Specialists    []GateSpecialistEvidence  `json:"specialists,omitempty"`
	Notes          []string                  `json:"notes,omitempty"`
}

// GateEvidenceRequest asks for one gate's evidence. RunIDs are the card's
// current runs; older attempts may be included and the activity picks what it
// can prove.
type GateEvidenceRequest struct {
	Card           CardRef
	ClaimID        string
	FencingToken   int64
	Workspace      string
	RunIDs         []string
	RequiredChecks []string
}

// CollectGateEvidence assembles bounded review evidence. Pull-request or check
// read failures become notes instead of blocking the human gate; only a stale
// claim fence or an unexpected programming error is returned.
func (a *Activities) CollectGateEvidence(ctx context.Context, req GateEvidenceRequest) (GateEvidence, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return GateEvidence{}, err
	}
	evidence := GateEvidence{Verdict: GateVerdictUnknown}
	addNote := func(note string) {
		if note == "" || len(evidence.Notes) >= 8 {
			return
		}
		evidence.Notes = append(evidence.Notes, clipGateRunes(normalizeGateText(note), 200))
	}

	var latestImplementing, latestVerify *runs.Run
	if a.Runs != nil {
		for _, id := range req.RunIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			run, err := a.Runs.Get(ctx, id)
			if errors.Is(err, runs.ErrNotFound) {
				continue
			}
			if err != nil {
				return GateEvidence{}, fmt.Errorf("read gate run %s: %w", id, err)
			}
			copied := run
			if copied.Definition.Verify() || copied.Verification != nil {
				if latestVerify == nil || runNewer(copied, *latestVerify) {
					latestVerify = &copied
				}
				continue
			}
			if latestImplementing == nil || runNewer(copied, *latestImplementing) {
				latestImplementing = &copied
			}
		}
	} else {
		addNote("run projection is not configured")
	}

	record, found, err := a.linkedPullRequest(ctx, ReworkContextRequest{
		Card: req.Card, Workspace: req.Workspace, RunIDs: req.RunIDs,
	}, latestImplementing)
	if err != nil {
		addNote("linked pull request lookup failed")
	}
	if !found && latestVerify != nil && latestVerify.TargetPullRequest != nil &&
		strings.TrimSpace(latestVerify.TargetPullRequest.URL) != "" {
		pr := latestVerify.TargetPullRequest
		record = gatePullRecord(req.Card.Key(), latestVerify.ID, latestVerify.Repository, pr)
		found = true
	}
	repository := ""
	if found && strings.TrimSpace(record.Repo) != "" {
		repository = strings.TrimSpace(record.Repo)
	} else if latestImplementing != nil {
		repository = strings.TrimSpace(latestImplementing.Repository)
	}
	if found {
		repo := strings.TrimSpace(record.Repo)
		if repo == "" {
			repo = repoFromPullURL(record.URL)
		}
		if repository == "" {
			repository = repo
		}
		number := int(record.Number)
		evidence.PullRequestURL = strings.TrimSpace(record.URL)
		evidence.HeadSHA = strings.TrimSpace(record.HeadCommit)
		if repo == "" || number <= 0 {
			addNote("linked pull request identity is incomplete")
		} else {
			sameRepository := true
			if a.PRReader != nil {
				pr, prErr := a.PRReader.PullRequestState(ctx, req.Workspace, repo, number)
				if prErr != nil {
					addNote("pull request state unavailable")
				} else {
					if strings.TrimSpace(pr.URL) != "" {
						evidence.PullRequestURL = strings.TrimSpace(pr.URL)
					}
					if strings.TrimSpace(pr.HeadSHA) != "" {
						evidence.HeadSHA = strings.TrimSpace(pr.HeadSHA)
					}
					if (pr.HeadRepo != "" && !strings.EqualFold(pr.HeadRepo, repo)) ||
						(pr.BaseRepo != "" && !strings.EqualFold(pr.BaseRepo, repo)) {
						sameRepository = false
						addNote("linked pull request is not same-repository")
					}
				}
			} else {
				addNote("pull request state reader is not configured")
			}
			if sameRepository {
				repository = repo
				if a.PRDiff != nil {
					summary, digest, diffErr := a.PRDiff.DiffSummary(ctx, req.Workspace, repo, number)
					if diffErr != nil {
						addNote("pull request diff unavailable")
					} else {
						summary = strings.TrimSpace(credscan.Redact(summary))
						if utf8.RuneCountInString(summary) > MaxGateEvidenceDiffRunes {
							summary = clipGateRunes(summary, MaxGateEvidenceDiffRunes)
							evidence.DiffTruncated = true
						}
						evidence.DiffSummary = summary
						evidence.DiffDigest = strings.TrimSpace(digest)
					}
				} else {
					addNote("pull request diff reader is not configured")
				}
			}
		}
	} else {
		addNote("no linked pull request")
	}

	if found && repository != "" && int(record.Number) > 0 && a.Specialists != nil {
		results, err := a.Specialists.ListForCard(ctx, req.Card.Key(), 50)
		if err != nil {
			addNote("specialist result lookup unavailable")
		} else {
			// Include cardless pull_request-trigger results for the same linked
			// pull request head; card-owned results win when both exist.
			if evidence.HeadSHA != "" {
				if byHead, headErr := a.Specialists.ListForHead(ctx, repository, int(record.Number), evidence.HeadSHA); headErr == nil {
					results = append(results, byHead...)
				}
			}
			seen := make(map[string]bool, len(results))
			for _, result := range results {
				if !strings.EqualFold(strings.TrimSpace(result.Repository), repository) ||
					result.PullRequestNumber != int(record.Number) {
					continue
				}
				if evidence.HeadSHA != "" && !strings.EqualFold(result.HeadSHA, evidence.HeadSHA) {
					// Only stale card-owned results are shown, marked stale; a
					// cardless result for another head is irrelevant.
					if result.CardKey == "" {
						continue
					}
				}
				if seen[result.Workflow] {
					continue
				}
				seen[result.Workflow] = true
				item := GateSpecialistEvidence{
					Workflow: result.Workflow,
					ResultID: result.ID,
					Status:   result.Status,
				}
				if evidence.HeadSHA != "" && !strings.EqualFold(result.HeadSHA, evidence.HeadSHA) {
					item.Stale = true
				}
				evidence.Specialists = append(evidence.Specialists, item)
				if len(evidence.Specialists) >= 8 {
					break
				}
			}
		}
	}

	if latestVerify != nil {
		if latestVerify.Verification == nil {
			evidence.Verification = &GateVerificationEvidence{Result: "missing", RunID: latestVerify.ID}
			addNote("latest verification result is missing")
		} else {
			result := normalizeGateText(latestVerify.Verification.Result)
			if result == "" {
				result = "missing"
			}
			item := &GateVerificationEvidence{
				Result:       result,
				Findings:     summarizeGateFindings(latestVerify.Verification.Findings),
				TargetCommit: strings.TrimSpace(latestVerify.TargetCommit),
				RunID:        latestVerify.ID,
			}
			if item.TargetCommit != "" && evidence.HeadSHA != "" &&
				!strings.EqualFold(item.TargetCommit, evidence.HeadSHA) {
				item.Stale = true
				addNote("verification targets an older commit")
			}
			evidence.Verification = item
		}
	}

	required := checkstatus.NormalizeRequired(req.RequiredChecks)
	if len(required) > 0 {
		readiness := a.gateCheckReadiness(ctx, repository, evidence.HeadSHA, required)
		evidence.Checks = &readiness
	}
	evidence.Verdict = gateEvidenceVerdict(evidence.Verification, evidence.Checks, evidence.Specialists)
	return evidence, nil
}

func gatePullRecord(cardKey, runID, repository string, pr *runs.PullRequest) cardclaim.PullRequestRecord {
	branch := strings.TrimSpace(pr.Branch)
	original := ""
	if strings.HasPrefix(branch, runs.RunBranchPrefix) {
		original = strings.TrimPrefix(branch, runs.RunBranchPrefix)
	}
	if original == "" {
		original = runID
	}
	repo := repoFromPullURL(pr.URL)
	if repo == "" {
		repo = strings.TrimSpace(repository)
	}
	return cardclaim.PullRequestRecord{
		CardKey: cardKey, RunID: runID, Repo: repo, Number: int64(pr.Number),
		URL: strings.TrimSpace(pr.URL), HeadCommit: strings.TrimSpace(pr.HeadCommit),
		Branch: branch, OriginalRunID: original,
	}
}

func (a *Activities) gateCheckReadiness(
	ctx context.Context, repository, headSHA string, required []string,
) checkstatus.Readiness {
	readiness := checkstatus.Readiness{Required: required}
	if repository == "" || headSHA == "" || a.Checks == nil {
		readiness.Missing = append([]string(nil), required...)
		switch {
		case a.Checks == nil:
			readiness.Note = "check status store is not configured"
		case headSHA == "":
			readiness.Note = "pull request head commit is unknown"
		default:
			readiness.Note = "repository is unknown"
		}
		return readiness
	}
	checks, err := a.Checks.List(ctx, repository, headSHA)
	if err != nil {
		readiness.Missing = append([]string(nil), required...)
		readiness.Note = "check status lookup unavailable"
		return readiness
	}
	evaluated := checkstatus.Evaluate(required, checks)
	evaluated.Required = required
	return evaluated
}

func gateEvidenceVerdict(verification *GateVerificationEvidence, checks *checkstatus.Readiness, specialists []GateSpecialistEvidence) string {
	if verification != nil {
		if !strings.EqualFold(strings.TrimSpace(verification.Result), "pass") || verification.Stale {
			return GateVerdictFail
		}
	}
	if checks != nil && !checks.Ready {
		return GateVerdictFail
	}
	passingSpecialist := false
	for _, item := range specialists {
		if item.Stale {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(item.Status), specialist.ResultPass) {
			return GateVerdictFail
		}
		passingSpecialist = true
	}
	if (verification != nil && strings.EqualFold(strings.TrimSpace(verification.Result), "pass") && !verification.Stale) ||
		(checks != nil && checks.Ready) || passingSpecialist {
		return GateVerdictPass
	}
	return GateVerdictUnknown
}

func summarizeGateFindings(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parsed struct {
		Issues []string `json:"issues"`
		Review string   `json:"review"`
	}
	text := ""
	if json.Unmarshal(raw, &parsed) == nil && (len(parsed.Issues) > 0 || strings.TrimSpace(parsed.Review) != "") {
		parts := make([]string, 0, 2)
		if len(parsed.Issues) > 0 {
			parts = append(parts, strings.Join(parsed.Issues, "; "))
		}
		if review := strings.TrimSpace(parsed.Review); review != "" {
			parts = append(parts, review)
		}
		text = strings.Join(parts, " — ")
	} else {
		text = string(raw)
	}
	return clipGateRunes(normalizeGateText(credscan.Redact(text)), MaxGateEvidenceFindingsRunes)
}

func normalizeGateText(raw string) string {
	raw = strings.ReplaceAll(raw, "\x00", " ")
	raw = credscan.Redact(raw)
	return strings.Join(strings.Fields(raw), " ")
}

func clipGateRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	if max == 1 {
		return "…"
	}
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

// gateEvidenceText renders the bounded evidence block appended to one gate park
// comment. The route line follows the evidence but the person's move out of the
// gate remains the approval.
func gateEvidenceText(evidence *GateEvidence, advance, rework []string, attemptCap int) string {
	if evidence == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Review evidence: %s**\n\n", strings.ToUpper(evidence.Verdict))
	fmt.Fprintf(&b, "- Evidence route: %s\n", gateEvidenceRoute(evidence.Verdict, advance, rework, attemptCap))
	if evidence.Verification != nil {
		result := strings.TrimSpace(evidence.Verification.Result)
		if evidence.Verification.Stale {
			result += " (older commit)"
		}
		fmt.Fprintf(&b, "- Verification: **%s**", result)
		if evidence.Verification.RunID != "" {
			fmt.Fprintf(&b, " (run `%s`)", evidence.Verification.RunID)
		}
		b.WriteString("\n")
		if findings := strings.TrimSpace(evidence.Verification.Findings); findings != "" {
			fmt.Fprintf(&b, "- Verification findings: %s\n", escapeGateInline(findings))
		}
	} else {
		b.WriteString("- Verification: not recorded\n")
	}
	if evidence.Checks != nil {
		fmt.Fprintf(&b, "- Required checks: %s\n", gateReadinessText(*evidence.Checks))
	} else {
		b.WriteString("- Required checks: none configured\n")
	}
	for _, item := range evidence.Specialists {
		status := strings.TrimSpace(item.Status)
		if item.Stale {
			status += " (older commit)"
		}
		fmt.Fprintf(&b, "- Specialist %s: **%s**\n",
			escapeGateInline(strings.TrimSpace(item.Workflow)), escapeGateInline(status))
	}
	if evidence.PullRequestURL != "" {
		fmt.Fprintf(&b, "- Pull request: <%s>\n", evidence.PullRequestURL)
	}
	if len(evidence.Notes) > 0 {
		fmt.Fprintf(&b, "- Evidence notes: %s\n", escapeGateInline(strings.Join(evidence.Notes, "; ")))
	}
	if evidence.DiffSummary != "" {
		b.WriteString("\n<details>\n<summary>Diff summary")
		if evidence.DiffTruncated {
			b.WriteString(" (truncated)")
		}
		b.WriteString("</summary>\n\n<pre>\n")
		b.WriteString(escapeGateBlock(evidence.DiffSummary))
		b.WriteString("\n</pre>\n</details>\n")
	} else {
		b.WriteString("- Diff summary: not available\n")
	}
	b.WriteString("\nThe move out of this gate is still the approval; the evidence route is advisory.")
	return b.String()
}

func gateEvidenceRoute(verdict string, advance, rework []string, attemptCap int) string {
	switch verdict {
	case GateVerdictPass:
		if len(advance) == 0 {
			return "advance (no advance stage configured)"
		}
		return "advance " + gateOptionNames(advance)
	case GateVerdictFail:
		if len(rework) == 0 {
			return "rework (no rework stage configured)"
		}
		return "rework " + gateReworkNames(rework, attemptCap)
	default:
		return "manual review (evidence is incomplete)"
	}
}

func gateReadinessText(readiness checkstatus.Readiness) string {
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
			parts = append(parts, item.label+": "+strings.Join(item.names, ", "))
		}
	}
	if note := strings.TrimSpace(readiness.Note); note != "" {
		parts = append(parts, note)
	}
	if len(parts) == 0 {
		parts = append(parts, "not ready")
	}
	return "**not ready** — " + escapeGateInline(strings.Join(parts, "; "))
}

func escapeGateInline(value string) string {
	replacer := strings.NewReplacer("`", "'", "\n", " ", "\r", " ")
	return replacer.Replace(value)
}

func escapeGateBlock(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\x00", "")
	return replacer.Replace(value)
}
