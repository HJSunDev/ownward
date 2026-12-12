from __future__ import annotations

import json
from pathlib import Path
import sys
import tempfile
import unittest


HERE = Path(__file__).resolve().parent
REPOSITORY = HERE.parents[2]
sys.path.insert(0, str(HERE))

import kernel_iteration_longmemeval as stage3_adapter  # noqa: E402


class _Client:
    def __init__(self, *, evidence_available: bool) -> None:
        self.evidence_available = evidence_available
        self.calls: list[str] = []
        self.contents = {"source-1": "complete first source", "source-2": "second distractor"}

    def list_tools(self) -> list[dict]:
        names = ["ownward_search", "ownward_navigate", "ownward_read"]
        if self.evidence_available:
            names.extend(["ownward_evidence_search", "ownward_evidence_read"])
        return [{"name": name, "inputSchema": {"type": "object"}} for name in names]

    def call_tool(self, name: str, arguments: dict):
        self.calls.append(name)
        if name == "ownward_search":
            return {"results": [{"id": name, "score": 1.0, "signals": ["lexical"]} for name in self.contents]}
        if name == "ownward_evidence_search":
            if not self.evidence_available:
                raise stage3_adapter.adapter.MCPError('unknown tool "ownward_evidence_search"')
            return {"evidence": []}
        if name == "ownward_read":
            identifier = arguments["id"]
            return {"information": {"id": identifier, "content": self.contents[identifier]}}
        raise AssertionError(name)


class _Runtime:
    def __init__(self, *, evidence_available: bool) -> None:
        self.client = _Client(evidence_available=evidence_available)


class KernelIterationLongMemEvalTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.protocol = json.loads((Path(__file__).resolve().parent / "fixtures/kernel_iteration_v2/protocol.json").read_text(encoding="utf-8"))

    def test_v0_missing_evidence_tools_use_original_ranked_full_read_contract(self) -> None:
        runtime = _Runtime(evidence_available=False)
        evidence, trace = stage3_adapter.retrieve_with_v0_compatibility(runtime, "complete source", self.protocol)
        self.assertEqual("v0-ranked-full-read/v1", trace["selection_policy"])
        self.assertEqual(["source-1", "source-2"], trace["read_ids"])
        self.assertEqual(["complete first source", "second distractor"], [item["content"] for item in evidence])

    def test_current_public_evidence_path_is_not_replaced(self) -> None:
        runtime = _Runtime(evidence_available=True)
        _evidence, trace = stage3_adapter.retrieve_with_v0_compatibility(runtime, "complete source", self.protocol)
        self.assertEqual("rank-depth-diagonal-budget-fit/v1", trace["selection_policy"])
        self.assertIn("ownward_evidence_search", runtime.client.calls)

    def test_active_v0_uses_its_real_public_tool_surface(self) -> None:
        settings = stage3_adapter.active_retrieval_settings_for_client(_Client(evidence_available=False), self.protocol["retrieval"])
        self.assertEqual(["ownward_search", "ownward_navigate", "ownward_read"], settings["allowed_tools"])

    def test_active_current_kernel_keeps_evidence_tools(self) -> None:
        settings = stage3_adapter.active_retrieval_settings_for_client(_Client(evidence_available=True), self.protocol["retrieval"])
        self.assertEqual(self.protocol["retrieval"]["allowed_tools"], settings["allowed_tools"])

    def test_explicit_unanswerable_type_uses_official_abstention_contract(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            evaluator = Path(directory) / "evaluate_qa.py"
            evaluator.write_text(
                "def get_anscheck_prompt(task, question, answer, response, abstention=False):\n"
                "    if not abstention:\n"
                "        raise NotImplementedError\n"
                "    return f'abstention:{task}:{question}:{answer}:{response}'\n",
                encoding="utf-8",
            )
            prompt = stage3_adapter.official_prompt_with_explicit_unanswerable(
                evaluator,
                {
                    "question_id": "synthetic-case",
                    "question_type": "unanswerable",
                    "question": "question",
                    "answer": "explanation",
                },
                "insufficient",
            )
        self.assertEqual("abstention:unanswerable:question:explanation:insufficient", prompt)


if __name__ == "__main__":
    unittest.main()
