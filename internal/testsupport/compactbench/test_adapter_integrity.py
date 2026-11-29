"""Static anti-cheating checks for the CompactBench adapter.

These checks deliberately avoid importing CompactBench so they can run in the
normal repository test environment.  They constrain the adapter's source
boundary; the benchmark runner must still isolate the hidden cases and reader.
"""

from __future__ import annotations

import ast
import unittest
from pathlib import Path


_HERE = Path(__file__).resolve().parent
_ADAPTER = _HERE / "domainry_compactor.py"
_POLICY = _HERE.parents[2] / "internal/application/prompts/conversation_summary.txt"
_MEMORY_POLICY = _HERE.parents[2] / "internal/application/prompts/conversation_memory.txt"

_FORBIDDEN_IMPORT_PREFIXES = (
    "compactbench.scenarios",
    "compactbench.scoring",
    "compactbench.runner",
    "compactbench.datasets",
)
_FORBIDDEN_ATTRIBUTES = {
    "answers",
    "answer_key",
    "expected_answer",
    "family",
    "method_metadata",
    "probes",
    "reader_response",
    "scenario_tags",
    "traces",
}


class AdapterIntegrityTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.source = _ADAPTER.read_text(encoding="utf-8")
        cls.tree = ast.parse(cls.source)

    def test_does_not_import_hidden_case_or_scoring_modules(self) -> None:
        imported: list[str] = []
        for node in ast.walk(self.tree):
            if isinstance(node, ast.Import):
                imported.extend(alias.name for alias in node.names)
            elif isinstance(node, ast.ImportFrom) and node.module:
                imported.append(node.module)
        self.assertFalse(
            [name for name in imported if name.startswith(_FORBIDDEN_IMPORT_PREFIXES)],
            imported,
        )

    def test_reads_no_probe_answer_trace_or_hidden_metadata_attribute(self) -> None:
        loaded = {
            node.attr
            for node in ast.walk(self.tree)
            if isinstance(node, ast.Attribute) and isinstance(node.ctx, ast.Load)
        }
        self.assertEqual(set(), loaded & _FORBIDDEN_ATTRIBUTES)

    def test_method_metadata_contains_identifiers_only(self) -> None:
        metadata_nodes = [
            node.value
            for node in ast.walk(self.tree)
            if isinstance(node, ast.keyword) and node.arg == "methodMetadata"
        ]
        self.assertEqual(1, len(metadata_nodes))
        metadata = metadata_nodes[0]
        self.assertIsInstance(metadata, ast.Dict)
        keys = {
            key.value
            for key in metadata.keys
            if isinstance(key, ast.Constant) and isinstance(key.value, str)
        }
        self.assertEqual({"method", "version"}, keys)

    def test_enforces_production_byte_limit(self) -> None:
        assignments = {
            target.id: node.value.value
            for node in ast.walk(self.tree)
            if isinstance(node, ast.Assign)
            for target in node.targets
            if isinstance(target, ast.Name)
            and isinstance(node.value, ast.Constant)
            and isinstance(node.value.value, int)
        }
        self.assertEqual(4096, assignments.get("_PRODUCTION_MAX_OUTPUT_BYTES"))
        self.assertIn("_production_bytes(current_memory, records) <= _PRODUCTION_MAX_OUTPUT_BYTES", self.source)
        self.assertIn("count_tokens(render_artifact(artifact)) <= budget", self.source)
        self.assertIn("draft[\"retain_ids\"]", self.source)
        self.assertIn("records = _apply_updates(", self.source)
        self.assertIn("previous = _records_from_previous(request)", self.source)
        self.assertIn("records = _remove_record(records)", self.source)
        self.assertIn("selectedSourceTurnIds=selected_sources", self.source)
        self.assertNotIn("fit_to_budget", self.source)

    def test_production_policy_is_benchmark_agnostic(self) -> None:
        policy = (
            _POLICY.read_text(encoding="utf-8")
            + _MEMORY_POLICY.read_text(encoding="utf-8")
        ).lower()
        for forbidden in (
            "compactbench",
            "probe",
            "answer option",
            "buried_constraint",
            "task_continuity",
            "larkspur",
            "analytics vendor",
            "debug logging",
            "canary-only",
        ):
            self.assertNotIn(forbidden, policy)

if __name__ == "__main__":
    unittest.main()
