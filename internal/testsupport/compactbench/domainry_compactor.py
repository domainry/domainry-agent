"""CompactBench adapter for Domainry's production conversation-summary policy.

The adapter intentionally receives only ``CompactionRequest``. It never reads
probes, answers, scenario tags, traces, or a hidden copy of earlier turns.
``methodMetadata`` contains identifiers only and is not used as an unmetered
memory channel.
"""

from __future__ import annotations

from pathlib import Path
from typing import ClassVar

from compactbench.compactors import Compactor
from compactbench.contracts import CompactionArtifact, CompactionRequest, StructuredState
from compactbench.providers import CompletionRequest
from compactbench.rendering import render_request
from compactbench.tokens import count_tokens


_ROOT = Path(__file__).resolve().parents[3]
_SUMMARY_POLICY = (
    _ROOT / "internal/application/prompts/conversation_summary.txt"
).read_text(encoding="utf-8").strip()
_PRODUCTION_MAX_OUTPUT_BYTES = 4096
def _fit_visible_summary(text: str, budget: int) -> str:
    import json

    words = text.strip().split()
    compact_by_words = len(words) > 1
    units = words if compact_by_words else list(text.strip())
    if not units:
        raise ValueError("empty summary")
    while True:
        goal = " ".join(units) if compact_by_words else "".join(units).strip()
        content = {
            "goal": goal,
            "constraints": [],
            "facts": [],
            "decisions": [],
            "open_items": [],
        }
        summary = json.dumps(content, ensure_ascii=False, separators=(",", ":"))
        if (
            len(summary.encode("utf-8")) <= _PRODUCTION_MAX_OUTPUT_BYTES
            and count_tokens("SUMMARY:\n" + summary) <= budget
        ):
            return summary
        if not units:
            raise ValueError("summary envelope exceeds production byte limit")
        units.pop()


def _render_unwrapped(request: CompactionRequest) -> str:
    import json

    previous = request.previous_artifact
    if previous is None:
        return render_request(request)
    try:
        value = json.loads(previous.summary_text)
    except (TypeError, ValueError):
        return render_request(request)
    if (
        isinstance(value, dict)
        and isinstance(value.get("goal"), str)
        and not value.get("constraints")
        and not value.get("facts")
        and not value.get("decisions")
        and not value.get("open_items")
    ):
        previous = previous.model_copy(update={"summary_text": value["goal"]})
        request = request.model_copy(update={"previous_artifact": previous})
    return render_request(request)


class DomainryCompactor(Compactor):
    """One-call prose rewrite stored in the production SDK summary envelope."""

    name: ClassVar[str] = "domainry-prose-summary"
    version: ClassVar[str] = "0.29.0"

    async def compact(self, request: CompactionRequest) -> CompactionArtifact:
        budget = request.token_budget or 2048
        words = int(budget * 0.5)
        response = await self.provider.complete(
            CompletionRequest(
                model=self.model,
                system=_SUMMARY_POLICY,
                prompt=(
                    f"target_words={words}; max_output_bytes="
                    f"{_PRODUCTION_MAX_OUTPUT_BYTES}\n\n"
                    + _render_unwrapped(request)
                ),
                max_tokens=8_000,
                reasoning_effort="low",
            )
        )
        summary = _fit_visible_summary(response.text, budget)
        return CompactionArtifact(
            summaryText=summary,
            structured_state=StructuredState(),
            selectedSourceTurnIds=[turn.id for turn in request.turns],
            methodMetadata={"method": self.name, "version": self.version},
        )
