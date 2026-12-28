package factory

import (
	"fmt"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// boardProvider is the only tracker the handoff supports.
const boardProvider = "github"

// UnmarshalYAML decodes the board block strictly.
//
// It is written by hand rather than decoded into a plain struct because two of
// the spec's rules need the YAML node, not the decoded value: an unknown key
// must name its full path (board.<key>), and project_number must be a quoted
// string. yaml's strict mode accepts an unquoted integer in a string field
// without complaint, so the tag is the only way to tell "7" from 7.
func (b *BoardSettings) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return &nodeProblem{line: node.Line, problem: "must be a mapping with provider, project_number, success_column and failure_column"}
	}
	seen := make(map[string]bool, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if seen[key.Value] {
			return &nodeProblem{line: key.Line, problem: fmt.Sprintf("field %s is defined more than once", key.Value)}
		}
		seen[key.Value] = true
		switch key.Value {
		case "provider":
			text, err := boardScalar(key, value)
			if err != nil {
				return err
			}
			b.Provider = text
		case "project_number":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return &nodeProblem{line: key.Line,
					problem: `must be a quoted string; quote the project number, for example project_number: "7"`}
			}
			b.ProjectNumber = value.Value
		case "success_column":
			text, err := boardScalar(key, value)
			if err != nil {
				return err
			}
			b.SuccessColumn = text
		case "failure_column":
			text, err := boardScalar(key, value)
			if err != nil {
				return err
			}
			b.FailureColumn = text
		case "pull":
			pull, err := parseBoardPull(key, value)
			if err != nil {
				return err
			}
			b.Pull = pull
		default:
			return &nodeProblem{line: key.Line,
				problem: fmt.Sprintf("field %s not found in type factory.boardSettings", key.Value)}
		}
	}
	return nil
}

// parseBoardPull decodes the board.pull block strictly.
func parseBoardPull(key, value *yaml.Node) (*BoardPullSettings, error) {
	if value.Kind != yaml.MappingNode {
		return nil, &nodeProblem{line: key.Line, problem: "must be a mapping with columns"}
	}
	seen := make(map[string]bool, len(value.Content)/2)
	pull := &BoardPullSettings{}
	for i := 0; i+1 < len(value.Content); i += 2 {
		field, fieldValue := value.Content[i], value.Content[i+1]
		if seen[field.Value] {
			return nil, &nodeProblem{line: field.Line, problem: fmt.Sprintf("field pull.%s is defined more than once", field.Value)}
		}
		seen[field.Value] = true
		switch field.Value {
		case "columns":
			if fieldValue.Kind != yaml.SequenceNode {
				return nil, &nodeProblem{line: field.Line, problem: "must be a list of column names"}
			}
			for _, node := range fieldValue.Content {
				if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
					return nil, &nodeProblem{line: node.Line, problem: "each column must be a string"}
				}
				pull.Columns = append(pull.Columns, node.Value)
			}
		default:
			return nil, &nodeProblem{line: field.Line,
				problem: fmt.Sprintf("field pull.%s not found in type factory.boardPullSettings", field.Value)}
		}
	}
	return pull, nil
}

// boardScalar requires a scalar string. A column name such as Review is a
// string; a value such as 2024 is an integer node and needs quotes.
func boardScalar(key, value *yaml.Node) (string, error) {
	if value.Kind != yaml.ScalarNode {
		return "", &nodeProblem{line: key.Line, problem: "must be a string"}
	}
	if value.Tag != "!!str" && value.Tag != "!!null" {
		return "", &nodeProblem{line: key.Line, problem: fmt.Sprintf("must be a string, got %s", value.Tag)}
	}
	return value.Value, nil
}

// validateBoard checks the block once it is decoded. It names the full field
// path so the finding points at the line a team edited.
func validateBoard(file string, board *BoardSettings) []error {
	if board == nil {
		return nil
	}
	var errs []error
	switch board.Provider {
	case "":
		errs = append(errs, fieldError(file, "board.provider", "is required"))
	case boardProvider:
	default:
		errs = append(errs, fieldError(file, "board.provider",
			"must be %q, got %q", boardProvider, board.Provider))
	}
	if board.ProjectNumber == "" {
		errs = append(errs, fieldError(file, "board.project_number", "is required"))
	}
	if board.SuccessColumn == "" {
		errs = append(errs, fieldError(file, "board.success_column", "is required"))
	}
	if board.FailureColumn == "" {
		errs = append(errs, fieldError(file, "board.failure_column", "is required"))
	}
	if board.SuccessColumn != "" && board.FailureColumn == board.SuccessColumn {
		errs = append(errs, fieldError(file, "board.failure_column",
			"must differ from success_column %q", board.SuccessColumn))
	}
	if board.Pull != nil {
		errs = append(errs, validateBoardPull(file, board.Pull)...)
	}
	return errs
}

func validateBoardPull(file string, pull *BoardPullSettings) []error {
	const field = "board.pull.columns"
	if pull == nil || len(pull.Columns) == 0 {
		return []error{fieldError(file, field, "must list at least one column when board.pull is declared")}
	}
	if len(pull.Columns) > 20 {
		return []error{fieldError(file, field, "must have at most 20 columns, got %d", len(pull.Columns))}
	}
	seen := make(map[string]bool, len(pull.Columns))
	var errs []error
	for i, raw := range pull.Columns {
		name := strings.TrimSpace(raw)
		itemField := fmt.Sprintf("%s[%d]", field, i)
		switch {
		case name == "":
			errs = append(errs, fieldError(file, itemField, "must not be empty"))
		case seen[name]:
			errs = append(errs, fieldError(file, itemField, "column %q is listed more than once", name))
		default:
			seen[name] = true
		}
	}
	return errs
}

// validateBoardPullAgainstSquad refuses pull columns that are missing from the
// squad or are human/none stages, so the puller can never synthesize an
// approval.
func validateBoardPullAgainstSquad(file string, board *BoardSettings, squad *Squad) []error {
	if board == nil || board.Pull == nil || len(board.Pull.Columns) == 0 {
		return nil
	}
	if squad == nil {
		return []error{fieldError(file, "board.pull.columns",
			"requires squad.yaml so each pull column names a non-human stage")}
	}
	stages := make(map[string]SquadStage, len(squad.Stages))
	for _, stage := range squad.Stages {
		stages[stage.Column] = stage
	}
	var errs []error
	for i, raw := range board.Pull.Columns {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		stage, ok := stages[name]
		if !ok {
			errs = append(errs, fieldError(file, fmt.Sprintf("board.pull.columns[%d]", i),
				"column %q has no stage in squad.yaml", name))
			continue
		}
		switch stage.Action {
		case SquadActionAgent, SquadActionLeader, SquadActionVerify, SquadActionWorkflow:
		default:
			errs = append(errs, fieldError(file, fmt.Sprintf("board.pull.columns[%d]", i),
				"column %q is a %s stage; the puller only starts agent, leader, verify, or workflow stages", name, stage.Action))
		}
	}
	return errs
}
