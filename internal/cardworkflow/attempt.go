package cardworkflow

import "strconv"

// currentAttempt is the card's attempt, with an old record's zero read as the
// first attempt. Attempt 1 is the card's first round of work; every accepted
// rework adds one.
func currentAttempt(state CardState) int {
	if state.Attempt < 1 {
		return 1
	}
	return state.Attempt
}

// AttemptKey is the key one stage's work is recorded under for one attempt. It
// is the run key, the leader-turn key, and the prefix of a child's marker, so a
// rework can start the same stage again without colliding with the run or the
// plan it replaces.
func AttemptKey(column string, attempt int) string {
	if attempt < 1 {
		attempt = 1
	}
	return column + "/" + strconv.Itoa(attempt)
}

// attemptValue reads a per-attempt map. A record written before this slice has
// a bare column key, which reads as the first attempt; nothing is rewritten, so
// an old card and a new one are read by the same code.
func attemptValue(m map[string]string, column string, attempt int) (string, bool) {
	if m == nil {
		return "", false
	}
	if value, ok := m[AttemptKey(column, attempt)]; ok {
		return value, true
	}
	if attempt <= 1 {
		value, ok := m[column]
		return value, ok
	}
	return "", false
}

// attemptCount reads a per-attempt counter map with the same fallback.
func attemptCount(m map[string]int, column string, attempt int) (int, bool) {
	if m == nil {
		return 0, false
	}
	if value, ok := m[AttemptKey(column, attempt)]; ok {
		return value, true
	}
	if attempt <= 1 {
		value, ok := m[column]
		return value, ok
	}
	return 0, false
}

// attemptCap is how many attempts a card may reach. The squad's limit is read
// with the platform default and ceiling applied, so a config that says nothing
// or says something unreasonable still bounds the card.
func attemptCap(in Input) int {
	return in.Squad.Limits.AttemptCap()
}

// appendBounded adds one record to a bounded log, dropping the oldest when the
// log is full. Every growing field carries a cap, because the state is what a
// ContinueAsNew handoff carries forward.
func appendBounded[T any](log []T, record T, limit int) []T {
	log = append(log, record)
	if limit > 0 && len(log) > limit {
		log = log[len(log)-limit:]
	}
	return log
}

// stageScope is the scope one stage of one attempt is recorded under: the run
// key, the leader-turn key, and the idempotency key's stage part.
//
// The first attempt keeps the bare name. A card minted before this slice has
// bare keys, so its first attempt replays the run it already made instead of
// starting a second one, and a reader that only knows the bare key still finds
// the first attempt. From the second attempt on the scope carries the number,
// which is what keeps a rework from colliding with the work it replaces.
func stageScope(stage string, attempt int) string {
	if attempt <= 1 {
		return stage
	}
	return AttemptKey(stage, attempt)
}
