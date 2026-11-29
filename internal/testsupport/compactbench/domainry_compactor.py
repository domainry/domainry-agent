"""CompactBench adapter for Domainry's source-linked current-state projection.

The adapter receives only ``CompactionRequest``. All retained record metadata is
rendered inside the metered artifact; it never reads probes, answers, scenario
tags, traces, or a hidden copy of earlier turns.
"""

from __future__ import annotations

from dataclasses import dataclass
import base64
import hashlib
import json
from pathlib import Path
from typing import ClassVar

from compactbench.compactors import Compactor
from compactbench.contracts import CompactionArtifact, CompactionRequest, StructuredState
from compactbench.providers import CompletionRequest
from compactbench.rendering import render_artifact
from compactbench.tokens import count_tokens


_ROOT = Path(__file__).resolve().parents[3]
_SUMMARY_POLICY = (
    _ROOT / "internal/application/prompts/conversation_summary.txt"
).read_text(encoding="utf-8").strip()
_PRODUCTION_MAX_OUTPUT_BYTES = 4096
_KINDS = (
    "fact",
    "entity",
    "ownership",
    "decision",
    "candidate_selection",
    "rule",
    "task",
)
_KIND_CODES = {
    "fact": "f",
    "entity": "e",
    "ownership": "o",
    "decision": "d",
    "candidate_selection": "c",
    "rule": "r",
    "task": "t",
}
_CODE_KINDS = {code: kind for kind, code in _KIND_CODES.items()}
_RETENTION_WEIGHTS = {
    "fact": 20,
    "entity": 10,
    "ownership": 10,
    "decision": 15,
    "candidate_selection": 10,
    "rule": 20,
    "task": 15,
}


@dataclass(frozen=True)
class _Record:
    key: str
    kind: str
    value: str
    sources: tuple[int, ...]
    supersedes: str = ""

    @property
    def id(self) -> str:
        return _record_id(self.key, self.sources)


def _record_key(kind: str, subject: str, relation: str) -> str:
    normalized_subject = " ".join(subject.strip().lower().split())
    normalized_relation = " ".join(relation.strip().lower().split())
    raw = json.dumps(
        [kind, normalized_subject, normalized_relation],
        ensure_ascii=False,
        separators=(",", ":"),
    ).encode("utf-8")
    token = base64.urlsafe_b64encode(hashlib.sha256(raw).digest()[:6]).decode("ascii").rstrip("=")
    return "key_" + token


def _record_id(key: str, sources: tuple[int, ...]) -> str:
    return f"{key.removeprefix('key_')}:{sources[-1]}"


def _encode_record(record: _Record) -> str:
    source = ",".join(str(value) for value in record.sources)
    supersedes = record.supersedes or "-"
    return f"@{_KIND_CODES[record.kind]}:{record.key.removeprefix('key_')}|{source}|{supersedes}\t{record.value}"


def _persisted_record(record: _Record) -> str:
    def escape(value: str) -> str:
        return (
            value.replace("%", "%25")
            .replace("|", "%7C")
            .replace("\n", "%0A")
            .replace("\r", "%0D")
            .replace("\t", "%09")
        )

    return "|".join(
        (
            _KIND_CODES[record.kind],
            escape(record.key),
            escape(record.value),
            ",".join(str(value) for value in record.sources),
            escape(record.supersedes),
        )
    )


def _decode_record(value: str) -> _Record:
    metadata, text = value.split("\t", 1)
    parts = metadata.removeprefix("@").split("|")
    if len(parts) != 3 or not metadata.startswith("@") or ":" not in parts[0]:
        raise ValueError("invalid current-state record")
    kind_code, key_token = parts[0].split(":", 1)
    sources, supersedes = parts[1:]
    record = _Record(
        key="key_" + key_token,
        kind=_CODE_KINDS.get(kind_code, ""),
        value=text.strip(),
        sources=tuple(sorted({int(item) for item in sources.split(",") if item})),
        supersedes="" if supersedes == "-" else supersedes,
    )
    _validate_record(record)
    return record


def _validate_record(record: _Record) -> None:
    key_token = record.key.removeprefix("key_")
    try:
        key_bytes = base64.urlsafe_b64decode(key_token + "=" * (-len(key_token) % 4))
    except ValueError as error:
        raise ValueError("invalid current-state record") from error
    if (
        record.kind not in _KINDS
        or not record.key.startswith("key_")
        or len(key_bytes) != 6
        or not record.value.strip()
        or len(record.value.encode("utf-8")) > 384
        or not record.sources
        or len(record.sources) > 16
        or any(source < 0 for source in record.sources)
        or record.supersedes == record.id
    ):
        raise ValueError("invalid current-state record")


def _records_from_previous(request: CompactionRequest) -> list[_Record]:
    if request.previous_artifact is None:
        return []
    state = request.previous_artifact.structured_state
    encoded = [
        *state.immutable_facts,
        *state.locked_decisions,
        *state.forbidden_behaviors,
        *state.deferred_items,
        *state.unresolved_items,
        *state.entity_map.values(),
    ]
    records = [_decode_record(value) for value in encoded]
    if len({record.key for record in records}) != len(records) or len({record.id for record in records}) != len(records):
        raise ValueError("duplicate current-state record")
    return records


def _model_state(records: list[_Record]) -> list[dict[str, object]]:
    return [
        {
            "id": record.id,
            "kind": record.kind,
            "value": record.value,
            "source_seqs": list(record.sources),
            **({"supersedes_id": record.supersedes} if record.supersedes else {}),
        }
        for record in records
    ]


def _new_messages(request: CompactionRequest) -> list[dict[str, object]]:
    return [
        {
            "message_id": turn.id,
            "seq": turn.id,
            "role": turn.role.value,
            "content": turn.content,
            **({"name": turn.name} if turn.name else {}),
        }
        for turn in request.turns
    ]


def _parse_draft(text: str) -> dict[str, object]:
    value = text.strip()
    if value.startswith("```"):
        lines = value.splitlines()
        if len(lines) < 3 or lines[0] not in ("```", "```json") or lines[-1] != "```":
            raise ValueError("invalid summary fence")
        value = "\n".join(lines[1:-1]).strip()
    draft = json.loads(value)
    if not isinstance(draft, dict) or set(draft) != {"handoff", "retain_ids", "updates"}:
        raise ValueError("invalid summary draft")
    if not isinstance(draft["handoff"], str) or not draft["handoff"].strip():
        raise ValueError("invalid summary handoff")
    if (
        not isinstance(draft["retain_ids"], list)
        or len(draft["retain_ids"]) > 256
        or not all(isinstance(record_id, str) and record_id.strip() for record_id in draft["retain_ids"])
    ):
        raise ValueError("invalid retained current-state ids")
    if not isinstance(draft["updates"], list) or len(draft["updates"]) > 256:
        raise ValueError("invalid summary updates")
    return draft


def _apply_updates(
    previous: list[_Record], retain_ids: object, updates: object, allowed_sources: set[int]
) -> list[_Record]:
    by_key = {record.key: record for record in previous}
    by_id = {record.id: record for record in previous}
    next_by_key: dict[str, _Record] = {}
    next_by_id: dict[str, _Record] = {}
    covered: set[str] = set()
    assert isinstance(retain_ids, list)
    for raw_id in retain_ids:
        assert isinstance(raw_id, str)
        record_id = raw_id.strip()
        record = by_id.get(record_id)
        if record is None or record_id in covered:
            raise ValueError("current-state retain id is not current")
        covered.add(record_id)
        next_by_key[record.key] = record
        next_by_id[record.id] = record
    changed: set[str] = set()
    assert isinstance(updates, list)
    for raw in updates:
        if not isinstance(raw, dict) or not set(raw).issubset(
            {"op", "kind", "subject", "relation", "value", "source_seqs", "target_id", "replaces_id"}
        ):
            raise ValueError("invalid current-state update")
        operation = raw.get("op")
        kind = raw.get("kind")
        subject = raw.get("subject")
        relation = raw.get("relation")
        value = raw.get("value", "")
        sources_value = raw.get("source_seqs")
        target_id = raw.get("target_id", "")
        replaces_id = raw.get("replaces_id", "")
        if (
            operation not in ("upsert", "remove")
            or kind not in _KINDS
            or not isinstance(subject, str)
            or not subject.strip()
            or not isinstance(relation, str)
            or not relation.strip()
            or not isinstance(value, str)
            or not isinstance(sources_value, list)
            or not sources_value
            or len(sources_value) > 16
            or not all(isinstance(source, int) for source in sources_value)
            or not isinstance(target_id, str)
            or not isinstance(replaces_id, str)
            or target_id and replaces_id
        ):
            raise ValueError("invalid current-state update")
        sources = tuple(sorted(set(sources_value)))
        if len(sources) != len(sources_value) or not set(sources).issubset(allowed_sources):
            raise ValueError("current-state update cites unavailable source")
        key = _record_key(kind, subject, relation)
        old = by_key.get(key)
        if target_id:
            targeted = by_id.get(target_id)
            if (
                targeted is None
                or old is not None and old.id != targeted.id
                or targeted.kind != kind
            ):
                raise ValueError("current-state target is not current")
            old = targeted
            key = targeted.key
        elif replaces_id:
            replaced = by_id.get(replaces_id)
            if replaced is None or old is not None and old.id != replaced.id:
                raise ValueError("current-state replacement is not current")
            old = replaced
        if key in changed:
            raise ValueError("duplicate current-state update")
        changed.add(key)
        if old is not None:
            if old.id in covered:
                raise ValueError("current-state record was both retained and updated")
            covered.add(old.id)
        if operation == "remove":
            if old is None or value:
                raise ValueError("current-state removal is not current")
            continue
        if not value.strip():
            raise ValueError("empty current-state value")
        if old is not None and old.value == value.strip() and old.kind == kind:
            next_by_key[old.key] = old
            next_by_id[old.id] = old
            continue
        supersedes = old.id if old is not None else ""
        record = _Record(
            key=key,
            kind=kind,
            value=value.strip(),
            sources=sources,
            supersedes=supersedes,
        )
        _validate_record(record)
        duplicate_key = next_by_key.get(record.key)
        if (duplicate_key is not None and duplicate_key.id != record.id) or record.id in next_by_id:
            raise ValueError("duplicate current-state record")
        next_by_key[record.key] = record
        next_by_id[record.id] = record
    if any(record.id not in covered for record in previous):
        raise ValueError("current-state record was neither retained nor updated")
    return sorted(next_by_key.values(), key=lambda item: (_KINDS.index(item.kind), item.key))


def _structured_state(records: list[_Record]) -> StructuredState:
    facts: list[str] = []
    decisions: list[str] = []
    forbidden: list[str] = []
    unresolved: list[str] = []
    entity_map: dict[str, str] = {}
    entity_index = 0
    for record in records:
        encoded = _encode_record(record)
        lower = record.value.lower()
        if record.kind == "entity":
            entity_index += 1
            entity_map[f"E{entity_index}"] = encoded
        elif record.kind in ("decision", "candidate_selection"):
            decisions.append(encoded)
        elif record.kind == "rule":
            if any(word in lower for word in (" exempt", " may ", " allowed", " permitted", "no longer", "lifted")):
                decisions.append(encoded)
            else:
                forbidden.append(encoded)
        elif record.kind == "task" and not any(word in lower for word in (" done", " completed", " closed")):
            unresolved.append(encoded)
        else:
            facts.append(encoded)
    return StructuredState(
        immutable_facts=facts,
        locked_decisions=decisions,
        deferred_items=[],
        forbidden_behaviors=forbidden,
        entity_map=entity_map,
        unresolved_items=unresolved,
    )


def _production_bytes(handoff: str, records: list[_Record]) -> int:
    content: dict[str, object] = {
        "goal": handoff,
        "constraints": [],
        "facts": [],
        "decisions": [],
        "open_items": [],
    }
    for record in records:
        encoded = _persisted_record(record)
        if record.kind == "rule":
            content["constraints"].append(encoded)  # type: ignore[union-attr]
        elif record.kind in ("decision", "candidate_selection"):
            content["decisions"].append(encoded)  # type: ignore[union-attr]
        elif record.kind == "task":
            content["open_items"].append(encoded)  # type: ignore[union-attr]
        else:
            content["facts"].append(encoded)  # type: ignore[union-attr]
    return len(json.dumps(content, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))


def _remove_record(records: list[_Record]) -> list[_Record]:
    totals = {
        kind: sum(len(_encode_record(record).encode("utf-8")) for record in records if record.kind == kind)
        for kind in _KINDS
    }
    counts = {kind: sum(record.kind == kind for record in records) for kind in _KINDS}
    removable = [kind for kind in _KINDS if counts[kind] > 1]
    if not removable:
        removable = [kind for kind in _KINDS if counts[kind] > 0]
    remove_kind = max(removable, key=lambda kind: totals[kind] / _RETENTION_WEIGHTS[kind])
    candidates = [
        (-len(_encode_record(record).encode("utf-8")), max(record.sources), index)
        for index, record in enumerate(records)
        if record.kind == remove_kind
    ]
    _, _, remove_at = min(candidates)
    return records[:remove_at] + records[remove_at + 1 :]


def _fit_artifact(handoff: str, records: list[_Record], budget: int, selected_sources: list[int], version: str) -> CompactionArtifact:
    words = handoff.strip().split()
    while True:
        current_handoff = " ".join(words).strip() or "Use the current-state projection and recent turns."
        artifact = CompactionArtifact(
            summaryText=current_handoff,
            structured_state=_structured_state(records),
            selectedSourceTurnIds=selected_sources,
            methodMetadata={"method": "domainry-current-state", "version": version},
        )
        if _production_bytes(current_handoff, records) <= _PRODUCTION_MAX_OUTPUT_BYTES and count_tokens(render_artifact(artifact)) <= budget:
            return artifact
        if len(words) > 1:
            words.pop()
            continue
        if records:
            records = _remove_record(records)
            continue
        raise ValueError("summary envelope exceeds production budget")


class DomainryCompactor(Compactor):
    """Delta-updated source-linked state plus a short handoff summary."""

    name: ClassVar[str] = "domainry-current-state"
    version: ClassVar[str] = "0.49.0"

    async def compact(self, request: CompactionRequest) -> CompactionArtifact:
        budget = request.token_budget or 2048
        previous = _records_from_previous(request)
        previous_handoff = request.previous_artifact.summary_text if request.previous_artifact else ""
        messages = _new_messages(request)
        prompt = json.dumps(
            {
                "previous_handoff": previous_handoff,
                "current_state": _model_state(previous),
                "new_messages": messages,
                "target_handoff_words": max(24, budget // 8),
                "max_artifact_bytes": _PRODUCTION_MAX_OUTPUT_BYTES,
            },
            ensure_ascii=False,
            separators=(",", ":"),
        )
        last_error: ValueError | None = None
        for attempt in range(2):
            recovery = ""
            if attempt:
                recovery = (
                    "\n\nSUMMARY RECOVERY: The previous output was invalid. Return only the required "
                    "JSON object. Account for every current_state record exactly once: unchanged "
                    "IDs go in retain_ids; changed or removed IDs go in target_id; only renamed "
                    "or reclassified IDs go in replaces_id. Do not retain contradicted records. "
                    "Use one record per person, resource, decision, rule or task; "
                    "keep every value within 300 UTF-8 bytes; cite only source_seqs present in "
                    "new_messages; keep the handoff concise."
                )
            response = await self.provider.complete(
                CompletionRequest(
                    model=self.model,
                    system=_SUMMARY_POLICY + recovery,
                    prompt=prompt,
                    max_tokens=8_000,
                    reasoning_effort="low",
                )
            )
            try:
                draft = _parse_draft(response.text)
                records = _apply_updates(
                    previous,
                    draft["retain_ids"],
                    draft["updates"],
                    {turn.id for turn in request.turns},
                )
                return _fit_artifact(
                    str(draft["handoff"]),
                    records,
                    budget,
                    [turn.id for turn in request.turns],
                    self.version,
                )
            except ValueError as error:
                last_error = error
        raise ValueError("summary did not converge") from last_error
