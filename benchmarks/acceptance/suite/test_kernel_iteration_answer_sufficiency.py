from __future__ import annotations

import copy
import json
from types import SimpleNamespace
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import kernel_iteration_answer_sufficiency as answer_sufficiency


HERE = Path(__file__).resolve().parent


class AnswerSufficiencyTests(unittest.TestCase):
    def test_native_replay_uses_the_frozen_batch_read_including_its_correction(self):
        row = {"id": "e1", "source_id": "a", "source_revision": 3, "text": "Use the new room",
               "basis": "b1-fixture", "clarifications": [{"source_id": "b", "covered": False}]}
        trace = {"evidence_read_ids": ["e1"], "selection_steps": [
            {"success": True, "tool": "ownward_evidence_read", "result": {"items": [row]}}]}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "retrieval.json").write_text(json.dumps({"retrieval": trace}), encoding="utf-8")
            module = SimpleNamespace(_answer_prompt=lambda case, captured: json.dumps(captured))
            prompt = answer_sufficiency._frozen_product_context_prompt(module, {}, root)
            captured = json.loads(prompt)
            self.assertEqual("a", captured[0]["id"])
            self.assertEqual(row, json.loads(captured[0]["content"]))

    def test_frozen_product_context_replays_exact_authority_reads_in_trace_order(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            question_root = Path(directory)
            assets = question_root / "ownward-data" / "assets"
            assets.mkdir(parents=True)
            events = [
                {"operation": "create", "value": {"id": "a", "revision": 1, "content": "旧值"}},
                {"operation": "create", "value": {"id": "b", "revision": 1, "content": "青屿库"}},
                {"operation": "update", "value": {"id": "a", "revision": 2, "content": "苍穹线"}},
            ]
            (assets / "information.jsonl").write_text(
                "".join(json.dumps(item, ensure_ascii=False) + "\n" for item in events), encoding="utf-8",
            )
            (question_root / "retrieval.json").write_text(json.dumps({
                "retrieval": {
                    "read_ids": ["b", "a"],
                    "evidence_read_ids": [],
                    "read_paths": [
                        {"source_id": "b", "mode": "full", "evidence_ids": []},
                        {"source_id": "a", "mode": "full", "evidence_ids": []},
                    ],
                    "context_chars": len("青屿库") + len("苍穹线"),
                },
            }), encoding="utf-8")
            module = SimpleNamespace(_answer_prompt=lambda _case, evidence: json.dumps(evidence, ensure_ascii=False))
            prompt = answer_sufficiency._frozen_product_context_prompt(module, {"case_id": "case"}, question_root)
            self.assertEqual(
                [{"id": "b", "content": "青屿库"}, {"id": "a", "content": "苍穹线"}],
                json.loads(prompt),
            )

            retrieval = json.loads((question_root / "retrieval.json").read_text(encoding="utf-8"))
            retrieval["retrieval"]["evidence_read_ids"] = ["fragment"]
            (question_root / "retrieval.json").write_text(json.dumps(retrieval), encoding="utf-8")
            with self.assertRaisesRegex(answer_sufficiency.AnswerSufficiencyError, "细粒度证据读取"):
                answer_sufficiency._frozen_product_context_prompt(module, {"case_id": "case"}, question_root)

    def test_attribution_errors_are_stage_specific_and_content_safe(self) -> None:
        for category, stage in (
            ("reader", "reader-execution"),
            ("judge", "judge-execution"),
            ("official-prompt-renderer", "judge-prompt-render"),
        ):
            with self.subTest(category=category):
                with self.assertRaises(answer_sufficiency.AttributionDiagnosticError) as raised:
                    answer_sufficiency._attribution_call(
                        category, stage, lambda: (_ for _ in ()).throw(RuntimeError("secret raw fixture")),
                    )
                receipt = answer_sufficiency.safe_attribution_exception(raised.exception, "fallback")
                self.assertEqual(receipt["category"], category)
                self.assertEqual(receipt["stage"], stage)
                self.assertEqual(receipt["error_type"], "RuntimeError")
                self.assertEqual(len(receipt["message_sha256"]), 64)
                self.assertNotIn("secret raw fixture", json.dumps(receipt))

        class FailedTransport:
            def __enter__(self) -> None:
                raise OSError("private transport detail")

            def __exit__(self, *_args: object) -> None:
                return None

        with self.assertRaises(answer_sufficiency.AttributionDiagnosticError) as raised:
            with answer_sufficiency._attribution_context(FailedTransport(), "transport", "transport-start"):
                pass
        self.assertEqual(raised.exception.category, "transport")

        with self.assertRaises(answer_sufficiency.AttributionDiagnosticError) as raised:
            answer_sufficiency._diagnose_codex_boundaries(
                HERE, HERE, {}, {"cases": []}, HERE,
                correctness_source="invalid",
            )
        self.assertEqual(raised.exception.category, "schema-validation")

    def test_injected_prompt_renderer_owns_judge_path_and_closes(self) -> None:
        renderer_state = {"entered": False, "closed": False, "calls": 0}
        judge_stages: list[Path] = []

        class Renderer:
            def __enter__(self) -> "Renderer":
                renderer_state["entered"] = True
                return self

            def __exit__(self, *_args: object) -> None:
                renderer_state["closed"] = True

            def render(self, _question: dict[str, object], hypothesis: str) -> str:
                self.assert_active()
                renderer_state["calls"] += 1
                return hypothesis

            @staticmethod
            def assert_active() -> None:
                if not renderer_state["entered"] or renderer_state["closed"]:
                    raise AssertionError("renderer used outside its context")

        class Pool:
            def __init__(self, *_args: object, **_kwargs: object) -> None:
                pass

            def __enter__(self) -> "Pool":
                return self

            def __exit__(self, *_args: object) -> None:
                return None

            @staticmethod
            def diagnostics() -> dict[str, int]:
                return {"calls": 6}

        class Capability:
            def __init__(self, _transport: Pool) -> None:
                pass

            @staticmethod
            def answer(_prompt: str, _settings: dict[str, object], _stage: Path) -> tuple[str, dict[str, float]]:
                return "cobalt", {"wall_seconds": 0.0}

            @staticmethod
            def judge(prompt: str, _settings: dict[str, object], _stage: Path) -> tuple[bool, dict[str, bool], dict[str, float]]:
                judge_stages.append(_stage)
                label = prompt != "unsupported-control-answer"
                return label, {"label": label}, {"wall_seconds": 0.0}

        formal_prompt_calls: list[object] = []

        def formal_prompt(*args: object) -> str:
            formal_prompt_calls.append(args)
            raise AssertionError("formal run.py prompt entry must not be used")

        module = SimpleNamespace(
            open_external_intelligence_runtime=lambda **_kwargs: Pool(),
            ExternalIntelligenceCapability=Capability,
            session_content=lambda *_args: "session",
            _answer_prompt=lambda *_args: "oracle prompt",
            official_prompt=formal_prompt,
        )
        case = {
            "case_id": "fixture-case",
            "coverage": "fixture",
            "question_type": "single-session-user",
            "question_date": "2026-01-02",
            "question": "Which color?",
            "answer": "cobalt",
            "answer_session_ids": ["session-1"],
            "stale_session_ids": [],
            "distractor_session_ids": [],
            "truth_claims": [{"claim": "The color is cobalt."}],
            "sessions": [{"session_id": "session-1", "date": "2026-01-01", "turns": [{"role": "user", "content": "The color is cobalt."}]}],
        }
        runtime = {
            "protocol_value": {"reader": {"model": "reader"}, "judge": {"model": "judge"}},
            "environment": {"layout": {"source": ".", "python": "."}},
            "external_intelligence": {
                "driver": "fixture/v1", "provider": "fixture",
                "binary": Path("runtime"), "credential_file": Path("credential"),
            },
        }
        with tempfile.TemporaryDirectory() as directory:
            run_root = Path(directory) / "run"
            question_root = run_root / "questions" / case["case_id"] / "reader"
            question_root.mkdir(parents=True)
            (question_root / "input.json").write_text(json.dumps({"prompt": "product prompt"}), encoding="utf-8")
            (question_root / "output.json").write_text(json.dumps({"answer": "cobalt"}), encoding="utf-8")
            with mock.patch.object(answer_sufficiency.validation, "_load_longmemeval_module", return_value=module), \
                    mock.patch.object(answer_sufficiency, "load_contract", return_value={"mechanical_answer_atoms": {"fixture": [["cobalt"]]}}):
                result = answer_sufficiency._diagnose_codex_boundaries(
                    HERE, Path(directory) / "stage", runtime, {"cases": [case]}, run_root,
                    include_original_product_answer=True,
                    product_repeats=(),
                    oracle_repeats=(1,),
                    run_judge=True,
                    correctness_source="judge",
                    prompt_renderer_factory=lambda _python, _evaluator: Renderer(),
                )
        self.assertTrue(renderer_state["entered"])
        self.assertTrue(renderer_state["closed"])
        self.assertEqual(renderer_state["calls"], 4)
        self.assertEqual(len(judge_stages), len(set(judge_stages)))
        self.assertEqual(formal_prompt_calls, [])
        self.assertTrue(result["judge"]["controls_passed"])
        self.assertEqual(result["reader"]["product_context_failures"], 0)
        self.assertEqual(result["reader"]["oracle_context_failures"], 0)

    def test_contract_is_pre_result_frozen_disjoint_and_aggregate_only(self) -> None:
        contract = answer_sufficiency.load_contract(HERE)
        self.assertTrue(contract["frozen_before_diagnostic_results"])
        self.assertTrue(contract["confirmation_frozen_before_reproduction"])
        self.assertTrue(contract["aggregate_trigger"]["raw_content_destroyed"])
        self.assertEqual(len(contract["loaded"]["diagnosis_materials"]["cases"]), 2)
        self.assertEqual(len(contract["loaded"]["confirmation_materials"]["cases"]), 2)
        self.assertEqual(len(contract["loaded"]["regression_materials"]["cases"]), 4)
        self.assertNotIn("question", contract["aggregate_trigger"])
        self.assertNotIn("answer", contract["aggregate_trigger"])

    def test_explicit_contract_is_read_only_and_must_stay_inside_suite(self) -> None:
        explicit = HERE / answer_sufficiency.CONTRACT_RELATIVE
        self.assertEqual(
            answer_sufficiency.load_contract(HERE)["identity"],
            answer_sufficiency.load_contract(HERE, explicit)["identity"],
        )
        with tempfile.TemporaryDirectory() as directory:
            outside = Path(directory) / "contract.json"
            outside.write_text(explicit.read_text(encoding="utf-8"), encoding="utf-8")
            with self.assertRaisesRegex(answer_sufficiency.AnswerSufficiencyError, "路径越界"):
                answer_sufficiency.load_contract(HERE, outside)

    def test_classification_stops_at_first_proven_boundary(self) -> None:
        contract = answer_sufficiency.load_contract(HERE)
        execution = {
            "observation": {
                "final_answer_accuracy": 1.0,
                "fact_delivery": {"missing_questions": 0},
                "case_evidence": [{"truth_claims": 3, "delivered_truth_claims": 3}],
            }
        }
        regression = {"observation": {"final_answer_accuracy": 1.0}}
        stable = {
            "reader": {
                "product_context_failures": 0, "oracle_context_failures": 0,
                "product_context_variations": 0, "oracle_context_variations": 0,
            },
            "judge": {"controls_passed": True},
        }
        result = answer_sufficiency.classify_root(contract, execution, regression, stable, {"exact": True})
        self.assertEqual(result["status"], "not-reproduced-with-counterevidence")
        self.assertEqual(result["responsible_component"], "external-answer-boundary")
        self.assertFalse(result["kernel_change_required"])

        missing = copy.deepcopy(execution)
        missing["observation"]["case_evidence"][0]["delivered_truth_claims"] = 2
        result = answer_sufficiency.classify_root(contract, missing, regression, stable, {"exact": True})
        self.assertEqual(result["status"], "not-reproduced-with-counterevidence")

        undelivered = copy.deepcopy(execution)
        undelivered["observation"]["fact_delivery"]["missing_questions"] = 1
        result = answer_sufficiency.classify_root(contract, undelivered, regression, stable, {"exact": True})
        self.assertEqual(result["responsible_component"], "evidence-delivery")
        self.assertTrue(result["kernel_change_required"])
        self.assertEqual(result["repair_boundary"], "candidate-evidence-delivery")

        context_failure = copy.deepcopy(stable)
        context_failure["reader"]["product_context_failures"] = 1
        result = answer_sufficiency.classify_root(contract, execution, regression, context_failure, {"exact": True})
        self.assertEqual(result["responsible_component"], "kernel-context")

        reader = copy.deepcopy(stable)
        reader["reader"]["oracle_context_failures"] = 1
        result = answer_sufficiency.classify_root(contract, execution, regression, reader, {"exact": True})
        self.assertEqual(result["responsible_component"], "reader")

        judge = copy.deepcopy(stable)
        judge["judge"]["controls_passed"] = False
        result = answer_sufficiency.classify_root(contract, execution, regression, judge, {"exact": True})
        self.assertEqual(result["responsible_component"], "judge-or-scorer")

        result = answer_sufficiency.classify_root(contract, execution, regression, stable, {"exact": False})
        self.assertEqual(result["responsible_component"], "executor-or-observer")

        wording_only = copy.deepcopy(stable)
        wording_only["reader"]["product_context_variations"] = 5
        wording_only["reader"]["oracle_context_variations"] = 5
        result = answer_sufficiency.classify_root(contract, execution, regression, wording_only, {"exact": True})
        self.assertEqual(result["status"], "not-reproduced-with-counterevidence")
        self.assertNotEqual(result["responsible_component"], "reader")

    def test_mechanical_answer_atoms_require_every_group(self) -> None:
        groups = [["alpha"], ["beta", "bravo"]]
        self.assertTrue(answer_sufficiency._answer_matches("Alpha and Bravo", groups))
        self.assertTrue(answer_sufficiency._answer_matches('{"first":"Alpha","second":"Bravo"}', groups))
        self.assertTrue(answer_sufficiency._answer_matches("First: Alpha; second: Bravo.", groups))
        self.assertFalse(answer_sufficiency._answer_matches("Alpha only", groups))

    def test_final_root_is_immutable_reproduction_fact_and_repair_is_separate(self) -> None:
        proven_root = {
            "status": "proven",
            "responsible_component": "kernel-context",
            "mechanism": "required-truth-not-stably-usable-in-product-context",
            "kernel_change_required": True,
        }
        reproduction = {
            "identity": "a" * 64,
            "plan_identity": "b" * 64,
            "root_cause": proven_root,
        }
        repaired_classification = {
            "status": "not-reproduced-with-counterevidence",
            "responsible_component": "external-answer-boundary",
            "mechanism": "reader-and-judge-stable-after-kernel-context-repair",
            "kernel_change_required": False,
        }
        root, root_evidence, repair = answer_sufficiency._bind_root_semantics(
            "final", reproduction, repaired_classification,
        )
        self.assertEqual(root, proven_root)
        self.assertIsNot(root, proven_root)
        self.assertEqual(root_evidence["reproduction_result_identity"], reproduction["identity"])
        self.assertEqual(root_evidence["root_cause_identity"], answer_sufficiency.evidence.canonical_sha256(proven_root))
        self.assertEqual(repair["candidate_classification"], repaired_classification)
        self.assertNotEqual(root, repair["candidate_classification"])

    def test_result_validation_rejects_root_overwrite_even_with_recomputed_identity(self) -> None:
        proven_root = {
            "status": "proven",
            "responsible_component": "kernel-context",
            "mechanism": "required-truth-not-stably-usable-in-product-context",
        }
        repaired = {
            "status": "not-reproduced-with-counterevidence",
            "responsible_component": "external-answer-boundary",
            "mechanism": "stable-reader-and-judge-counterevidence",
        }
        reproduction = {
            "identity": "a" * 64,
            "plan_identity": "b" * 64,
            "root_cause": proven_root,
        }
        executions = {
            f"candidate-{label}": {"identity": label[0] * 64, "passed": True, "subject_identity": "s" * 64}
            for label in ("diagnosis", "confirmation", "regression")
        }
        repair_evidence = {
            f"{label}_execution_identity": executions[f"candidate-{label}"]["identity"]
            for label in ("diagnosis", "confirmation", "regression")
        }
        repair_evidence.update({f"{label}_passed": True for label in ("diagnosis", "confirmation", "regression")})
        repair_evidence.update({
            "diagnosis_reader_product_failures": 0,
            "diagnosis_reader_oracle_failures": 0,
            "diagnosis_judge_controls_passed": True,
            "confirmation_reader_product_failures": 0,
            "confirmation_reader_oracle_failures": 0,
            "confirmation_judge_controls_passed": True,
            "diagnosis_replay_exact": True,
            "confirmation_replay_exact": True,
            "regression_replay_exact": True,
        })
        content = {
            "schema": answer_sufficiency.RESULT_SCHEMA,
            "plan_identity": "p" * 64,
            "phase": "final",
            "formal": False,
            "formal_state_written": False,
            "blind_gate_executed": False,
            "root_cause": proven_root,
            "root_cause_evidence": {
                "schema": "ownward.kernel-iteration-stage3-root-cause-evidence/v1",
                "reproduction_result_identity": reproduction["identity"],
                "reproduction_plan_identity": reproduction["plan_identity"],
                "root_cause_identity": answer_sufficiency.evidence.canonical_sha256(proven_root),
            },
            "repair_validation": {
                "schema": "ownward.kernel-iteration-stage3-repair-validation/v1",
                "status": "repaired-not-reproduced",
                "candidate_subject_identity": "s" * 64,
                "candidate_classification": repaired,
                "evidence": repair_evidence,
            },
            "reproduction_result_identity": reproduction["identity"],
            "executions": executions,
            "stage_reclosure": {
                "stage3": "closed",
                "stage4": "requires-current-candidate-revalidation",
                "stage5": "requires-current-candidate-revalidation",
                "candidate_subject_identity": "s" * 64,
            },
            "regeneration": {"product_execution_performed": False, "model_turn_performed": False},
        }
        result = {**content, "identity": answer_sufficiency.evidence.canonical_sha256(content)}
        answer_sufficiency._validate_result(result, content["plan_identity"], reproduction)

        forged_content = {**content, "root_cause": repaired}
        forged_content["root_cause_evidence"] = {
            **content["root_cause_evidence"],
            "root_cause_identity": answer_sufficiency.evidence.canonical_sha256(repaired),
        }
        forged = {**forged_content, "identity": answer_sufficiency.evidence.canonical_sha256(forged_content)}
        with self.assertRaisesRegex(answer_sufficiency.AnswerSufficiencyError, "原始根因|已证"):
            answer_sufficiency._validate_result(forged, content["plan_identity"], reproduction)


if __name__ == "__main__":
    unittest.main()
