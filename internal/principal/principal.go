// Package principal identifies who requested or performed an action.
package principal

import (
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Kinds and actor types recorded with a principal.
const (
	KindUser      = "user"
	KindService   = "service"
	KindSystem    = "system"
	KindRun       = "run"
	KindMember    = "member"
	KindWorkspace = "workspace"

	ActorUser    = "user"
	ActorBot     = "bot"
	ActorService = "service"
	ActorSystem  = "system"

	ResolutionWorkspaceMember = "workspace_member"
	ResolutionServiceToken    = "service_token"
	ResolutionSystem          = "system"
	ResolutionUnresolved      = "unresolved"

	// ResolutionMemberLogin is a GitHub user whose login matched a workspace
	// member directory entry.
	ResolutionMemberLogin = "member_login"
	// ResolutionUnknownUser is a GitHub user with no directory entry.
	ResolutionUnknownUser = "unknown_user"
	// ResolutionNonUserActor is a bot, organization or mannequin sender.
	ResolutionNonUserActor = "non_user_actor"
	// ResolutionMissingActor is a delivery carrying no sender.
	ResolutionMissingActor = "missing_actor"
	// ResolutionAPIRequest is a run created by the API with no GitHub actor.
	ResolutionAPIRequest = "api_request"
)

// Principal is the platform identity attached to a decision or run request.
type Principal struct {
	Kind       string `json:"kind,omitempty"`
	ID         string `json:"id,omitempty"`
	Login      string `json:"login,omitempty"`
	ActorType  string `json:"actor_type,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// Workspace returns a resolved workspace member.
func Workspace(id, login string) Principal {
	return Principal{
		Kind:       KindUser,
		ID:         id,
		Login:      login,
		ActorType:  ActorUser,
		Resolution: ResolutionWorkspaceMember,
	}
}

// Service returns a service-token principal.
func Service(name string) Principal {
	return Principal{
		Kind:       KindService,
		ID:         name,
		Login:      name,
		ActorType:  ActorService,
		Resolution: ResolutionServiceToken,
	}
}

// System returns the platform's own principal.
func System(name string) Principal {
	return Principal{
		Kind:       KindSystem,
		ID:         name,
		Login:      name,
		ActorType:  ActorSystem,
		Resolution: ResolutionSystem,
	}
}

// IsZero reports whether the principal is unset.
func (p Principal) IsZero() bool {
	return p.Kind == "" && p.ID == "" && p.Login == ""
}

// Resolve maps one GitHub sender to the platform's principal. A matching
// member login pins the stable member id; an unmapped User is attributed to
// the workspace; a bot, organization or mannequin is a service actor; a
// missing sender is the workspace with resolution missing_actor.
func Resolve(workspaceID, login, actorType string, members factory.MemberDirectory) Principal {
	workspaceID = strings.TrimSpace(workspaceID)
	login = strings.TrimSpace(login)
	rawType := strings.TrimSpace(actorType)
	if login == "" {
		return Principal{
			Kind:       KindWorkspace,
			ID:         workspaceID,
			ActorType:  rawType,
			Resolution: ResolutionMissingActor,
		}
	}
	switch strings.ToLower(rawType) {
	case "bot", "organization", "mannequin":
		return Principal{
			Kind:       KindService,
			ID:         serviceID(rawType, login),
			Login:      login,
			ActorType:  canonicalActorType(rawType),
			Resolution: ResolutionNonUserActor,
		}
	case "", "user":
		if memberID, ok := members.MemberID(login); ok {
			return Principal{
				Kind:       KindMember,
				ID:         memberID,
				Login:      login,
				ActorType:  "User",
				Resolution: ResolutionMemberLogin,
			}
		}
		return Principal{
			Kind:       KindWorkspace,
			ID:         workspaceID,
			Login:      login,
			ActorType:  "User",
			Resolution: ResolutionUnknownUser,
		}
	default:
		// Any other provider actor type is not a person; attribute it to a
		// service principal rather than inventing a member id.
		return Principal{
			Kind:       KindService,
			ID:         serviceID(rawType, login),
			Login:      login,
			ActorType:  rawType,
			Resolution: ResolutionNonUserActor,
		}
	}
}

// APIRequest returns the workspace-attributed principal for a run created by
// the API with no GitHub actor.
func APIRequest(workspaceID string) Principal {
	return Principal{
		Kind:       KindWorkspace,
		ID:         strings.TrimSpace(workspaceID),
		Resolution: ResolutionAPIRequest,
	}
}

// UserID is the LiteLLM user_id for spend attribution: the member id when the
// principal is a member, otherwise the workspace id.
func (p Principal) UserID(workspaceID string) string {
	if p.Kind == KindMember && strings.TrimSpace(p.ID) != "" {
		return p.ID
	}
	return strings.TrimSpace(workspaceID)
}

func serviceID(actorType, login string) string {
	return strings.ToLower(strings.TrimSpace(actorType)) + ":" + strings.ToLower(strings.TrimSpace(login))
}

func canonicalActorType(actorType string) string {
	switch strings.ToLower(strings.TrimSpace(actorType)) {
	case "bot":
		return "Bot"
	case "organization":
		return "Organization"
	case "mannequin":
		return "Mannequin"
	case "user":
		return "User"
	default:
		return strings.TrimSpace(actorType)
	}
}
