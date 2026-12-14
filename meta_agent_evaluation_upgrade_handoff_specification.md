# Meta-Agent Evaluation, Upgrade & Handoff Specification

## 1. Workflow Architecture (Temporal)
The Meta-Agent runs as a durable **Temporal** workflow (`MetaAgentUpgradeWorkflow`) triggered asynchronously whenever an agent run completes, stalls, or exceeds retry thresholds.

### State Machine
1. **`FetchTraceActivity`:** Queries Tempo's HTTP API for the full trace (`trace_id`), including prompts, tool calls, errors, token usage, and `gen_ai.agent.version`; per-run cost comes from LiteLLM's spend log.
2. **`EvaluateRunActivity`:**
   * Runs **deterministic checks** (unit tests passed, valid JSON/tool schemas, zero loop-watchdog triggers).
   * Runs **LLM-as-a-Judge** with a Promptfoo scoring rubric (Correctness, Efficiency, Tool Accuracy).
   * Records the scores in the evaluation report. If score >= `0.85` and zero tool errors, workflow terminates (`NO_ACTION`).
3. **`DiagnoseAndPatchActivity`:**
   * Wakes the Meta-Agent (or runs a **DSPy** optimizer) with the failing trace and the current Git version of the agent's `SKILL.md` / `AgentTemplate`.
   * Outputs a structured patch (unified Git diff) and a root-cause summary.
4. **`RegressionTestActivity`:**
   * Executes **Promptfoo** against the project's golden dataset (curated past run traces) using the proposed patch.
   * **Gate:** Patch is rejected (`ABORTED`) if it regresses any golden test case or fails to improve the target failure mode.
5. **`ClassifyRiskAndRolloutActivity`:**
   * Evaluates the diff against the Risk Matrix below.
   * Executes either **Auto-Upgrade** or **Human Handoff**.

## 2. Risk Classification & Handoff Matrix

| Change Type | Risk Level | Rollout Action |
| :--- | :--- | :--- |
| Updating non-privileged `SKILL.md` instructions, examples, or formatting | **Low** | **Auto-Upgrade:** Commit to Git branch, deploy as canary via ArgoCD, monitor next 10 traces. |
| Modifying model selection, temperature, or retry/loop thresholds | **Medium** | **Human Handoff:** Open GitHub/GitLab PR with trace link + Promptfoo before/after scorecard. |
| Changing MCP tool permissions, CEL RBAC policies, or core system prompts | **High** | **Human Handoff (Strict):** Open PR + trigger Paperclip Review Gate / `kagent` `requireApproval` requiring Platform Engineer sign-off. |

## 3. Promptfoo Regression Configuration (Template)
```yaml
# evals/promptfooconfig.yaml
description: "Meta-Agent Regression Gate"
providers:
  - id: "openai:chat:gpt-5"
    config:
      apiBaseUrl: "http://agentgateway.gateway.svc/v1"
      apiKeyEnvar: "META_AGENT_VIRTUAL_KEY"
tests: "file://golden_dataset.yaml" # Exported from the golden-dataset store
defaultTest:
  assert:
    - type: is-valid-openai-tools-call
    - type: llm-rubric
      value: "Response resolves the user spec without hallucinating tool parameters."
```