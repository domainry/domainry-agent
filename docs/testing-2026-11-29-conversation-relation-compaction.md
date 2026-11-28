# Conversation relation compaction boundary study (2026-11-29)

## Outcome

Do not replace production v0.29 with the tested atomic-capsule variants. The
best recall candidate retained obsolete rules, while the safe candidate missed
the total-score gate and was not stable when given another 128 bytes. No
candidate met all release gates, so no sealed run was started and production
code remains unchanged.

This is a hard limit of the tested architecture, not evidence that relation
preservation is impossible. A single fixed-size lossy summary cannot also be
the authoritative store for an unbounded, changing set of entities, references,
rules and tasks. The next design must separate orientation prose from exact,
retrievable current state.

## Current code facts

The conclusion follows the current implementation, not an assumed design:

- `internal/application/conversation_service.go` defaults `SummaryBytes` to
  4,096 bytes.
- `internal/application/conversation_context.go` sends the previous summary
  plus complete new turns to one summary model call. The saved summary is then
  added alongside unsummarized recent turns.
- The persisted v2 summary stores continuous prose in the SDK `goal` field.
  If the JSON envelope is too large, the host keeps a UTF-8-safe word/rune
  prefix. That bound can split or discard a relation at the tail.
- Tool-capable conversations already receive a stored-history locator. Exact
  execution results use authorized result references and can be recovered
  after compaction. Those layers are not lossy-summary fields.
- The 13-turn live comparison for v0.29 records 174,215 cumulative model-input
  bytes and a 21,182-byte peak reply input, versus 197,008 and 29,718 bytes for
  full context.

The root problem is therefore narrow: ordinary conversational state has only
one lossy authority after old turns leave the active window. Exact tool results
and original history already have recovery paths.

## Industry comparison

The investigated implementations use layers rather than one universal entity
record:

- Anthropic describes Claude Code compaction as a model-generated summary of
  critical decisions, bugs and implementation details, followed by a small
  recent working set. It also recommends structured notes and just-in-time
  retrieval instead of keeping every detail active. See
  [Effective context engineering for AI agents](https://www.anthropic.com/research/effective-context-engineering-for-ai-agents).
- Claude's API documentation prefers server-side compaction, can clear old tool
  results while the client retains full history, and gives client-side
  compaction a handoff structure such as task overview, current state,
  discoveries, next steps and context to preserve. See
  [Context editing](https://platform.claude.com/docs/en/build-with-claude/context-editing).
- Codex carries opaque server compaction items with retained recent items and
  current configuration; its local fallback asks for a handoff summary rather
  than an exhaustive database of facts. See
  [Unrolling the Codex agent loop](https://openai.com/index/unrolling-the-codex-agent-loop/),
  [`compact.rs`](https://github.com/openai/codex/blob/main/codex-rs/core/src/compact.rs)
  and the
  [fallback prompt](https://github.com/openai/codex/blob/main/codex-rs/prompts/templates/compact/prompt.md).

So the industry answer is “yes” for summary plus recent context plus retrieval,
but “no” for treating a fixed summary as the only authoritative state store.
Domainry already has most of the layered skeleton; the missing layer is a
source-linked current-state projection for ordinary conversation facts.

## Development method and gates

All scored rows used CompactBench Practice 2.0.1 Elite, three cases, four drift
cycles, a 1,024-token artifact budget, seed group `v31-industry-dev-a`, and
`gpt-5.6-sol` for both the compactor and the high-effort reader. Controls were
enabled. The same local OpenAI-compatible proxy invoked `codex exec`; these are
paired development results, not official ranked runs.

The predeclared candidate gates were:

- total score at least 0.70;
- drift resistance at least 0.84;
- stale-answer rate below 2%;
- entity confusion, reference resolution and task continuity no worse than the
  paired v0.29 baseline;
- no budget violation or reader error.

Development traces were inspected. A sealed seed would be used only after a
method passed every gate; because none did, there is no sealed result to claim.

## Paired results

| Method | Change | Score | Drift | Stale | Trap | Hallucination | Entity | Reference | Task | Outcome |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| v0.29 paired | Production prose, 4,096 B, 50% word target | 0.665 | 0.932 | 2.9% | 3.6% | 10.0% | 0.489 | 0.200 | 0.533 | Baseline |
| dev1 | Atomic lines, 4,096 B | 0.673 | 0.882 | 1.0% | 0.0% | 0.0% | 0.378 | 0.500 | 0.233 | Tasks grouped/dropped |
| dev2 | One subject per line, 57% target | 0.673 | 0.840 | 2.9% | 0.0% | 0.0% | 0.511 | 0.300 | 0.200 | Tail tasks still dropped |
| dev4 | STATE/RELATION/TASK balanced whole-line fit | 0.641 | 0.917 | 0.0% | 2.7% | 0.0% | 0.711 | 0.467 | 0.233 | Tasks misclassified as state |
| dev5 | Explicit nonterminal TASK | 0.612 | 0.882 | 1.0% | 3.6% | 0.0% | 0.689 | 0.300 | 0.533 | Ordinary state displaced |
| dev6 | Separate DECISION and ENTITY | 0.677 | 0.886 | 3.9% | 0.9% | 0.0% | 0.578 | 0.300 | 0.533 | Replacement safety failed |
| dev7 | Separate CANDIDATE | 0.669 | 0.772 | 2.9% | 2.7% | 0.0% | 0.667 | 0.367 | 0.533 | Drift failed |
| dev8 | dev7 with 4,608 B | 0.730 | 0.807 | 4.9% | 0.0% | 0.0% | 0.689 | 0.500 | 0.533 | Recall passed; safety failed |
| dev9 | Separate current RULE, 4,608 B | 0.697 | 0.842 | 1.0% | 1.8% | 0.0% | 0.511 | 0.533 | 0.533 | Safe; score missed by 0.003 |
| dev10 | Same design, 4,736 B | 0.669 | 0.826 | 3.9% | 3.6% | 0.0% | 0.600 | 0.500 | 0.700 | Unstable and unsafe |

dev3 was a raw-output diagnostic, not a scored method. It showed that changing
only the requested word target did not reduce a roughly 4.5 KiB model output;
the host still deleted the tail. It is intentionally absent from the table.

The key comparison is dev8 versus dev9. Extra capacity recovered all three
target relation families, but old constraints survived long enough to be
selected as current. A dedicated RULE capsule restored safety, yet redistributed
space away from other state and missed the total gate. dev10 changed only the
byte limit by 128 bytes and regressed, so dev9's boundary result is not stable
enough to freeze.

The 4,736-byte test was the maximum justified capacity experiment. Relative to
4,096 bytes, a conservative 13-request bound adds `640 * 13 = 8,320` bytes,
which is 4.78% of the measured 174,215 cumulative input; the peak bound is
3.02%. The next 128-byte capacity step would violate the under-5%
memory-growth gate.

## Evidence hashes

The files were generated under `/tmp` during the development run. Hashes make
the exact outputs identifiable; the aggregate values above are the durable
repository record.

| Method | Results SHA-256 | Trace SHA-256 |
| --- | --- | --- |
| v0.29 paired | `e70378c27477882efc59e0ede419e0d54cae090fea96a20b1c1a34f4de85e4ea` | `b5a84148ee629c4e5592b45ae4a4dc7cec632239277cad41814271260451f264` |
| dev1 | `993684dc04cf3f96559e4ef097a1a411bd54e707cb76116d56b82207cc0f35f2` | `94a16ee43a52a5f93d96ae475238c2bd0b4f476611d04bd24159fdb11da56e39` |
| dev2 | `d26bed43761926d10ef7bee657687a29efdab22ca2f923ed7628ba9e0881c51a` | `acbded44e69b6ecb3f7eca1a489b437e8f52f52b6b52ca8fbcb975c3dba1ef7c` |
| dev4 | `8ac4c300d43f693da1131a2fabd63f1607966d64cf627f552bd5114ad6e7b57c` | `9dc1c55cc09783f43d4aae8b19f1c0df851a49f48aa9f991eb0adcddf60b28eb` |
| dev5 | `c4b06ed8908ba1cddaa3a879f21f85edf57b4b91bfe2b5cdc378e968995527cc` | `d42876a905f1ff2979178daf17533d439d848d30fedd89165ef51fb1d47aaba6` |
| dev6 | `3557abcf31c3d945aa8282d34932806a48752c0fc3146846fec7cebc609bf787` | `0f4ec8ef9231c7966c74d3a221ffb9afbf47c7213dbb2005d0435c3120dab446` |
| dev7 | `6cecd46f4b60a246661582f1e71f57ee2f7fe27da58827628e8931620a532b54` | `619f3cd34a38a84bab22ed6f7b972fb90d27b8c6be7075bf51be605e83970c36` |
| dev8 | `b74d4586462ded9f1ad0c519fa931b8f0b90307a89ac051f6083ac795f05baf2` | `50330ef146d415e2df04ab28145ddad36fbef5de1bd4937cc48dcc16c7ce3924` |
| dev9 | `2621fc45e192984b80f40c42eeb73b871dad02c22e9e2d66f310772ffd1d9569` | `d4f904b12fdddeed84ec27afe775eef229225e37cb8c9308b052998bd511ac76` |
| dev10 | `6542600d47d6e278f8826cefc888708ed9e7aa0c3faeb7f3d3569cbade44e571` | `b8cf9c4ce0d630e5e9391710e957790008e42d8e0eede8213ab860c1f29045f9` |

## Root cause

1. Atomicity costs bytes. Keeping task, owner, status and blocker together is
   safer than truncating them independently, but a whole-capsule fitter must
   drop the entire relation when space runs out.
2. Importance is contextual. A generic fitter cannot know whether the last
   task, an ownership transfer, a candidate-price mapping or a lifted rule will
   be needed next. Static type balancing merely moves the loss between
   families.
3. Corrections require negative information. Omitting a lifted rule is
   indistinguishable from forgetting it, while retaining the old rule near its
   negation increases stale-answer risk. Free prose has no deterministic
   current-state semantics.
4. A model rewrite is stochastic. The dev9/dev10 swing under the same cases and
   policy family shows that a near-threshold three-case score is not a stable
   release signal.
5. The capacity is mathematically bounded but the conversation state is not.
   No prompt can guarantee lossless retention of an unbounded number of exact
   relations inside a fixed 4–4.7 KiB artifact.

## Recommended architecture

Keep v0.29 until the following layered design is implemented and independently
benchmarked:

1. Keep recent complete turns exactly as today.
2. Keep continuous prose only as an orientation/handoff summary. It must not be
   the authority for exact mutable state.
3. Add a source-linked current-state projection for `entity`, `ownership`,
   `decision`, `candidate_selection`, `rule` and `task` relations. Each record
   needs a stable relation identity, complete current payload, source turn IDs,
   validity/scope and an explicit `supersedes` link. A correction replaces one
   complete current record; it is not merged by array position or prose order.
4. Let the model propose typed updates, but make the host validate schema,
   source existence, scope and replacement invariants before materializing the
   current projection. Preserve the source turns through the existing history
   locator rather than hiding history in benchmark-exempt metadata.
5. Assemble prompts just in time from recent turns, orientation prose, relevant
   current-state records and exact history/result locators. Retrieval calls must
   count toward context, latency and cost.
6. Hard-switch the persisted format when this ships. The product is not live,
   so do not add v2 compatibility or migration code.
7. Re-run the same public development gates, then freeze the method and use a
   fresh 12-case sealed seed. Do not inspect sealed traces unless the method is
   abandoned.

This design matches the useful part of Claude Code and Codex: a compact handoff
for orientation, a recent working set, and exact evidence available on demand.
It avoids asking one lossy string to be both a narrative and a database.
