package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/litellm"
)

// Credential budget and timing constants for one lesson turn.
const (
	// TurnBudgetUSD is the most one lesson turn may spend. The key is minted
	// with this hard cap so a broken gateway cannot exceed it.
	TurnBudgetUSD = 0.05
	// TurnKeyLifetime bounds the ephemeral key's life. The call has its own
	// timeout; this exists so a worker that dies mid-turn cannot leave a
	// usable key behind.
	TurnKeyLifetime = 5 * time.Minute
	// TurnKeyAliasPrefix prefixes the alias lesson-<rejection id>.
	TurnKeyAliasPrefix = "lesson-"
	// spendReadTimeout bounds the bookkeeping read that prices a turn.
	spendReadTimeout = 5 * time.Second
	// spendReadAttempts and spendReadInterval space the spend-log read out
	// while the proxy writes the spend row, all inside spendReadTimeout.
	spendReadAttempts = 3
	spendReadInterval = 200 * time.Millisecond
)

// Where a turn's priced spend came from.
const (
	spendSourceKey = "key"
	spendSourceLog = "spend_log"
)

// TurnRequest is everything one lesson turn needs. The workflow passes the
// bounded evidence bundle and its digest plus the trusted validation context
// derived from the pinned rejection and configuration.
type TurnRequest struct {
	RejectionID    string           `json:"rejection_id"`
	EvidenceDigest string           `json:"evidence_digest"`
	Bundle         EvidenceBundle   `json:"bundle"`
	Context        CandidateContext `json:"context"`
}

// TurnResult is what the workflow records in the create-only outcome. It
// carries no key value and no raw transcript: only the model name, key alias,
// revoke state, spend, tokens, status, reason, findings, candidate and the
// evidence digest.
type TurnResult struct {
	Status           string     `json:"status"`
	Reason           string     `json:"reason,omitempty"`
	Candidate        *Candidate `json:"candidate,omitempty"`
	Findings         []string   `json:"findings,omitempty"`
	Model            string     `json:"model,omitempty"`
	KeyAlias         string     `json:"key_alias,omitempty"`
	KeyRevoked       bool       `json:"key_revoked,omitempty"`
	SpendUSD         float64    `json:"spend_usd,omitempty"`
	SpendKnown       bool       `json:"spend_known,omitempty"`
	PromptTokens     int        `json:"prompt_tokens,omitempty"`
	CompletionTokens int        `json:"completion_tokens,omitempty"`
	EvidenceDigest   string     `json:"evidence_digest,omitempty"`
	At               time.Time  `json:"at"`
}

// Turn is the lesson-turn activity body: one ephemeral key, one model call,
// one key deletion and a value back to the workflow. It has only the model,
// key minter, clock and logger: no board, repository, Kubernetes or git
// dependency, and it writes no file.
type Turn struct {
	Model  *Model
	Keys   litellm.Client
	Now    func() time.Time
	Logger *slog.Logger
}

func (t *Turn) now() time.Time {
	if t != nil && t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

// LessonTurn performs one lesson turn. It returns a Go error only for a
// programming misconfiguration: everything that can go wrong with a key, the
// gateway or the model answer is recorded in TurnResult so the workflow can
// write the outcome record, charge the spend and never retry the call.
func (t *Turn) LessonTurn(ctx context.Context, req TurnRequest) (result TurnResult, err error) {
	if t == nil || t.Model == nil {
		return TurnResult{}, errors.New("lessonturn: lesson model is not configured")
	}
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return TurnResult{}, errors.New("lessonturn: rejection id is required")
	}
	result = TurnResult{
		Model:          t.Model.name,
		EvidenceDigest: req.EvidenceDigest,
		At:             t.now(),
	}
	if strings.TrimSpace(req.EvidenceDigest) == "" {
		result.Status = TurnStatusFailed
		result.Reason = "the evidence bundle has no digest"
		return result, nil
	}
	if t.Keys == nil {
		result.Status = TurnStatusFailed
		result.Reason = "the control plane has no key client, so the turn could not pay for a model call"
		return result, nil
	}

	alias := TurnKeyAliasPrefix + id
	generated, err := t.Keys.Generate(ctx, litellm.GenerateRequest{
		Alias:     alias,
		UserID:    strings.TrimSpace(req.Context.Workspace),
		Models:    []string{t.Model.name},
		MaxBudget: TurnBudgetUSD,
		Duration:  TurnKeyLifetime,
		Metadata: map[string]string{
			"rejection_id": id,
		},
	})
	if err != nil {
		result.Status = TurnStatusFailed
		result.Reason = sanitizeReason(fmt.Sprintf("could not mint the lesson turn key: %v", err))
		return result, nil
	}
	result.KeyAlias = alias

	var usage Usage
	// Spend and revoke run on a context that survives a cancelled request: a
	// cancelled turn must not leave an unreported key behind. The defer runs on
	// every return after mint, success or failure.
	defer func() {
		cleanup := context.WithoutCancel(ctx)
		if info, infoErr := t.Keys.Info(cleanup, generated.Key); infoErr != nil {
			if t.Logger != nil {
				t.Logger.Warn("lesson turn could not read its key spend",
					"rejection_id", id, "alias", alias, "error", infoErr)
			}
		} else if info.Spend > 0 {
			result.SpendUSD = info.Spend
			result.SpendKnown = true
		}
		if !result.SpendKnown {
			result.SpendUSD, result.SpendKnown = t.pricedSpend(cleanup, generated.Key, usage.RequestID, id, alias)
		}
		if deleteErr := t.Keys.Delete(cleanup, generated.Key); deleteErr != nil {
			if t.Logger != nil {
				t.Logger.Warn("lesson turn could not revoke its key",
					"rejection_id", id, "alias", alias, "error", deleteErr)
			}
		} else {
			result.KeyRevoked = true
		}
		result.At = t.now()
	}()

	raw, callUsage, callErr := t.Model.Ask(ctx, req.Bundle, generated.Key)
	usage = callUsage
	result.PromptTokens = usage.PromptTokens
	result.CompletionTokens = usage.CompletionTokens
	if callErr != nil {
		result.Status = TurnStatusFailed
		result.Reason = sanitizeReason(callErr.Error())
		return result, nil
	}

	validation := ValidateAnswer(raw, req.Context, req.EvidenceDigest)
	if len(validation.Findings) > 0 {
		result.Status = TurnStatusRejected
		result.Reason = sanitizeReason(validation.Reason)
		if result.Reason == "" {
			result.Reason = "the lesson candidate failed validation"
		}
		result.Findings = validation.Findings
		return result, nil
	}
	switch validation.Kind {
	case CandidateKindNoop:
		result.Status = TurnStatusNoop
		result.Reason = sanitizeReason(validation.Reason)
	case CandidateKindLesson:
		if validation.Candidate == nil {
			result.Status = TurnStatusFailed
			result.Reason = "the lesson candidate was missing after validation"
			return result, nil
		}
		result.Status = TurnStatusCandidate
		result.Reason = sanitizeReason(validation.Reason)
		result.Candidate = validation.Candidate
	default:
		result.Status = TurnStatusFailed
		result.Reason = "the model answered an unrecognised lesson kind"
	}
	return result, nil
}

// pricedSpend reads what the proxy booked for this request. A spend log that
// is slow, unreachable or not yet written leaves the record saying the spend
// is unknown and never fails the turn.
func (t *Turn) pricedSpend(
	ctx context.Context, apiKey, requestID, rejectionID, alias string,
) (float64, bool) {
	if t.Keys == nil || requestID == "" {
		return 0, false
	}
	readCtx, cancel := context.WithTimeout(ctx, spendReadTimeout)
	defer cancel()
	send := litellm.SpendRequest{RequestID: requestID, APIKey: apiKey}
	for attempt := 1; ; attempt++ {
		record, err := t.Keys.Spend(readCtx, send)
		if err != nil {
			if t.Logger != nil {
				t.Logger.Warn("lesson turn could not read its priced spend",
					"rejection_id", rejectionID, "alias", alias,
					"request_id", requestID, "error", err)
			}
			return 0, false
		}
		if record.Found {
			if record.USD < 0 {
				return 0, false
			}
			return record.USD, true
		}
		if attempt >= spendReadAttempts {
			return 0, false
		}
		select {
		case <-readCtx.Done():
			return 0, false
		case <-time.After(spendReadInterval):
		}
	}
}

// sanitizeReason keeps a turn reason inside the outcome record bounds and
// removes control characters and credential shapes.
func sanitizeReason(value string) string {
	value = credscan.Redact(value)
	value = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	clipped, _ := clipRunes(value, maxAnswerReasonChars)
	return clipped
}
