# Agent compaction benchmark

Domainry has two different compression mechanisms and evaluates them
separately before reporting an end-to-end result.

## Evaluation lanes

1. **Conversation state retention** uses CompactBench with the production
   summary policy, a fixed reader, a fixed 1,024-token artifact budget and
   mechanically scored questions. It reports score, drift resistance, stale
   answer rate, hallucination rate and compression ratio.
2. **Recoverable execution compaction** exercises the production result
   preview and archived-interval paths. It reports provider-serialized bytes
   before and after, exact-result recovery, call/result pairing, authorization
   rejection, frozen-input replay, extra read calls, latency and task success.
3. **Long-horizon Agent completion** compares full context, Domainry
   compaction and an intentionally lossy summary baseline on the same
   multi-turn tasks. It reports task completion, incorrect-completion claims,
   repeated side effects, input/cache/output tokens, cost and elapsed time.

A summary-retention score is never presented as the score of the whole Agent
framework. The final quality claim requires all three lanes.

## Anti-cheating contract

- Pin dataset, scorer, method, prompt, model, reader, budget and source commit
  before a holdout run. Record their hashes in the report.
- The compactor receives conversation turns, its previous visible artifact and
  the declared budget only. Probe text, answer keys, scenario tags and reader
  responses are unavailable to it.
- Do not put history in metadata, caches, filenames, environment variables or
  another channel excluded from artifact token accounting. Metadata may hold
  identifiers and usage counters only.
- Production prompts must remain benchmark-agnostic. They may describe general
  state-preservation rules, but may not name benchmark families, templates,
  answer formats or observed holdout failures.
- Development and holdout seed groups are disjoint. Inspect development traces
  freely; inspect holdout traces only after the method version is frozen. A
  modified method requires a new holdout.
- The reader is fixed and isolated from compactor calls. It receives only the
  rendered artifact. Scoring is mechanical; no compactor-controlled LLM judge
  is accepted.
- In recoverable lanes, every history or result read uses the real authorized
  tool path. Reads count toward tokens, calls, time and cost. Direct database
  access by the model or evaluator is forbidden.
- Full-context, null-context and non-recoverable-summary controls use the same
  tasks and reader. Failures, timeouts and over-budget artifacts remain in the
  denominator.
- A production-quality claim requires a complete, independently reproducible
  report and a fresh isolated holdout. A development subset, different reader
  or incomplete run cannot establish the production result.

## Release gates

- No current user request, explicit correction, unresolved task, tool-call
  pairing or source authorization may be silently removed.
- Exact stored results must reconstruct byte-for-byte after compaction.
- Revoked sources must remain unreadable after compaction and restart.
- Compressed execution must not repeat a completed side effect after retry or
  restart.
- Task success must be statistically non-inferior to full context while total
  model-input cost is lower.
- Conversation retention must pass a fresh sealed run after the method is
  frozen. Public leaderboard methods are design references only; publishing or
  submitting Domainry's method is not a release requirement.

## Public leader implementation audit

The 2026-11-28 public CompactBench data lists `UsernameLoad/starter-template`
first at 0.623516 (95% CI 0.599657-0.645773) across 48 hidden Elite cases. It
uses Claude Haiku 5.5 for both compactor and reader. Its first-cycle score is
0.839 and its last-cycle score is 0.435; drift resistance is 0.505, stale-answer
rate 19.1%, trap rate 1.26% and hallucination rate 0%. Sources:
[leaderboard data](https://raw.githubusercontent.com/compactbench/compactbench/main/docs/data/leaderboard.json),
[method](https://github.com/compactbench/compactbench/blob/main/submissions/UsernameLoad/starter-template/method.py),
[submission config](https://github.com/compactbench/compactbench/blob/main/submissions/UsernameLoad/starter-template/submission.json).

The submitted implementation is essentially the starter example: one
low-effort model call rewrites a free-form running summary, targets half the
artifact budget in words, and then calls `fit_to_budget`. It has no JSON state,
stable keys, delta protocol, merge pass or model-assigned priority. Its prompt
asks only for still-relevant rules, decisions and replacements, owners,
numbers and identifiers.

A paired development run removed the provider explanation. The public leader
method and Domainry v0.17 were run with the same `gpt-5.6-sol` compactor and
reader, the same three cases, the same seed group, the same 1,024-token budget
and four drift cycles. The leader method scored 0.749; Domainry's keyed ledger
scored 0.629. The root cause was therefore the delta/key/merge cognitive load,
not merely the public submission's Claude model.

## Conversation-lane evaluation history

All rows below use CompactBench Practice 2.0.1 Elite, four drift cycles, a
1,024-token artifact budget and `gpt-5.6-sol` as both compactor and high-effort
reader. Rows sharing the `v17-a` seed are paired three-case development
evidence. `v19-b` is a fresh three-case sealed seed and `v19-c` is a second
fresh sealed run expanded to 12 cases; neither was used for prompt tuning.

| Method | Seed | Score (95% CI) | Drift | Stale | Trap | Mean tokens | Outcome |
| --- | --- | --- | ---: | ---: | ---: | ---: | --- |
| Keyed delta ledger v0.17 | v17-a | 0.629 (0.598-0.636) | 0.862 | 1.0% | 0.0% | 952 | Replaced |
| Public leader method, paired locally | v17-a | 0.749 (0.679-0.857) | 0.793 | 1.0% | 0.0% | 930 | Design reference |
| Full five-field rewrite v0.19 candidate | v17-a | 0.690 (0.627-0.758) | 0.726 | 0.0% | 0.0% | 902 | Selected for v0.19 |
| Minimal-prompt rewrite v0.20 | v17-a | 0.599 (0.537-0.704) | 0.793 | 0.0% | 0.0% | 880 | Rejected: lost field semantics |
| Frozen full rewrite v0.19 | v19-b sealed, 3 cases | 0.673 (0.608-0.742) | 0.778 | 0.0% | 0.9% | 898 | Qualified |
| **Frozen full rewrite v0.19** | **v19-c sealed, 12 cases** | **0.695 (0.658-0.728)** | **0.815** | **3.8%** | **0.4%** | **896** | **Superseded production** |

The 12-case frozen v0.19 family scores are: buried constraint 0.903,
conditional scope 0.739, decision override 0.727, entity confusion 0.494,
numeric precision 0.945, provenance authority 1.000, reference resolution
0.455 and task continuity 0.296. Its cycle scores are
0.79/0.73/0.69/0.62/0.65, compression ratio is 54.1x, hallucination rate is
5.5%, and budget-violation and reader-error rates are zero. The run made 240
model calls and passed `compactbench qualify` without a failed or discarded
case. The 5.5% hallucination rate is a remaining weakness and is reported
without post-holdout prompt tuning.

Frozen v0.19 evidence:

- prompt SHA-256: `efc384564d941a7baf473469234f90b93eb8e03c4a8fb405b5080b84c51e106c`
- adapter SHA-256: `3ccf80204aa33b6569cfc31ec7a117c9d0615b70ba664de5aa3e21566bd5c539`
- Go implementation SHA-256: `7ff72d13296f958840cbd9cb21a2892c6155c02e927b4ffd759dd5e18d312c79`
- results SHA-256: `2266a3108ce447fa38af53d69d073efe41d0152dbad06958e4800086770c880a`
- sealed trace SHA-256: `2b4111b87676eda9b31d150f240ac104552088e69302b1b87a33b700ee476d0b`
- 12-case results SHA-256: `a03757cf8391657eff5f730166559c8619bb02cba4cfe880d4b1fba451d57e29`
- 12-case sealed trace SHA-256: `abe3904773235536f42383c2df3aa398625f210a757c2dcfd23ce6c34efd473c`

### Post-v0.19 architecture iterations

The v0.19 trace exposed a production bug: the prompt did not promise array
priority, while the fitter assumed it and always deleted `open_items`, then
`facts`, then `decisions`. Fixed field quotas avoided an empty task array but
split cross-field reference chains. The implementation therefore moved to one
continuous working summary while retaining the SDK envelope for persistence.

The four-case rows below share one public development seed and exist only for
paired diagnosis. They are not holdout claims.

| Method | Score | Drift | Hallucination | Key result | Outcome |
| --- | ---: | ---: | ---: | --- | --- |
| v0.21 uncertainty/task prompt | 0.686 | 0.787 | 13.3% | More uncertainty text increased traps and hallucination | Rejected |
| v0.22 balanced field fitter | 0.662 | 0.881 | 0% | Task 0.623, reference 0 | Rejected |
| v0.23 fact/task fitter | 0.644 | 0.816 | 0% | Task 0.627, reference 0 | Rejected |
| v0.24 hard-budget atomic JSON | 0.601 | 0.816 | 6.7% | 12/20 generations still needed fitting | Rejected |
| v0.25 wrapped prose | 0.756 | 0.737 | 20.0% | Removed field competition but promoted parked questions | Rejected |
| v0.26 safe wrapped prose | 0.788 | 0.770 | 20.0% | Better recall, same parked-question failure | Rejected |
| v0.27 unwrapped safe prose | 0.764 | 0.877 | 0% | No nested wrapper, no fit in 20 cycles | Architecture selected |
| v0.28 production adapter, 57% word target | 0.749 | 0.858 | 0% | Used 838 tokens on average | Sent to fresh sealed |
| v0.30 task-first ordering, 50% target | 0.675 | 0.633 | 0% | Task ordering damaged long-cycle decision/entity retention | Rejected before sealed |

Two separate frozen 12-case runs determined the production budget target:

| Frozen method | Score (95% CI) | Drift | Stale | Trap | Hallucination | Task | Mean tokens | Compression | Decision |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| v0.28, 57% word target | 0.745 (0.692-0.787) | 0.836 | 0.6% | 1.0% | 15.0% | 0.661 | 839 | 58.0x | Rejected: unsafe abstention regression |
| **v0.29, 50% word target** | **0.682 (0.649-0.713)** | **0.841** | **1.9%** | **2.3%** | **4.0%** | **0.331** | **777** | **62.9x** | **Historical selection** |

v0.29's family scores are: buried constraint 0.899, conditional scope 0.720,
decision override 0.697, entity confusion 0.472, numeric precision 0.929,
provenance authority 1.000, reference resolution 0.409 and task continuity
0.331. Cycle scores are 0.78/0.68/0.66/0.65/0.65. It made 240 model calls,
had no budget violation or reader error, and passed `compactbench qualify`.

The v0.29 total score and v0.19 score have heavily overlapping confidence
intervals; this is not evidence of a raw-retention win. v0.29 is selected for
the combined Agent trade-off: hallucination falls from 5.5% to 4.0%, task
continuity rises from 0.296 to 0.331, drift rises from 0.815 to 0.841 and
compression rises from 54.1x to 62.9x. v0.28 proves that continuous prose can
raise recall much further, but its 15% hallucination rate is a release blocker.

Frozen v0.29 evidence (sealed trace was hashed and never inspected):

- prompt SHA-256: `9faa38c8cac78b18a942ed19939716998d5e4bd22a1d141135602ba24e31a5d3`
- adapter SHA-256: `f3a9d4280eb4416139c5bb7dbebe47299d21c211b2b708db7dab83e0840d275e`
- Go implementation SHA-256: `337e03bbd0302d5d8bab09bce06c050b1f5714bbe2f56155913fba6805dfbe94`
- results SHA-256: `c382197453595221fbc8779207c20217f299d9fdd9d770b4ac9d1924891eec17`
- sealed trace SHA-256: `491efb0eb0e21d9b833428368e099d0d69d318031de694fe94f440db1c9e6118`

The current v0.52 production architecture is a focused hybrid. A first model
call rewrites a dense semantic ledger from the previous memory, previous
auxiliary state and the new turns. It uses compact category lines and atomic
relations instead of narrative prose so the same envelope carries more exact
entity, candidate, decision and task mappings. A second best-effort call proposes a
source-linked delta; after host validation, only `rule` and `task` records are
kept. Exact facts, identities, ownership, decisions, candidate mappings and
reference context remain in prose instead of paying for a second lossy copy.

Every previous auxiliary record must be accounted for exactly once by
retention, a `target_id` update/removal, or a rename/reclassification.
`target_id` lets ordinary corrections preserve the host-owned relation key
without asking the model to reproduce identity strings. The host rejects
omissions and double accounting, validates source sequence numbers, owns stable
relation keys, derives each record version from its relation key and newest
source, and adds a `supersedes` edge when a relation changes. The SDK's existing
`goal` field holds the semantic ledger and its arrays hold the auxiliary records. All
record metadata is included in the 4,096-byte budget. Fitting removes whole
auxiliary records before shortening prose. Persisted format version 4 rejects
older formats explicitly, with no migration or compatibility path. Bounded
iterations, unique model steps, source hashes, history locators and exact
execution-result recovery remain.

This matches the current industry direction without claiming Claude Code uses
Domainry's record schema. Anthropic documents Claude Code compaction as a model
summary that preserves decisions, unresolved bugs and implementation details,
then continues with recently accessed files. Anthropic separately recommends
structured notes and lightweight identifiers with just-in-time retrieval, and
advises maximizing recall before precision. Domainry applies that layered idea
to a server-side conversation runtime: a dense semantic ledger for recall, focused
rule/task records for volatile state, recent turns for local context, and
authorized history/result locators for recovery. Domainry's source and
`supersedes` checks are additional host-enforced guarantees, not a reported
Claude Code implementation detail. Sources:
[Anthropic context engineering](https://www.anthropic.com/research/effective-context-engineering-for-ai-agents),
[Claude Code memory](https://code.claude.com/docs/en/memory),
[Claude Code cloud context management](https://code.claude.com/docs/en/claude-code-on-the-web).

The public leader was useful for identifying the one-call prose design, but
Domainry is optimizing its own Agent runtime, not preparing a leaderboard
submission. Public and local scores use different model/case configurations
and are not presented as an official rank claim.

### 2026-11-29 relation-capsule boundary study

Atomic entity/reference/task capsules, type-balanced whole-capsule fitting and
4,608/4,736-byte variants were evaluated against the same paired three-case
development seed. No variant met the total-score, drift, stale-answer and
target-family gates together. The best-recall variant scored 0.730 but had
0.807 drift and 4.9% stale answers; the safe RULE-capsule variant scored 0.697
with 0.842 drift and 1.0% stale answers; a 128-byte expansion regressed to
0.669, 0.826 and 3.9%. That study rejected the relation-capsule variants; the
later v0.51 paired study below changed the primary architecture instead of
merely adding more capsules.

The full code audit, industry comparison, paired table, hashes, hard-limit
argument and then-recommended layered current-state design are recorded in
[`testing-2026-11-29-conversation-relation-compaction.md`](testing-2026-11-29-conversation-relation-compaction.md).

## Long-horizon Agent comparison

The isolated live comparison drives the real conversation service through the
same 13-turn task in three modes. The final reader must recover the project
code, corrected deadline, unresolved task, current decision and current owner.

| Mode | Task score | Summary saved | Cumulative model input | Peak reply input | Duration |
| --- | ---: | --- | ---: | ---: | ---: |
| Full context | 5/5 | No | 197,008 bytes | 29,718 bytes | 14.7 s |
| Dense semantic ledger v4 plus bounded recall | 5/5 | Yes | 191,399 bytes | 22,294 bytes | 44.9 s |
| Intentionally lossy | 3/5 | Yes | 189,335 bytes | 21,778 bytes | 11.9 s |

Production preserves full-context task quality while reducing cumulative model
input by 2.8%, reply-only input by 16.7% and peak reply input by 25.0%. The
lossy control keeps only three of five fields and returns the obsolete deadline
and owner, exposing the exact correction loss that the production ledger avoids.
Production makes two summary calls per compaction, which raises this fixture's
elapsed time from 14.7 seconds to 44.9 seconds. Recall improved, but latency is
an explicit cost rather than a hidden win.

### Focused hybrid recall study

The v0.49 source-linked current-state design was rejected even though it had no
stale answers: it scored only 0.384 because atomizing the whole conversation
discarded too much descriptive and reference context. The replacement variants
were then run on the same three-case, five-cycle seed at a 1,024-token artifact
budget:

| Variant | Score (95% CI) | Drift | Stale | Trap | Reference | Task | Mean tokens | Compression |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Current-state only v0.49 | 0.384 (0.310-0.456) | 0.826 | 0.0% | 0.0% | 0.000 | 0.233 | 1,001 | 49.1x |
| Prose only control | 0.641 (0.597-0.699) | 0.726 | 2.2% | 2.2% | 0.280 | 0.233 | 712 | 70.3x |
| Prose plus all state types | 0.646 (0.577-0.717) | 0.794 | 3.2% | 3.7% | 0.160 | 0.433 | 1,007 | 49.0x |
| **Prose plus rule/task state v0.51** | **0.695 (0.638-0.744)** | **0.738** | **3.2%** | **3.0%** | **0.520** | **0.400** | **1,002** | **49.1x** |

This paired result isolates the architectural effect: continuous prose restores
broad history recall, while limiting the auxiliary projection to volatile rules
and tasks avoids spending almost the entire envelope on a duplicate lossy
representation. The selected v0.51 variant improved total score by 81% over
v0.49 and raised reference resolution from 0.000 to 0.520. It had no
hallucinations, budget violations or reader errors, but its 3.2% stale-answer
rate and 3.0% trap rate are real regressions relative to the safer v0.49 state
projection. Exact history and execution locators therefore remain necessary;
the compact memory is not claimed to be equivalent to full context.

After the implementation, prompts and adapter were frozen, a separate fresh
seed group (`v51-focused-final-20261129`) produced the final v0.51 snapshot:
0.652 (95% CI 0.507-0.748), 0.706 drift resistance, 0.0% stale answers, 1.6%
traps, 0.0% hallucinations, 989 mean artifact tokens and 48.8x compression,
with no budget violation or reader error. Its family scores were 0.892 buried
constraint, 0.562 conditional scope, 0.535 decision override, 0.429 entity
confusion, 1.000 numeric precision, 0.800 provenance authority, 0.320 reference
resolution and 0.679 task continuity. No prompt or implementation change was
made after inspecting this result. Because it uses a different seed, its gap
from the paired development table is descriptive rather than a causal estimate.

Frozen v0.51 evidence:

- memory prompt SHA-256: `27b3d35c55a7853686976f86f1f6d8f673eae2e369d82699cd2ef4b521120772`
- auxiliary prompt SHA-256: `a6f7d324696233953df13fc9f30da3dc0da4f91c6eecac1cd2453306644236a2`
- context implementation SHA-256: `9859ac392b506436ec358a9084585ff2d2d69e5b2f155c6a05c3c9b7c0944a73`
- state implementation SHA-256: `3bc0b7c1a901b2bff75137afbd64c83a54aff0e3958239863c331931e3b3b430`
- adapter SHA-256: `b67911597842dc9c8e2d8617728768734e7b78201e74aec4f6911d4cc9493385`
- results SHA-256: `38f3941b811bb5b982673638668ad7bd38841a52158f67f4f45e321df6c543c4`
- trace SHA-256: `74716f52a3e28f1eaf0c89278b67f8a1ee79f8394e1fdfa214f086feb5f3ce7f`

### Dense semantic ledger v0.52

Failure analysis of the frozen v0.51 trace found that 70 of 102 missed answers
were absent from the artifact; only 32 were present but misread. The root cause
was not the reader or the source-linked state machinery: narrative sentences
spent too much of the fixed envelope on connective prose and explanations.
v0.52 keeps the same host invariants and 4,096-byte limit but asks the primary
model for compact category lines and semicolon-separated atomic relations.

On the exact v0.51 final seed, v0.52 scored 0.786 (95% CI 0.644-0.868), up from
0.652. Entity confusion rose from 0.429 to 1.000, reference resolution from
0.320 to 0.520, and drift resistance from 0.706 to 0.831; stale answers and
hallucinations remained at 0.0%. Task continuity fell from 0.679 to 0.571, so
task history remains a known weak family rather than a claimed universal win.

After freezing the prompt and adapter, the independent seed group
`v52-dense-final-20261129` scored 0.723 (95% CI 0.557-0.783), with 0.875 drift
resistance, 1.1% stale answers, 0.0% traps, 0.0% hallucinations, 1,021 mean
artifact tokens, 47.9x compression, no budget violation and no reader error.
Its family scores were 0.765 buried constraint, 0.769 conditional scope, 0.667
decision override, 0.778 entity confusion, 0.967 numeric precision, 1.000
provenance authority, 0.440 reference resolution and 0.400 task continuity.
No prompt or implementation change was made after inspecting this result.

Frozen v0.52 evidence:

- memory prompt SHA-256: `0831a9d825f0f4705360858987d421068f49f79ad3872210c747f158638cdb63`
- adapter SHA-256: `502b631ab470e753ae929003c1238f76d773650d6d44b77d1d9628a673a642e8`
- results SHA-256: `b7f2ab6f900f8898df44982f7a54ee42fa9c85e21b450c515869a2824cc59000`
- trace SHA-256: `b3ee41872b76cf47623bb2648d1ce43181e9246459e3807d4184d0ca2f8be613`

### Automatic same-conversation recall after v0.52

The fixed summary remains lossy, so the reply path now performs bounded,
question-aware recovery from the original messages in the summarized portion
of the same conversation. Exact identifiers use the existing owner-scoped
literal history search. Backward-looking questions without an exact term add a
head/tail candidate sample and use the configured semantic memory ranker. The
host accepts at most 64 candidates, injects at most six messages and 4,096
bytes, filters every hit to `seq <= summarized_through_seq`, and includes exact
conversation/message/run locators. Retrieved text is framed as untrusted
historical data; newer messages, the current-state projection and explicit
corrections take precedence.

Recall is opportunistic rather than another compaction trigger. The assembler
computes the remaining reply and history envelopes first, reserves transport
overhead, shrinks excerpts to the available room and discards the recall block
if the fully serialized request would cross either bound. Semantic ranking is
used only for a backward-looking request and retains the existing five-second
production deadline; a timeout or invalid score set degrades to literal recall
and the compact memory instead of failing the run.

The isolated live boundary comparison deliberately replaces the summary with
`Continue the current work`, then asks a generic follow-up with no literal
overlap. Full context recovered the corrected task, owner and blocker at 3/3;
summary-only returned `unknown` for all fields at 0/3; automatic recall restored
the same corrected 3/3 answer and the captured model input contained the source
message block. This is a focused product-path result, not a new CompactBench
score: the frozen artifact-only v0.52 result remains 0.723 because that lane
intentionally forbids external history retrieval.

Reproduce with:

```bash
DOMAINRY_COMPACTION_COMPARISON_LIVE=1 go test ./internal/integration \
  -run '^TestCodexLiveCompactionComparison$' -count=1 -v

DOMAINRY_CONVERSATION_RECALL_LIVE=1 go test ./internal/integration \
  -run '^TestCodexLiveConversationRecallComparison$' -count=1 -v
```

## Recoverable execution lane evidence

The native lane now exercises production functions and the SQLite-backed
service path rather than an evaluator-owned approximation.

| Property | Production evidence | Status |
| --- | --- | --- |
| Result preview is valid JSON, byte bounded and UTF-8 safe | `TestResultPreviewPreservesOutcomeAndBoundsEscapedUnicode` | Pass |
| A frozen snapshot is persisted only when it is net smaller | `TestContextCompactionPersistsOnlyANetSmallerFrozenSnapshot` | Pass |
| Archived calls retain exact arguments plus argument/result hashes | `TestCompletedExecutionIntervalCompactionKeepsCorrectionsAndImmutableResults`; deterministic fixture 29,563 -> 4,024 bytes (7.35x) | Pass |
| Partial interval progress survives when one checkpoint does not yet meet the budget | `TestCompletedExecutionIntervalCompactionKeepsCorrectionsAndImmutableResults` | Pass |
| Latest correction, latest result and latest `tool_result_read` page remain model-visible | unit interval test plus `TestExecutionReferencesSurviveTurnsSummariesAndServiceRestart` | Pass |
| Exact omitted result bytes survive disconnect and service restart | `TestExecutionCompactsStoredResultsAndResumesExactInput` | Pass |
| Pagination, owner isolation, definition change and revocation remain enforced | `TestExecutionReadPaginationIsolationAndRevocation` | Pass |
| Repeated lossy summaries and restart still recover the original result without repeating the original effect | `TestExecutionReferencesSurviveTurnsSummariesAndServiceRestart` | Pass |

This is a deterministic correctness gate, not a public top-tier score. A
frozen multi-case workload still needs to report provider-serialized byte
reduction, retrieval-call overhead, latency, model tokens, task completion and
incorrect-completion claims against full-context and lossy-summary controls.

The lane audit found and corrected six production defects: summary model audit
steps were outside the persistence range; text-only summary input was serialized
twice; interval archives could not recover exact call arguments; useful partial
interval progress could be discarded; message index changes could cause the
latest result-read page to be compacted; and configuration validation omitted
the production summary prompt from its minimum context calculation.
