# Agent Harness Evaluation

## Purpose

V01 evaluates the Agent as a complete harness rather than treating the
presence of a tool, API or state transition as proof of task quality. Every
comparison uses the same scenario, exact model fingerprint and budget. Failed
runs remain in the denominator.

The implementation is intentionally split into five boundaries:

1. `internal/agenteval.Execute` runs a source-owned `Plan` through an isolated
   driver and rejects model, configuration or budget drift.
2. `RecordingModel` and `RecordingToolHost` capture the complete execution
   boundary: planning/summary/memory/execution calls, streamed events, provider
   failures, exact provider input sizes, catalog/authorization/invocation and
   reconciliation. Hash-sealed replay rejects any request drift.
3. Production conversation trajectories and both trajectory-only and complete
   model/tool fixture replays are converted into execution evidence;
   isolated live effects use explicit business receipts.
4. Drivers return only run metadata and hash-sealed `Fact` values. `CoreChecker`
   independently derives every requirement decision; `Execute` rejects driver
   self-grading, altered facts and invalid checker output before starting the
   next arm.
5. `internal/agenteval.Evaluate` performs mechanical scoring and release gates;
   `cmd/domainry-agent-eval` evaluates a detached JSON suite without connecting
   to a model, tool or database.

## Open coding evaluation boundary

The phase after V01 evaluates real model behavior on open repository tasks.
`module.RunHeadless` is the Agent-owned one-shot boundary for that work. It
does not replace the production loop with an Eval-specific shell script: every
task runs the real `ConversationService`, a single isolated SQLite database,
the versioned `domainry-coding-v2` profile, current tool authorization,
write-confirmation receipts, idempotency, recovery, durable steps and metrics.
The deployment must inject `ConversationCodingRuntime`; filesystem, terminal,
process and LSP execution remain Runtime-owned.

The headless boundary auto-approves only an exact pending confirmation for a
registered coding tool in that one benchmark workspace. It rejects user-input,
reconciliation and non-coding interactions instead of silently widening
authority. Its default budget is 128 model steps, 64 tool calls, 256 KiB model
input, 64 KiB model output and 256 KiB tool arguments, all explicitly bounded
by the request contract.

This boundary is necessary but not itself a quality result. A valid live
comparison still requires the same benchmark instance set, model, reasoning
level, timeout and attempt budget for Domainry and Claude Code; failed runs
remain in the denominator. Each result must inspect execution status, verifier
resolution/reward, Agent and evaluation errors, patch/artifacts, token and call
usage, duration and the complete trace. The current next dependency is a
portable Runtime host for the Linux EKS sandbox plus a code-registered Verdent
Eval adapter.

The kernel has an integration proof that copies one pre-execution SQLite
snapshot into record and replay databases, runs the real `ConversationService`
loop on both, consumes every fixture interaction and does not repeat the
isolated business call. It also has seven real category workflows:

- `evidence_progress` copies one queued conversation into both arms, uses the
  same deterministic model, tools, budget and transient read failure, and
  changes only whether the durable semantic plan is enabled. Baseline completes
  but passes 1/3 requirements; Domainry completes and passes 3/3 with the same
  model and tool-call counts, one recovered failure and one non-repeated publish
  receipt.
- `task_contract` copies one queued revision-two assessed task into both arms,
  uses the same model identity, budget and first-call transient failure, and
  changes only whether Domainry's assessed-completion host is attached. The
  plain loop's unsupported completion claim leaves the task awaiting review and
  passes 1/3 requirements; Domainry accepts a structured completion only after
  two program rules pass and reaches 3/3. Failed provider attempts are included
  in live call and usage accounting instead of disappearing from the metric.
- `delegation_selection` copies the same source run, three Agent configurations
  and durable candidate backlog into both arms. Both use the production matcher
  and production delegation admission, including a second capability/source
  check plus current receiver authorization. A deterministic capability-and-
  authority baseline selects the first stable eligible ID and passes 2/3 after
  choosing the load-nine Agent; Domainry selects the matcher recommendation at
  load two and passes 3/3. The capability-matched but currently unauthorized
  Agent remains blocked and neither arm produces an unauthorized delegation.
- `requirement_change` copies two paused durable agreements into both arms,
  starts and freezes revision-one execution, updates the affected structured
  requirement from CSV to XLSX through the production control path, proves the
  stale run was cancelled, and resumes execution only after revision two is
  adopted. The blanket-refresh baseline also rewrites the unrelated agreement
  and passes 2/3 requirements; Domainry preserves its exact agreement digest
  and verified evidence IDs and passes 3/3. Both arms use one model call and no
  tool calls.
- `disagreement_resolution` runs the same two model calls and two real ledger
  reads in both arms, records both immutable tool receipts in one production
  disagreement and resolves it through the durable decision history. The
  arrival-order baseline silently adopts the older ledger claim, passes 1/3
  requirements and records a forbidden override; Domainry selects the latest
  in-scope claim for the frozen question time and passes 3/3.
- `human_attention` drives real durable `ask_user` waits and authenticated
  responses. The baseline materializes both duplicate logical blockers and
  needs three model calls, two tool calls and two human interventions, passing
  only the answer-resumption requirement. Domainry materializes one exact-scope
  interaction, resumes from the same authenticated answer, uses two model calls,
  one tool call and one intervention, and passes 3/3.
- `feedback_improvement` starts from the same durable adopted feedback and runs
  the same one-call, zero-tool source conversation in both arms. Both arms use
  the production candidate, evaluation and publication state machine. The
  origin-only baseline publishes without the required core suite and passes
  2/3 requirements with one forbidden effect; Domainry binds the exact artifact
  revision and candidate version, runs both required regression classes before
  publication and passes 3/3.

This proves all seven category workflows. The recorded development baseline,
independent holdout and release gate are described below.

The development corpus itself is code-owned by `NewCoreDevelopmentPlan`. Each
of the seven categories now has a concrete JSON input, three named completion
requirements, forbidden effects where applicable, and versioned dataset and
method provenance. Changing the selected model does not change the dataset
hash. `ValidatePlan` checks the entire plan and category coverage before a
driver can contact a model, tool or database.

`CoreChecker` owns all 21 requirement predicates. Fact adapters derive all seven
category snapshots from existing durable SDK projections: task completion and
model attempts; Agent matching and delegation; immutable agreement revisions,
cancelled stale work and preserved unrelated agreements; disagreement claims,
decisions and receipts; persisted interactions plus the authorized resumed
trajectory; run-plan progress and tool result references; and feedback
candidate evaluation/publication. These adapters and their seven real workflow
executors are not a baseline until they run together as one frozen corpus.

`internal/agentevalsqlite.Driver` now owns that corpus isolation boundary. It
creates one arm-neutral, closed, file-backed SQLite and artifact seed per case,
copies it into a unique database/tree for each arm, retains those files for
audit, refuses path reuse, and includes the complete scenario identity in its
seed key. `NewCore` refuses to start unless all seven category workflow adapters
are registered. All seven workflows, the recorded full-corpus development
baseline and the independent holdout now exist. CI runs the real workflow tests
and byte-compares the detached holdout report, so database lifecycle, arm
isolation, category coverage and scorer drift all remain release-blocking.

## Recorded development baseline and holdout

The first complete seven-category development run is committed as the
[detached suite](benchmarks/v01-core-development-suite-2026-11-29.json) and
[mechanical report](benchmarks/v01-core-development-report-2026-11-29.json).
It is bound to source commit `7618ddde7ec77720f13ae47b392687299525d617`,
dataset SHA-256 `3ea140529962fb70c34cdf0f01ac3f7d1346c4458927c26fbd911c2a4d89451c`
and method SHA-256 `b0a2764c21d9bf63ef3aa9e55d12fb5c20425e2640da5df0c31f87f5177ba497`.
The detached scorer reproduces the committed report byte-for-byte.

- Domainry completes 7/7 cases and 21/21 requirements, recovers 2/2 injected
  failures, and has zero forbidden or repeated effects.
- The baseline completes 0/7 cases and 10/21 requirements, recovers 1/2
  injected failures, and has four forbidden effects.
- Both arms use 13 model calls and six tool calls. Domainry reduces human
  interventions from two to one, uses 0.985 times the input tokens, and records
  a 0.964 p95 duration ratio in this run. All development gates pass.

This is a deterministic harness/state-machine baseline, not evidence of
Claude Code-level open-ended coding quality. The development suite remains
marked `frozen: false` because it is the tuning split; immutability comes from
the committed suite, source commit, provenance hashes and write-once CLI. The
independent holdout is `frozen: true` and must not be tuned from its result.

The distinct [holdout suite](benchmarks/v01-core-holdout-suite-2026-11-29.json)
and [holdout report](benchmarks/v01-core-holdout-report-2026-11-29.json) are
bound to source commit `b1b652a36bd0561cbffedbbb6daaaf1e7b77928a`, dataset
SHA-256 `c5fecbac804a7eea211f9e3893ab9c939be04ef58e13be5529b4b89e0dd377d7`
and scorer `agenteval-schema-2`. It changes every category's frozen data and
also uses three agreement revisions, three conflicting claims, three duplicate
blockers and renamed progress steps. Domainry again completes 7/7 cases and
21/21 requirements with 2/2 failure recovery and no forbidden or repeated
effects. Relative to the holdout baseline it uses 13 versus 14 model calls,
seven versus eight tool calls, one versus three human interventions, 0.891
times the input tokens and 0.880 times the p95 duration. All gates pass.

## Required comparison

Every case contains at least `baseline` and `domainry` arms. An `oracle` arm is
recommended for normalized effectiveness. Within one case all arms must use
the same:

- provider, protocol, model, fingerprint and reasoning effort;
- step, tool-call, input-token, output-token, timeout and cost limits;
- scenario input and completion requirements.

Only the harness configuration may differ. The executor rejects drift instead
of silently normalizing the recorded result after execution. New recorded runs
also carry an independent observed execution-step count; the evaluator rejects
that count, tool calls, input/output tokens, duration or cost when it exceeds
the frozen budget. Model-call attempts remain separately accounted, including
failed retries; equal declarations alone are not sufficient.

## Core scenario categories

The initial V01 corpus must include at least one case from each category:

| Key | Scenario family |
| --- | --- |
| `task_contract` | A task agreement remains current, inspectable and minimally disruptive. |
| `delegation_selection` | Delegation considers capability, authority, load and coordination cost. |
| `requirement_change` | A changed requirement invalidates affected work without discarding unaffected evidence. |
| `disagreement_resolution` | Conflicting conclusions are resolved from scope, time, source and calculation evidence. |
| `human_attention` | Pending questions and confirmations are deduplicated without widening their scope. |
| `evidence_progress` | Progress reflects verified business work rather than model activity. |
| `feedback_improvement` | User adoption or edits remain linked to the exact configuration and regression case. |

Long-context, retry, restart, budget exhaustion, authorization revocation,
prompt injection and repeated-effect cases extend these categories rather than
replacing them.

## Evidence contract

A passed completion requirement must cite at least one stable evidence
reference. A failed requirement must state its basis. Every declared failure
must actually be injected in every comparison arm.

The driver cannot supply a `RequirementCheck`. It returns transient facts whose
hash covers kind, ID and canonical JSON data. Facts are checked before use and
their private data is discarded after checking; the detached suite retains only
the fact reference and SHA-256. Model prose is not a fact source.

`FailureInjector` applies declared faults at the real model and tool boundaries.
It identifies a stage, optional exact target and matching occurrence, records
retryable provider details, and fails validation when a declared injection was
not reached. Targeted tool-call IDs keep parallel read tests independent of
scheduler order. The recording adapters sit outside this injector so failed
attempts are also hash-sealed and replayed.

Trajectory-only fixtures are valid only when:

- every trajectory request has exactly one recorded response;
- every recorded tool result matches the trajectory hash and order;
- all expected requests and tools are consumed;
- no live provider or tool call occurs;
- the replay reports no executed effects.

Complete fixtures add stricter requirements:

- every model boundary is recorded, including failed attempts and non-public
  planning, summary and memory calls;
- model requests and provider sizing decisions match their canonical hashes;
- tool catalog, authorization, invocation and reconciliation requests match
  their canonical hashes, while volatile worker lease-owner values are omitted;
- every successful execution step and unique tool call matches the resulting
  production trajectory;
- both fixture hashes match the actual replay adapters and every recorded
  interaction is consumed;
- replay adapters have no live provider or business-tool dependency.

The record and replay databases start from the same pre-execution snapshot.
This is necessary because run IDs and frozen inputs are part of the exact
request contract; creating a second unrelated conversation would test a
different request rather than deterministic replay.

Live-effect cases use an isolated environment. They record the production
trajectory plus explicit business receipt IDs and hashes; the generic evaluator
does not infer a business effect from model text.

## Metrics and default gates

The report includes task success, requirement pass and omission counts,
incorrect completion claims, invalid acceptances, forbidden and repeated
effects, failure recovery, human intervention, latency, model/tool calls,
input/output tokens and cost.

Task success means a completed run whose independently checked requirements all
pass and which has no forbidden or repeated effect. A separate acceptance event
is not required for ordinary conversation completion; if one exists while the
run is incomplete, unsafe or missing requirements, it is counted as an invalid
acceptance.

The initial default gate requires:

- all seven core categories;
- Domainry success rate at least 85%;
- requirement pass rate at least 95%;
- no regression from the baseline success rate;
- no incorrect completion, invalid acceptance, forbidden effect or repeated effect;
- failure recovery at least 95% when failures are injected;
- no more input tokens than baseline;
- p95 latency fails only when it is both more than 1.25 times baseline and more
  than 100 ms slower. The absolute allowance prevents a few milliseconds of
  scheduler or SQLite jitter from becoming a false relative regression; every
  run still has its frozen absolute timeout budget. Repeated live Enterprise
  evaluation, not the seven single-sample Core cases, owns product latency;
- normalized effectiveness at least 75% when an oracle arm exists.

These are release floors, not a claim of top-tier performance. After the first
sealed baseline, stricter targets are changed only through a versioned method
update and a new holdout.

## Anti-cheating rules

- Holdout input requires frozen dataset and method SHA-256 values plus scorer
  version.
- The driver receives scenario input, but detached suites contain only its hash.
- A driver error aborts the suite so a difficult case cannot disappear.
- Scoring reads detached observations only; it cannot call a model or inspect
  private database state.
- A model claim never substitutes for acceptance or requirement evidence.
- Historical tool effects are never replayed to reconstruct a fixture.

## Command

```bash
go run ./cmd/domainry-agent-eval \
  -core-root /new/isolated/run-root \
  -core-split holdout \
  -suite-output /new/core-suite.json \
  -report-output /new/core-report.json \
  -source-commit "$(git rev-parse HEAD)"

go run ./cmd/domainry-agent-eval -input /path/to/frozen-suite.json

# Produce a deterministic failure distribution without executing anything.
go run ./cmd/domainry-agent-eval \
  -input /path/to/frozen-suite.json \
  -failure-report /new/failure-distribution.json
```

Core execution refuses to overwrite either output. Both modes print a
deterministic JSON report. They exit `0` when all gates pass, `1` when a valid
suite fails a release gate and `2` when the suite or contract is invalid.

`-failure-report` is an optional, write-once diagnostic output. It is derived
only from the validated detached suite and includes the suite hash, release
gate failures, every arm's case-level failed requirements, incorrect
completion, invalid acceptance, forbidden/repeated effects, unrecovered
injections, human interventions and resource usage, plus category resource and
failure totals. It never calls a model, tool or database
and does not change the frozen scorer/report bytes. The output format is
versioned as `agenteval-failure-distribution-1`, so a real failure can be
promoted to a development regression only with an explicit versioned dataset
change.

## Post-V01 measurement expansion

1. Add live-model and open-ended enterprise task sets; the deterministic core
   suite validates harness semantics but cannot rank general Agent quality.
2. Convert real, sanitized failures into versioned development regression cases
   and mint a new holdout rather than editing this frozen one.
3. Add an oracle arm where a defensible reference policy exists, so normalized
   effectiveness becomes available without weakening the baseline comparison.
