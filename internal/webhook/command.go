package webhook

import "github.com/agentarchdev/agentarch/internal/commentcmd"

// AnswerCommand is the shared parsed /answer command.
type AnswerCommand = commentcmd.AnswerCommand

// ParseComment parses the bounded /answer command. It reports false for a
// comment that does not start with the command token.
func ParseComment(body string) (AnswerCommand, bool) {
	return commentcmd.ParseComment(body)
}

// ParseAnswer is an alias for ParseComment.
func ParseAnswer(body string) (AnswerCommand, bool) {
	return commentcmd.ParseComment(body)
}
