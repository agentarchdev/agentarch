package leaderturn

import (
	"strings"
	"testing"
)

// Every field a person or a model writes is cut to its cap before the call, so
// a hostile card body cannot grow the prompt.
func TestBriefCapsEveryField(t *testing.T) {
	long := strings.Repeat("x", 5000)
	brief := NewBrief(BriefInput{
		Charter: Charter{Workspace: "ws", Stage: "intake", PolicyVersion: "v1", ClaimID: "claim-1"},
		Card:    Card{Title: long, Body: long, URL: "https://example.invalid/card", Column: "intake", Actor: "alice"},
		Plan: &Plan{Version: 2, Summary: long, Tasks: []Task{
			{Key: "a", Title: long, Role: "writer", Depth: 1, Status: StatusPlanned},
		}},
		Roster:    []Role{{Role: "writer", Agent: "coder"}},
		Notebook:  []string{long, long, long, long, long, long, long, long, long, long},
		Decisions: []string{long, long, long, long, long, long, long, long, long, long},
	})

	if len([]rune(brief.Card.Title)) > MaxTitleChars+1 {
		t.Fatalf("title length = %d, want at most %d", len([]rune(brief.Card.Title)), MaxTitleChars+1)
	}
	if len([]rune(brief.Card.Body)) > MaxBodyChars+1 {
		t.Fatalf("body length = %d, want at most %d", len([]rune(brief.Card.Body)), MaxBodyChars+1)
	}
	if len(brief.Notebook) != MaxNotebookEntries {
		t.Fatalf("notebook entries = %d, want %d", len(brief.Notebook), MaxNotebookEntries)
	}
	if len(brief.Decisions) != MaxDecisions {
		t.Fatalf("decision entries = %d, want %d", len(brief.Decisions), MaxDecisions)
	}
	if brief.Plan == nil || len(brief.Plan.Tasks) != 1 {
		t.Fatalf("plan = %+v, want the one planned task", brief.Plan)
	}
	if len([]rune(brief.Plan.Tasks[0].Title)) > MaxTaskTitleChars+1 {
		t.Fatalf("briefed task title = %d runes, want at most %d",
			len([]rune(brief.Plan.Tasks[0].Title)), MaxTaskTitleChars+1)
	}
	if brief.Charter.ClaimID != "claim-1" || brief.Card.Actor != "alice" {
		t.Fatalf("brief = %+v, want the identity fields carried unchanged", brief)
	}
	if !strings.HasSuffix(brief.Card.Body, "…") {
		t.Fatal("a cut body does not end in an ellipsis, so a model cannot tell it was cut")
	}
}

// The brief keeps the newest decisions and notes, because the reason a card is
// where it is lies in what happened last.
func TestBriefKeepsTheNewestEntries(t *testing.T) {
	decisions := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		decisions = append(decisions, "turn-"+string(rune('a'+i)))
	}
	brief := NewBrief(BriefInput{Decisions: decisions})
	if len(brief.Decisions) != MaxDecisions {
		t.Fatalf("decisions = %d, want %d", len(brief.Decisions), MaxDecisions)
	}
	if got := brief.Decisions[len(brief.Decisions)-1]; got != "turn-j" {
		t.Fatalf("newest decision = %q, want turn-j", got)
	}
}

// A roster larger than the cap is cut, not refused: the leader can still plan,
// and the brief stays bounded.
func TestBriefCapsTheRoster(t *testing.T) {
	roster := make([]Role, 0, MaxRoles+5)
	for i := 0; i < MaxRoles+5; i++ {
		roster = append(roster, Role{Role: "role-" + string(rune('a'+i)), Agent: "agent"})
	}
	brief := NewBrief(BriefInput{Roster: roster})
	if len(brief.Roster) != MaxRoles {
		t.Fatalf("roster = %d, want %d", len(brief.Roster), MaxRoles)
	}
}
