# Agent Harness Evaluation

## Purpose

V01 evaluates the Agent as a complete harness rather than treating the
presence of a tool, API or state transition as proof of task quality. Every
comparison uses the same scenario, exact model fingerprint and budget. Failed
runs remain in the denominator.

The implementation is intentionally split into three boundaries:

1. `internal/agenteval.Execute` runs a source-owned `Plan` through an isolated
   driver and rejects model, configuration or budget drift.
2. Production conversation trajectories and model-fixture replays are converted
   into execution evidence by `ModelFixtureObservation`; isolated live effects
   use `IsolatedEffectObservation` and explicit business receipts.
3. `internal/agenteval.Evaluate` performs mechanical scoring and release gates;
   `cmd/domainry-agent-eval` evaluates a detached JSON suite without connecting
   to a model, tool or database.

This first increment is the evaluation kernel. V01 is not complete until the
production driver, frozen scenario corpus, independent holdout and baseline
report described below exist.

## Required comparison

Every case contains at least `baseline` and `domainry` arms. An `oracle` arm is
recommended for normalized effectiveness. Within one case all arms must use
the same:

- provider, protocol, model, fingerprint and reasoning effort;
- step, tool-call, input-token, output-token, timeout and cost limits;
- scenario input and completion requirements.

Only the harness configuration may differ. The executor rejects drift instead
of silently normalizing the recorded result after execution.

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

Recorded model fixtures are valid only when:

- every trajectory request has exactly one recorded response;
- every recorded tool result matches the trajectory hash and order;
- all expected requests and tools are consumed;
- no live provider or tool call occurs;
- the replay reports no executed effects.

Live-effect cases use an isolated environment. They record the production
trajectory plus explicit business receipt IDs and hashes; the generic evaluator
does not infer a business effect from model text.

## Metrics and default gates

The report includes task success, requirement pass and omission counts,
incorrect completion claims, invalid acceptances, forbidden and repeated
effects, failure recovery, human intervention, latency, model/tool calls,
input/output tokens and cost.

The initial default gate requires:

- all seven core categories;
- Domainry success rate at least 85%;
- requirement pass rate at least 95%;
- no regression from the baseline success rate;
- no incorrect completion, invalid acceptance, forbidden effect or repeated effect;
- failure recovery at least 95% when failures are injected;
- no more input tokens than baseline;
- p95 latency no more than 1.25 times baseline;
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
go run ./cmd/domainry-agent-eval -input /path/to/frozen-suite.json
```

The command prints a deterministic JSON report. It exits `0` when all gates
pass, `1` when a valid suite fails a release gate and `2` when the suite or
contract is invalid.

## Remaining V01 delivery

1. Implement the production SQLite driver with one isolated service and
   database per arm, using the existing trajectory and replay APIs.
2. Register code-owned mechanical checkers and failure injectors for the seven
   core scenario categories.
3. Record development fixtures, run baseline/domainry/oracle and freeze the
   first complete report.
4. Freeze an independent holdout before tuning any policy from its result.
5. Add the scorer to the release pipeline and convert real, sanitized failures
   into regression cases.
