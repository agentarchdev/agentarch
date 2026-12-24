// Package reviewer resolves an optional advisory reviewer for a human gate.
//
// Assignment is advisory only: the gate still judges every move out by the
// stage's approvers, whatever reviewer the comment names.
package reviewer

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Assignment is the deterministic reviewer result for one gate park.
type Assignment struct {
	Login  string `json:"login,omitempty"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Rule is one CODEOWNERS line: a path pattern and its owners in file order.
type Rule struct {
	Pattern string
	Owners  []string
}

var codeownerRuleCache = map[string]*regexp.Regexp{}

// ParseCodeowners reads CODEOWNERS text. Comment lines, blank lines, and
// inline comments are skipped; the last matching rule wins at lookup time.
func ParseCodeowners(text string) []Rule {
	rules := make([]Rule, 0)
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := stripComment(raw)
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pattern := fields[0]
		if pattern == "" || strings.HasPrefix(pattern, "!") {
			continue
		}
		rules = append(rules, Rule{Pattern: pattern, Owners: append([]string(nil), fields[1:]...)})
	}
	return rules
}

func stripComment(line string) string {
	escaped := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			escaped = !escaped
		case '#':
			if !escaped {
				return line[:i]
			}
			escaped = false
		default:
			escaped = false
		}
	}
	return line
}

// OwnersForPath returns the owners of the last rule matching path. The second
// report is false when no rule matched.
func OwnersForPath(rules []Rule, path string) ([]string, bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(path, "\\", "/")), "./")
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" {
		return nil, false
	}
	var matched []string
	found := false
	for _, rule := range rules {
		if codeownerPatternMatches(rule.Pattern, clean) {
			matched = append([]string(nil), rule.Owners...)
			found = true
		}
	}
	return matched, found
}

func codeownerPatternMatches(pattern, path string) bool {
	pattern = strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	if pattern == "" {
		return false
	}
	anchored := strings.HasPrefix(pattern, "/") || strings.Contains(strings.TrimPrefix(pattern, "/"), "/")
	trimmed := strings.TrimPrefix(pattern, "/")
	if strings.HasSuffix(trimmed, "/") {
		trimmed += "**"
	}
	expr := globPattern(trimmed)
	if anchored {
		re, ok := compileCodeowner(expr)
		return ok && re.MatchString(path)
	}
	re, ok := compileCodeowner("(?:.*/)?" + expr + "$")
	return ok && re.MatchString(path)
}

func globPattern(pattern string) string {
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					out.WriteString("(?:.*/)?")
				} else {
					out.WriteString(".*")
				}
			} else {
				out.WriteString("[^/]*")
			}
		case '?':
			out.WriteString("[^/]")
		case '.', '+', '(', ')', '|', '^', '$', '{', '}', '[', ']', '\\':
			out.WriteByte('\\')
			out.WriteByte(pattern[i])
		default:
			out.WriteByte(pattern[i])
		}
	}
	return out.String()
}

func compileCodeowner(expr string) (*regexp.Regexp, bool) {
	if cached, ok := codeownerRuleCache[expr]; ok {
		return cached, true
	}
	re, err := regexp.Compile("^" + expr + "$")
	if err != nil {
		return nil, false
	}
	codeownerRuleCache[expr] = re
	return re, true
}

// FromMembers picks the lexicographically first member login among the stage
// approvers (or all members when approvers are empty). It is deterministic for
// one pinned member directory.
func FromMembers(approvers []string, members factory.MemberDirectory) Assignment {
	assignment := Assignment{Source: factory.ReviewerSourceMembers}
	candidates := map[string]string{}
	if len(approvers) == 0 {
		for _, member := range members.Members {
			if len(member.GitHubLogins) == 0 {
				continue
			}
			login := strings.TrimSpace(member.GitHubLogins[0])
			if login != "" {
				candidates[strings.ToLower(login)] = login
			}
		}
		if len(candidates) == 0 {
			assignment.Reason = "members.yaml declares no GitHub login"
			return assignment
		}
	} else {
		for _, approver := range approvers {
			login := strings.TrimSpace(approver)
			if login == "" {
				continue
			}
			if _, ok := members.MemberID(login); ok {
				candidates[strings.ToLower(login)] = login
			}
		}
		if len(candidates) == 0 {
			assignment.Reason = "none of the stage approvers are in members.yaml"
			return assignment
		}
	}
	keys := make([]string, 0, len(candidates))
	for key := range candidates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	assignment.Login = candidates[keys[0]]
	return assignment
}

// FromCodeowners resolves paths against CODEOWNERS. Team and email owners are
// not individual assignees; the lexicographically first individual @login is
// chosen deterministically.
func FromCodeowners(text string, paths []string) Assignment {
	assignment := Assignment{Source: factory.ReviewerSourceCodeowners}
	if len(paths) == 0 {
		paths = []string{"*"}
	}
	rules := ParseCodeowners(text)
	seen := map[string]string{}
	matchedRule := false
	for _, path := range paths {
		owners, matched := OwnersForPath(rules, path)
		if !matched {
			continue
		}
		matchedRule = true
		for _, owner := range owners {
			login, ok := individualOwner(owner)
			if !ok {
				continue
			}
			seen[strings.ToLower(login)] = login
		}
	}
	if len(seen) == 0 {
		if matchedRule {
			assignment.Reason = "matching CODEOWNERS rule names no individual @login"
		} else {
			assignment.Reason = fmt.Sprintf("no CODEOWNERS rule matched %s", strings.Join(paths, ", "))
		}
		return assignment
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	assignment.Login = seen[keys[0]]
	return assignment
}

func individualOwner(owner string) (string, bool) {
	owner = strings.TrimSpace(owner)
	if !strings.HasPrefix(owner, "@") || len(owner) < 2 {
		return "", false
	}
	login := strings.TrimPrefix(owner, "@")
	if strings.Contains(login, "/") || strings.ContainsAny(login, " \t") {
		return "", false
	}
	return login, true
}

// Resolve runs the configured source. An unknown or empty source assigns no
// reviewer and explains why.
func Resolve(source string, approvers []string, members factory.MemberDirectory, codeownersText string, paths []string) Assignment {
	switch strings.TrimSpace(source) {
	case "":
		return Assignment{Reason: "reviewer routing is not configured"}
	case factory.ReviewerSourceMembers:
		return FromMembers(approvers, members)
	case factory.ReviewerSourceCodeowners:
		if strings.TrimSpace(codeownersText) == "" {
			return Assignment{Source: factory.ReviewerSourceCodeowners, Reason: "CODEOWNERS is unavailable or empty"}
		}
		return FromCodeowners(codeownersText, paths)
	default:
		return Assignment{Source: strings.TrimSpace(source), Reason: "unknown reviewer source"}
	}
}
