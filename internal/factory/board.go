package factory

import (
	"fmt"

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
		default:
			return &nodeProblem{line: key.Line,
				problem: fmt.Sprintf("field %s not found in type factory.boardSettings", key.Value)}
		}
	}
	return nil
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
	return errs
}
