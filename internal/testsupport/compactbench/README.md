# Domainry conversation compaction evaluation

This adapter evaluates only the lossy conversation-summary policy. It does not
stand in for Domainry's recoverable tool-result and execution-interval
compaction, which require the native Agent benchmark described in
`docs/agent-compaction-benchmark.md`.

The adapter reads the same prompt embedded by the production Go package:
`internal/application/prompts/conversation_summary.txt`. It enforces both the
benchmark's 1,024-token artifact budget and production's 4,096-byte summary
limit. The model rewrites one continuous working summary per compaction. Code
stores that prose in the SDK's existing `goal` field and leaves the four legacy
arrays empty, then unwraps the prose before the next rewrite. A deterministic
UTF-8-safe tail fit is only a last-resort bound. The method does not generate
keys, assign field quotas or merge a model-authored delta.

Run a development sample with a pinned CompactBench release:

```bash
python -m venv /tmp/domainry-compactbench-venv
/tmp/domainry-compactbench-venv/bin/pip install -r internal/testsupport/compactbench/requirements.txt
/tmp/domainry-compactbench-venv/bin/compactbench run \
  --method internal/testsupport/compactbench/domainry_compactor.py:DomainryCompactor \
  --suite practice --cases 12 --budget-tokens 1024 \
  --provider <provider> --model <model> \
  --reader-provider <reader-provider> --reader-model <reader-model> \
  --reader-effort high --traces /tmp/domainry-compaction-dev-traces.jsonl \
  --output /tmp/domainry-compaction-dev-results.jsonl
```

Development traces may be used to diagnose failures. A final internal result
must use a fresh isolated seed group and must not be tuned after its answers
are inspected.
