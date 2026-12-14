// Package telemetry names the span and resource attributes the run contract
// publishes to the trace store.
//
// Acceptance check 6 queries these names from Tempo by trace id, and the
// Grafana generations dashboard reads the GenAI ones. Renaming one is a
// contract change, not a refactor: a run's trace would stop being sliceable by
// that dimension. attributes_test.go pins each value so the rename fails a
// unit test instead of a cluster run.
package telemetry

// Resource attributes travel on the run span's Resource. The adapter sets
// them from the run request; the runner does not build them itself.
const (
	ResourceWorkspaceID = "org.workspace_id"
	ResourceProjectID   = "app.project_id"
	ResourceSpecID      = "app.spec_id"
	ResourceAgentName   = "gen_ai.agent.name"
	ResourceKeyAlias    = "user_api_key_alias"
	ResourceRunID       = "agentarch.run.id"
)

// Span attributes. The runner appends prompt, completion, and usage to the
// attributes the adapter builds.
const (
	SpanModel         = "gen_ai.request.model"
	SpanOperation     = "gen_ai.operation.name"
	SpanPrompt        = "gen_ai.prompt"
	SpanCompletion    = "gen_ai.completion"
	SpanInputTokens   = "gen_ai.usage.input_tokens"
	SpanOutputTokens  = "gen_ai.usage.output_tokens"
	SpanToolArguments = "mcp.tool.arguments"
)

// LiteLLMKeyAlias is emitted by the LiteLLM proxy, not by this repository.
// The acceptance joins the run span to LiteLLM's spans in the same trace on
// it; the name is pinned here because nothing on our side would fail first if
// the proxy changed it.
const LiteLLMKeyAlias = "litellm.metadata.user_api_key_alias"
