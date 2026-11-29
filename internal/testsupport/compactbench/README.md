# Domainry conversation compaction evaluation

This adapter evaluates only the lossy conversation-summary policy. It does not
stand in for Domainry's recoverable tool-result and execution-interval
compaction, which require the native Agent benchmark described in
`docs/agent-compaction-benchmark.md`.

The v0.52 adapter reads both prompts embedded by the production Go package:
`internal/application/prompts/conversation_memory.txt` and
`internal/application/prompts/conversation_summary.txt`. It enforces both the
benchmark's 1,024-token artifact budget and production's 4,096-byte summary
limit. The first model call rewrites a dense semantic ledger for historical
recall, using compact category lines and atomic relations instead of narrative
prose. A second best-effort call emits a source-backed delta, after which the
host retains only `rule` and `task` records as an auxiliary stale-state guard.

Every previous auxiliary record must be accounted for exactly once by
retention, update or removal; omissions and double accounting invalidate the
auxiliary result instead of silently carrying stale state forward. Ordinary
corrections use `target_id`, so the host preserves the old relation key and
creates the `supersedes` edge even when the model phrases the readable subject
or relation differently. `replaces_id` is reserved for true renames or
reclassification. The host owns stable relation keys, derives version IDs from
relation identity and the newest source sequence, validates every cited source,
and links changed records through `supersedes`.

The rendered artifact contains the semantic ledger, every auxiliary record and
all of its metadata; there is no hidden copy of earlier turns. The ledger is the
primary recall layer, so fitting removes complete auxiliary records first and
shortens the ledger at word boundaries only if the artifact still exceeds
either limit.

Run a development sample with a pinned CompactBench release:

```bash
python -m venv /tmp/domainry-compactbench-venv
/tmp/domainry-compactbench-venv/bin/pip install -r internal/testsupport/compactbench/requirements.txt
/tmp/domainry-compactbench-venv/bin/compactbench run \
  --method internal/testsupport/compactbench/domainry_compactor.py:DomainryCompactor \
  --suite practice --cases 12 --budget 1024 \
  --provider <provider> --model <model> \
  --reader-provider <reader-provider> --reader-model <reader-model> \
  --reader-effort high --traces /tmp/domainry-compaction-dev-traces.jsonl \
  --output /tmp/domainry-compaction-dev-results.jsonl
```

Development traces may be used to diagnose failures. A final internal result
must use a fresh isolated seed group and must not be tuned after its answers
are inspected.

The frozen v0.52 fresh-seed snapshot used three elite cases, four drift cycles,
a 1,024-token budget and `v52-dense-final-20261129`. It scored 0.723 (95% CI
0.557-0.783), with 1.1% stale answers, 0.0% traps, 0.0% hallucinations, 1,021
mean artifact tokens, 47.9x compression, no budget violations and no reader
errors.
