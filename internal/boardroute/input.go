package boardroute

import (
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
)

// CardInput builds the pinned card workflow input for one routed card.
func (e Entry) CardInput(card cardworkflow.CardRef) cardworkflow.Input {
	return cardworkflow.Input{
		Card:          card,
		PolicyVersion: e.PolicyVersion,
		Squad:         *e.Squad,
		Columns:       columnsFor(*e.Squad),
		FailureColumn: e.FailureColumn,
		SuccessColumn: e.SuccessColumn,
		Leader: cardworkflow.LeaderSpec{
			Agent:        e.Leader.Name,
			Model:        e.Leader.Model,
			Instructions: e.Leader.Instructions,
		},
		Lessons:        e.Lessons,
		Members:        e.Members,
		Policy:         e.Policy,
		RequiredChecks: append([]string(nil), e.RequiredChecks...),
		Workflows:      copyWorkflows(e.Workflows),
	}
}

func columnsFor(squad factory.Squad) map[string]cardworkflow.Column {
	columns := make(map[string]cardworkflow.Column, len(squad.Stages))
	for _, stage := range squad.Stages {
		columns[stage.Column] = cardworkflow.Column{Stage: stage}
	}
	return columns
}
