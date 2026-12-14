package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAttributeNames pins the exact strings the acceptance query and the
// Grafana dashboard depend on. Change a constant and this test names the
// contract it broke.
func TestAttributeNames(t *testing.T) {
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"workspace resource", ResourceWorkspaceID, "org.workspace_id"},
		{"project resource", ResourceProjectID, "app.project_id"},
		{"spec resource", ResourceSpecID, "app.spec_id"},
		{"agent resource", ResourceAgentName, "gen_ai.agent.name"},
		{"key alias resource", ResourceKeyAlias, "user_api_key_alias"},
		{"run id resource", ResourceRunID, "agentarch.run.id"},
		{"model span", SpanModel, "gen_ai.request.model"},
		{"operation span", SpanOperation, "gen_ai.operation.name"},
		{"prompt span", SpanPrompt, "gen_ai.prompt"},
		{"completion span", SpanCompletion, "gen_ai.completion"},
		{"input tokens span", SpanInputTokens, "gen_ai.usage.input_tokens"},
		{"output tokens span", SpanOutputTokens, "gen_ai.usage.output_tokens"},
		{"tool arguments span", SpanToolArguments, "mcp.tool.arguments"},
		{"litellm key alias", LiteLLMKeyAlias, "litellm.metadata.user_api_key_alias"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Fatalf("attribute = %q, contract expects %q", test.got, test.want)
			}
		})
	}
}

// TestRunnerEmitsTheContract reads the two chart templates the query depends
// on: the runner must stamp the GenAI attributes and the Collector must scrub
// the attributes that can carry a key. A rename in either shell string fails
// here rather than in a cluster.
func TestRunnerEmitsTheContract(t *testing.T) {
	files := map[string][]string{
		"deploy/templates/sandboxtemplate.yaml":       {SpanPrompt, SpanCompletion, SpanInputTokens, SpanOutputTokens},
		"deploy/templates/otel-collector-config.yaml": {SpanPrompt, SpanCompletion, SpanToolArguments},
	}
	for path, keys := range files {
		body, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, key := range keys {
			if !strings.Contains(string(body), key) {
				t.Fatalf("%s does not emit or scrub %q", path, key)
			}
		}
	}
}
