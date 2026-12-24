# Bounded mid-run steering (F-13, design spike)

Status: design spike only. **No production route, workflow, or wrapper change
is approved or scheduled by this document.** The transport and policy
prototype in `internal/steering` is unwired and exists only to prove the
bounds, authorization, audit, replay gate, and live k3s transport.

## Problem

Long-running coding and verification runs sometimes need a bounded steer from
a person already looking at the card (for example "focus on the parser
regression, not the docs"). Steering must never become a way to widen a
repository/token scope, bypass a gate, change the branch or base, or inject
unbounded instructions into a run that is about to push code.

## Options evaluated

1. **New turn in the existing pod (multi-turn harness interruption).**
   The Temporal signal would inject a new user turn into the live harness.
   Rejected for the first product version: it changes harness prompts and
   provider sessions mid-flight, cannot be reliably replayed across SDK
   versions, complicates timeout/credential accounting, and lets a second
   turn race the first turn's pending tool calls and diff.
2. **Controlled queued follow-up run.**
   A steer is stored as bounded feedback and starts a normal follow-up run on
   the same card/branch after the current run reaches a terminal check. This is
   the safest fallback and reuses existing PR-follow-up bounds, claim fencing,
   and cost accounting, but it is not mid-run: the current run finishes with
   its old instruction and the effect is observed in a new pod.
3. **Bounded control-file instruction observed at safe checkpoints.**
   The Temporal workflow validates and audits the steer, writes one bounded
   JSON control file (run id scoped, atomic rename, digest) into the pod's
   workspace channel, and the wrapper/stub runner reads it only at defined
   safe checkpoints (between harness invocations, or before a gate fix turn),
   folding the sanitized text into the untrusted feedback section of
   `task.md`. Never read inside a gate command or after staging starts.

**Recommendation for a future approved phase:** option 3 for same-pod steering
at explicit safe checkpoints, with option 2 as the fallback when the current
run has already entered staging/commit/push or its wrapper image predates the
steering version gate. Start with an opt-in workspace/platform flag, default
off; optional chat/Slack intake is only a later adapter that must pass the same
authorization, bounds, audit, and redaction checks.

## Transport contract (spike implementation)

- `internal/steering.Channel` reads/writes `<dir>/<runID>.steer.json` with
  atomic temporary-file rename, mode `0600`, schema `version: 1`, 8 KiB file
  bound, safe run-id grammar, and a digest over run/workspace/text/actor.
  Missing file means no steering; malformed/oversized/digest-mismatched files
  are rejected by the reader.
- `Service.Steer` authorizes the principal, bounds raw text to 1,000 runes,
  sanitizes it (control characters removed, credential patterns redacted,
  injection-shaped directives such as "ignore previous instructions", "push to
  main", "bypass gate", "reveal secret" replaced with
  `[redacted-instruction]`), requires the run status to be active
  (queued/terminal/canceled refused), writes the control file, then appends one
  `steering_delivered` ledger entry with run id, workspace, digest, actor, and
  bounded metadata. The raw secret is never stored in the audit row.
- The prototype Temporal gate `SteeringEnabled` uses `workflow.GetVersion`
  with change id `mid-run-steering-v1` (min supported `DefaultVersion`, max 1).
  A history recorded before the gate answers `DefaultVersion` and takes the
  legacy branch with no steering signal handling; a fresh execution records v1.
  A future product workflow must additionally carry the version bit across
  ContinueAsNew, like the card workflow patches.

## Authorization and cancellation/timeout

- Allowed principals: authenticated user or workspace member from the run's
  workspace only. Service/system tokens, bots, missing principals, and a
  principal acting on another workspace are refused.
- Canceled, queued, and terminal runs refuse steering before writing a control
  file or audit entry. A future product route must also cap rates and reject
  once the run enters its final safe checkpoint (staging/commit/push) or is
  being canceled.
- The control file has no effect on its own: the runner must ignore it after
  the timeout/deadline and clear it after consumption. The wrapper's existing
  run timeout, gate env scrubbing, diff guards, and secret scanning remain the
  authority.

## Proof in this spike

- `internal/steering` tests prove the file transport against a stub runner
  polling the channel, bounded observable effect + log line, authorization and
  cross-workspace refusal, canceled-run refusal, oversized/injection/credential
  redaction, ledger audit (in-memory and Postgres), and the Temporal
  GetVersion legacy-vs-fresh branch.
- `scripts/acceptance/steering-probe.sh` runs a live k3s busybox probe
  container reading the same control-file channel from a node hostPath, writes
  one bounded steer from the host, and verifies the acked result and container
  log. The audit half is verified by the steering tests (including Postgres
  when `TEST_DATABASE_URL` is set). Product implementation remains a separate
  phase requiring approval.
