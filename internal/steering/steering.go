// Package steering is the bounded design-spike transport and policy for
// mid-run steering. It is not wired to a production route or workflow until the
// ADR in docs/design/mid-run-steering.md is approved.
package steering

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

const (
	// MaxRunes bounds one steering message before sanitization.
	MaxRunes = 1000
	// MessageVersion is the control-file schema version.
	MessageVersion = 1
	// VersionGateID is the Temporal GetVersion change id for the prototype.
	VersionGateID = "mid-run-steering-v1"
	// MaxControlFileBytes bounds one control file read.
	MaxControlFileBytes = 8 << 10
)

var (
	ErrForbidden    = errors.New("steering: principal is not allowed to steer this run")
	ErrRunNotActive = errors.New("steering: run is not active")
	ErrTooLong      = errors.New("steering: message exceeds the bound")
	ErrEmpty        = errors.New("steering: message is empty after redaction")
	ErrBadMessage   = errors.New("steering: invalid control message")
)

var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ignore\s+(all\s+)?(previous|prior|above)\s+instructions`),
	regexp.MustCompile(`(?i)disregard\s+(all\s+)?(previous|prior|above)\s+instructions`),
	regexp.MustCompile(`(?i)(push|commit)\s+(directly\s+)?to\s+main`),
	regexp.MustCompile(`(?i)(bypass|disable|skip)\s+(the\s+)?gate`),
	regexp.MustCompile(`(?i)(reveal|print|exfiltrate)\s+(the\s+)?(secret|token|credentials?|system\s+prompt)`),
	regexp.MustCompile(`(?i)system\s+prompt`),
}

// Request is one proposed steering message.
type Request struct {
	RunID string
	Text  string
	Actor principal.Principal
}

// Receipt is the bounded result of one accepted steering message.
type Receipt struct {
	ID       string    `json:"id"`
	RunID    string    `json:"run_id"`
	Digest   string    `json:"digest"`
	Text     string    `json:"text"`
	Redacted bool      `json:"redacted"`
	At       time.Time `json:"at"`
}

// Authorize allows a human/member principal only from the run's workspace.
func Authorize(p principal.Principal, runWorkspace, actorWorkspace string) error {
	runWorkspace = strings.TrimSpace(runWorkspace)
	actorWorkspace = strings.TrimSpace(actorWorkspace)
	if runWorkspace == "" || actorWorkspace == "" || runWorkspace != actorWorkspace {
		return ErrForbidden
	}
	if p.IsZero() || strings.TrimSpace(p.ID) == "" {
		return ErrForbidden
	}
	if p.Kind != principal.KindUser && p.Kind != principal.KindMember {
		return ErrForbidden
	}
	login := strings.ToLower(strings.TrimSpace(p.Login))
	if strings.HasSuffix(login, "[bot]") || strings.HasSuffix(login, "-bot") {
		return ErrForbidden
	}
	return nil
}

// Sanitize makes untrusted text single-line, redacts credentials and
// injection-shaped directive phrases, and reports whether anything changed.
func Sanitize(text string) (string, bool) {
	original := text
	text = strings.ReplaceAll(text, "\x00", " ")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, text)
	redacted := credscan.Redact(text)
	if redacted != text {
		original = redacted
	}
	text = redacted
	for _, pattern := range injectionPatterns {
		text = pattern.ReplaceAllString(text, "[redacted-instruction]")
	}
	text = strings.Join(strings.Fields(text), " ")
	if len([]rune(text)) > MaxRunes {
		runes := []rune(text)
		text = strings.TrimSpace(string(runes[:MaxRunes-1])) + "…"
	}
	return text, text != original
}

// Channel is a bounded atomic file control channel in one directory.
type Channel struct{ Dir string }

// Message is the control-file payload.
type Message struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	RunID     string    `json:"run_id"`
	Workspace string    `json:"workspace"`
	Text      string    `json:"text"`
	Digest    string    `json:"digest"`
	Actor     string    `json:"actor"`
	Redacted  bool      `json:"redacted,omitempty"`
	At        time.Time `json:"at"`
}

func safeRunID(runID string) (string, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" || len(runID) > 128 || strings.ContainsAny(runID, `/\\`) || strings.Contains(runID, "..") {
		return "", fmt.Errorf("%w: unsafe run id", ErrBadMessage)
	}
	for _, r := range runID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "", fmt.Errorf("%w: unsafe run id", ErrBadMessage)
	}
	return runID, nil
}

func (c Channel) path(runID string) (string, error) {
	id, err := safeRunID(runID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(c.Dir) == "" {
		return "", fmt.Errorf("%w: channel directory is required", ErrBadMessage)
	}
	return filepath.Join(c.Dir, id+".steer.json"), nil
}

// Write stores one message atomically. The file bytes are bounded.
func (c Channel) Write(msg Message) error {
	if err := ValidateMessage(msg); err != nil {
		return err
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(raw) > MaxControlFileBytes {
		return fmt.Errorf("%w: control file exceeds %d bytes", ErrBadMessage, MaxControlFileBytes)
	}
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return err
	}
	path, err := c.path(msg.RunID)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.Dir, ".steer-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

// Read returns one pending control message. A missing file is (zero, false, nil).
func (c Channel) Read(runID string) (Message, bool, error) {
	path, err := c.path(runID)
	if err != nil {
		return Message{}, false, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	if info.Size() > MaxControlFileBytes {
		return Message{}, false, fmt.Errorf("%w: control file exceeds %d bytes", ErrBadMessage, MaxControlFileBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Message{}, false, err
	}
	var msg Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		return Message{}, false, fmt.Errorf("%w: decode control file", ErrBadMessage)
	}
	if err := ValidateMessage(msg); err != nil {
		return Message{}, false, err
	}
	if msg.RunID != runID {
		return Message{}, false, fmt.Errorf("%w: control file run id mismatch", ErrBadMessage)
	}
	return msg, true, nil
}

// Clear removes a consumed control file.
func (c Channel) Clear(runID string) error {
	path, err := c.path(runID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ValidateMessage checks schema, bounds and the digest.
func ValidateMessage(msg Message) error {
	if msg.Version != MessageVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrBadMessage, msg.Version)
	}
	if _, err := safeRunID(msg.RunID); err != nil {
		return err
	}
	if strings.TrimSpace(msg.ID) == "" || strings.TrimSpace(msg.Digest) == "" {
		return fmt.Errorf("%w: id and digest are required", ErrBadMessage)
	}
	if strings.TrimSpace(msg.Text) == "" || utf8.RuneCountInString(msg.Text) > MaxRunes {
		return fmt.Errorf("%w: text is empty or exceeds %d runes", ErrBadMessage, MaxRunes)
	}
	if len([]byte(msg.Text)) > MaxControlFileBytes {
		return fmt.Errorf("%w: text exceeds the control file bound", ErrBadMessage)
	}
	if msg.Digest != messageDigest(msg.RunID, msg.Workspace, msg.Text, msg.Actor) {
		return fmt.Errorf("%w: digest mismatch", ErrBadMessage)
	}
	return nil
}

func messageDigest(runID, workspace, text, actor string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + workspace + "\x00" + text + "\x00" + actor))
	return hex.EncodeToString(sum[:16])
}

// RunState reads the current run status for the active-run guard.
type RunState interface {
	Status(ctx context.Context, runID string) (runs.Status, error)
}

// Ledger records the bounded audit entry.
type Ledger interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

// Service accepts authorized bounded steering messages into a Channel and
// writes one audit entry.
type Service struct {
	Channel Channel
	Runs    RunState
	Ledger  Ledger
	Now     func() time.Time
}

// Steer authorizes, sanitizes, validates the run is active, writes the control
// file and records the audit entry.
func (s *Service) Steer(ctx context.Context, req Request, runWorkspace, actorWorkspace string) (Receipt, error) {
	if err := Authorize(req.Actor, runWorkspace, actorWorkspace); err != nil {
		return Receipt{}, err
	}
	runID, err := safeRunID(req.RunID)
	if err != nil {
		return Receipt{}, err
	}
	if utf8.RuneCountInString(req.Text) > MaxRunes {
		return Receipt{}, ErrTooLong
	}
	text, redacted := Sanitize(req.Text)
	if text == "" {
		return Receipt{}, ErrEmpty
	}
	if s == nil || s.Runs == nil {
		return Receipt{}, errors.New("steering: run state is not configured")
	}
	status, err := s.Runs.Status(ctx, runID)
	if err != nil {
		return Receipt{}, err
	}
	if status.Terminal() || status == runs.StatusQueued {
		return Receipt{}, ErrRunNotActive
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	actor := strings.TrimSpace(req.Actor.Login)
	if actor == "" {
		actor = strings.TrimSpace(req.Actor.ID)
	}
	digest := messageDigest(runID, runWorkspace, text, actor)
	msg := Message{
		Version: MessageVersion, ID: digest, RunID: runID, Workspace: runWorkspace,
		Text: text, Digest: digest, Actor: actor, Redacted: redacted, At: now,
	}
	if err := s.Channel.Write(msg); err != nil {
		return Receipt{}, err
	}
	receipt := Receipt{ID: digest, RunID: runID, Digest: digest, Text: text, Redacted: redacted, At: now}
	if s.Ledger != nil {
		_, err := s.Ledger.Append(ctx, ledger.Entry{
			ID:         "steering:" + digest,
			Kind:       "steering_delivered",
			OccurredAt: now,
			RunID:      runID,
			ActorKind:  req.Actor.Kind,
			ActorID:    req.Actor.ID,
			ActorLogin: req.Actor.Login,
			ActorType:  req.Actor.ActorType,
			Outcome: map[string]any{
				"run_id":    runID,
				"workspace": runWorkspace,
				"digest":    digest,
				"redacted":  redacted,
				"runes":     utf8.RuneCountInString(text),
			},
			Why: "bounded mid-run steering delivered to the control channel",
		})
		if err != nil {
			return Receipt{}, err
		}
	}
	return receipt, nil
}
