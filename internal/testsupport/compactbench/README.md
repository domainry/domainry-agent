# Domainry conversation compaction evaluation

This adapter evaluates only the lossy conversation-summary policy. It does not
stand in for Domainry's recoverable tool-result and execution-interval
compaction, which require the native Agent benchmark described in
`docs/agent-compaction-benchmark.md`.

The adapter reads the same prompt embedded by the production Go package:
`internal/application/prompts/conversation_summary.txt`. It enforces both the
benchmark's 1,024-token artifact budget and production's 4,096-byte summary
limit. The model emits a short handoff, explicit IDs for unchanged records, and
a source-backed current-state delta. Every previous record must be accounted
for exactly once by retention, update or removal; omissions and double
accounting are rejected instead of silently carrying stale state forward.
Ordinary corrections use `target_id`, so the host preserves the old relation
key and creates the `supersedes` edge even when the model phrases the readable
subject or relation differently. `replaces_id` is reserved for true renames or
reclassification.
The host owns stable relation keys, derives version IDs from relation identity
and the newest source sequence, validates every cited source, and links changed
records through `supersedes`. The rendered artifact contains all retained
metadata; there is no hidden copy of earlier turns. Fitting shortens handoff
prose first and then removes whole records without slicing a relation.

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
