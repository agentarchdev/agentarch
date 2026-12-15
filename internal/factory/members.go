package factory

import (
	"strings"
)

// MemberDirectory is one workspace's optional people directory from
// members.yaml. It maps stable member ids to display names and the GitHub
// logins a person may act under.
type MemberDirectory struct {
	Members []Member `json:"members,omitempty"`
}

// Member is one person in a workspace's directory.
type Member struct {
	ID           string   `json:"id" yaml:"id"`
	DisplayName  string   `json:"display_name" yaml:"display_name"`
	GitHubLogins []string `json:"github_logins" yaml:"github_logins"`
}

type membersFile struct {
	Members []Member `yaml:"members"`
}

// Validate rejects a directory that cannot identify a person uniquely. Every
// finding names the file and the field a team has to change.
func validateMembers(path string, raw membersFile) (MemberDirectory, []error) {
	var errs []error
	if len(raw.Members) == 0 {
		return MemberDirectory{}, []error{fieldError(path, "members", "must declare at least one member")}
	}
	seenIDs := make(map[string]string, len(raw.Members))
	seenLogins := make(map[string]string)
	members := make([]Member, 0, len(raw.Members))
	for i, member := range raw.Members {
		prefix := "members[" + itoa(i) + "]"
		id := strings.TrimSpace(member.ID)
		display := strings.TrimSpace(member.DisplayName)
		if id == "" {
			errs = append(errs, fieldError(path, prefix+".id", "must not be empty"))
		} else {
			if first, ok := seenIDs[id]; ok {
				errs = append(errs, fieldError(path, prefix+".id",
					"member id %q is also declared by %s", id, first))
			} else {
				seenIDs[id] = prefix
			}
		}
		if display == "" {
			errs = append(errs, fieldError(path, prefix+".display_name", "must not be empty"))
		}
		if len(member.GitHubLogins) == 0 {
			errs = append(errs, fieldError(path, prefix+".github_logins",
				"must list at least one GitHub login"))
		}
		logins := make([]string, 0, len(member.GitHubLogins))
		for j, login := range member.GitHubLogins {
			login = strings.TrimSpace(login)
			field := prefix + ".github_logins[" + itoa(j) + "]"
			if login == "" {
				errs = append(errs, fieldError(path, field, "must not be empty"))
				continue
			}
			key := strings.ToLower(login)
			if first, ok := seenLogins[key]; ok {
				errs = append(errs, fieldError(path, field,
					"GitHub login %q is already mapped by %s", login, first))
			} else {
				seenLogins[key] = field
			}
			logins = append(logins, login)
		}
		members = append(members, Member{
			ID:           id,
			DisplayName:  display,
			GitHubLogins: logins,
		})
	}
	if len(errs) > 0 {
		return MemberDirectory{}, errs
	}
	return MemberDirectory{Members: members}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[pos:])
}

// MemberID returns the stable member id for a GitHub login, compared without
// case. It reports false for an unmapped login.
func (d MemberDirectory) MemberID(login string) (string, bool) {
	login = strings.TrimSpace(login)
	if login == "" {
		return "", false
	}
	for _, member := range d.Members {
		for _, candidate := range member.GitHubLogins {
			if strings.EqualFold(strings.TrimSpace(candidate), login) {
				return member.ID, true
			}
		}
	}
	return "", false
}

// IsZero reports whether the directory is empty.
func (d MemberDirectory) IsZero() bool { return len(d.Members) == 0 }
