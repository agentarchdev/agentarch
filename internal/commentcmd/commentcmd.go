// Package commentcmd parses the bounded /answer command shared by the signed
// comment hook and the card workflow.
package commentcmd

import (
	"strings"
	"unicode/utf8"
)

// Command bounds. The ids are safe tokens with fixed caps; the reason is
// trimmed text cut to its cap.
const (
	// MaxQuestionIDChars and MaxOptionIDChars bound the two command tokens.
	MaxQuestionIDChars = 64
	MaxOptionIDChars   = 64
	// MaxReasonChars bounds the optional reason.
	MaxReasonChars = 500
)

// AnswerCommand is one parsed /answer comment.
type AnswerCommand struct {
	QuestionID string
	OptionID   string
	Reason     string
	// Valid is false when the comment starts with /answer but does not fit
	// the grammar or its bounds. The card workflow refuses such a command
	// with a comment instead of treating it as an answer.
	Valid   bool
	Problem string
}

// ParseComment reads one comment body. It reports false when the first token
// is not exactly /answer, meaning the comment is not a command and is ignored
// before anything is signalled. A comment that starts with /answer is always
// reported as a command, valid or not, so a malformed command can be refused.
func ParseComment(body string) (AnswerCommand, bool) {
	trimmed := strings.TrimSpace(body)
	if !startsWithAnswerToken(trimmed) {
		return AnswerCommand{}, false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 3 {
		return AnswerCommand{Problem: "expected /answer <question-id> <option-id> [reason]"}, true
	}
	questionID := fields[1]
	optionID := fields[2]
	if !safeToken(questionID, MaxQuestionIDChars) {
		return AnswerCommand{QuestionID: questionID, Problem: "question id must be a safe token of at most 64 characters"}, true
	}
	if !safeToken(optionID, MaxOptionIDChars) {
		return AnswerCommand{QuestionID: questionID, OptionID: optionID, Problem: "option id must be a safe token of at most 64 characters"}, true
	}
	reason := ""
	if len(fields) > 3 {
		reason = strings.Join(fields[3:], " ")
	}
	reason = cutReason(reason, MaxReasonChars)
	return AnswerCommand{
		QuestionID: questionID,
		OptionID:   optionID,
		Reason:     reason,
		Valid:      true,
	}, true
}

func startsWithAnswerToken(text string) bool {
	const token = "/answer"
	if !strings.HasPrefix(text, token) {
		return false
	}
	if len(text) == len(token) {
		return true
	}
	switch text[len(token)] {
	case ' ', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}

func safeToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for i, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_', r == ':':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func cutReason(reason string, max int) string {
	reason = strings.TrimSpace(reason)
	if max <= 0 || utf8.RuneCountInString(reason) <= max {
		return reason
	}
	return strings.TrimSpace(string([]rune(reason)[:max]))
}
