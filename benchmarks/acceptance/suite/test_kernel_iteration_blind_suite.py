from __future__ import annotations

import json
from pathlib import Path
import sys
import tempfile
import threading
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import kernel_iteration_blind_suite as suite
import kernel_iteration_validation as validation


class BlindVersionSuiteTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.suite_root = Path(__file__).resolve().parent

    def test_registered_question_correction_reaches_real_partition_without_rewriting_seal(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = _PreparationFixture(self.suite_root, root, reject_once=False)
            reference = fixture.prepare()
            sealed_path = fixture.vault_root / "v2" / reference["suite_identity"] / "suite.json"
            original = sealed_path.read_bytes()
            isolated_suite = root / "correction-suite"
            record_path = isolated_suite / "iteration/v2/stage6-question-corrections.json"
            record_path.parent.mkdir(parents=True)
            with mock.patch.object(suite, "_validate_suite_case", side_effect=fixture._validate_case):
                before = suite.open_partition_for_evaluation(
                    isolated_suite, fixture.output_root, fixture.vault_root,
                    major_version="v2", suite_identity=reference["suite_identity"], level=50,
                )
                dataset = [validation._longmemeval_case(case) for case in before["materials"]["cases"]]
                first = dataset[0]
                record = {
                    "suite_identity": reference["suite_identity"], "level": 50,
                    "corrected_dataset": str(root / "corrected.json"),
                    "corrections": [{
                        "question_id": first["question_id"], "previous_question": first["question"],
                        "corrected_question": first["question"] + " Clarified scope.",
                        "answer": first["answer"], "answer_session_ids": first["answer_session_ids"],
                    }],
                }
                dataset[0] = {**first, "question": record["corrections"][0]["corrected_question"]}

                def save() -> None:
                    path = Path(record["corrected_dataset"])
                    path.write_text(json.dumps(dataset), encoding="utf-8")
                    record["corrected_dataset_sha256"] = suite.evidence.file_sha256(path)
                    record_path.write_text(json.dumps(record), encoding="utf-8")

                def opened(level: int = 50) -> dict:
                    return suite.open_partition_for_evaluation(
                        isolated_suite, fixture.output_root, fixture.vault_root,
                        major_version="v2", suite_identity=reference["suite_identity"], level=level,
                    )

                save()
                after = opened()
                self.assertEqual(dataset, [validation._longmemeval_case(case) for case in after["materials"]["cases"]])
                self.assertNotEqual(before["partition_identity"], after["partition_identity"])
                self.assertNotEqual(before["materials"]["identity"], after["materials"]["identity"])
                self.assertEqual(before["materials"]["cases"][1:], after["materials"]["cases"][1:])
                self.assertEqual(original, sealed_path.read_bytes())
                self.assertEqual(25, len(opened(25)["materials"]["cases"]))
                with self.subTest("dataset hash drift"):
                    Path(record["corrected_dataset"]).write_text("[]", encoding="utf-8")
                    with self.assertRaisesRegex(suite.BlindSuiteError, "摘要漂移"):
                        opened()
                    save()
                with self.subTest("correction must bind the old wording"):
                    record["corrections"][0]["previous_question"] = "another question"
                    save()
                    with self.assertRaisesRegex(suite.BlindSuiteError, "封存原题不一致"):
                        opened()
                    record["corrections"][0]["previous_question"] = first["question"]
                    save()
                with self.subTest("changed answer despite recomputed hash"):
                    dataset[1]["answer"] = "tampered answer"
                    save()
                    with self.assertRaisesRegex(suite.BlindSuiteError, "不得改变原文"):
                        opened()
                dataset[1]["answer"] = before["materials"]["cases"][1]["answer"]
                with self.subTest("unregistered question change"):
                    dataset[1]["question"] += " changed"
                    save()
                    with self.assertRaisesRegex(suite.BlindSuiteError, "不得改变原文"):
                        opened()
                dataset[1]["question"] = before["materials"]["cases"][1]["question"]
                save()
                with self.subTest("missing correction must not silently use old question"):
                    Path(record["corrected_dataset"]).unlink()
                    with self.assertRaisesRegex(suite.BlindSuiteError, "禁止退回旧题"):
                        opened()

    def test_contract_freezes_one_complete_version_suite_before_candidates(self) -> None:
        contract = suite.load_contract(self.suite_root)
        specs = suite._suite_specs(contract)
        self.assertEqual((5, 15, 25, 50), tuple(contract["levels"]))
        self.assertEqual(95, len(specs))
        self.assertEqual(95, len({item["case_id"] for item in specs}))
        self.assertTrue(contract["isolation"]["candidate_inputs_forbidden_during_preparation"])
        self.assertEqual(1, contract["lifecycle"]["active_suites_per_major_version_maximum"])
        self.assertEqual(8, contract["generation"]["max_active"])
        self.assertEqual(15, contract["quality_admission"]["batch_questions_maximum"])
        self.assertEqual("generator", contract["generation"]["role"])
        self.assertEqual("quality_admission", contract["quality_admission"]["role"])
        self.assertNotIn("model", contract["generation"])
        self.assertNotIn("reasoning_effort", contract["generation"])
        self.assertNotIn("model", contract["quality_admission"])
        self.assertNotIn("reasoning_effort", contract["quality_admission"])

    def test_prepare_replaces_only_rejected_case_seals_once_and_resumes_without_work(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            fixture = _PreparationFixture(self.suite_root, Path(temporary), reject_once=True)
            before = fixture.state_path.read_bytes()
            reference = fixture.prepare()
            self.assertTrue(reference["passed"])
            self.assertEqual(96, fixture.generator_calls)
            self.assertEqual(8, fixture.admission_calls)
            self.assertEqual(before, fixture.state_path.read_bytes())

            receipt_path = fixture.output_root / "blind-suite" / "v2" / "suite-receipt.json"
            receipt = json.loads(receipt_path.read_text(encoding="utf-8"))
            self.assertEqual(95, receipt["questions"])
            self.assertEqual(1, receipt["replacement_rounds"][1]["generated_count"])
            self.assertEqual(94, receipt["replacement_rounds"][1]["preserved_count"])
            self.assertEqual(1, receipt["replacement_rounds"][1]["accepted_count"])
            self.assertEqual(0, receipt["quality_admission"]["rejected_count"])
            self.assertEqual(0, receipt["candidate_executions"])
            self.assertEqual(0, receipt["baseline_executions"])

            sealed_path = fixture.vault_root / "v2" / reference["suite_identity"] / "suite.json"
            sealed = json.loads(sealed_path.read_text(encoding="utf-8"))
            self.assertEqual(95, len(sealed["cases"]))
            self.assertEqual(95, len(sealed["slot_certificates"]))
            self.assertIn("question", sealed["cases"][0])
            self._assert_no_raw_content(fixture.output_root)

            calls = (fixture.generator_calls, fixture.admission_calls)
            with mock.patch.object(suite, "_load_current_admission_qualification", return_value=fixture.qualification), \
                    mock.patch.object(suite, "_preparation_dependencies", return_value=fixture.dependencies), \
                    mock.patch.object(suite, "_validate_suite_case", side_effect=fixture._validate_case):
                reused = suite.resume_by_plan_identity(self.suite_root, fixture.output_root, reference["plan_identity"])
            self.assertTrue(reused["reused"])
            self.assertEqual(0, reused["model_calls"])
            self.assertEqual(0, reused["product_executions"])
            self.assertEqual(calls, (fixture.generator_calls, fixture.admission_calls))
            self.assertEqual(before, fixture.state_path.read_bytes())

            with mock.patch.object(suite, "_validate_suite_case", side_effect=fixture._validate_case):
                opened = suite.open_partition_for_evaluation(
                    self.suite_root, fixture.output_root, fixture.vault_root,
                    major_version="v2", suite_identity=reference["suite_identity"], level=5,
                )
            self.assertEqual(5, len(opened["materials"]["cases"]))
            with self.assertRaises(suite.BlindSuiteError):
                suite.open_partition_for_evaluation(
                    self.suite_root, fixture.output_root, fixture.vault_root,
                    major_version="v3", suite_identity=reference["suite_identity"], level=5,
                )
            with self.assertRaises(suite.BlindSuiteError):
                fixture.prepare(seed="different-version-seed-12345")

            retired = suite.retire(
                self.suite_root, fixture.output_root, fixture.vault_root,
                major_version="v2", suite_identity=reference["suite_identity"],
            )
            self.assertEqual("retired", retired["status"])
            with self.assertRaises(suite.BlindSuiteError):
                suite.open_partition_for_evaluation(
                    self.suite_root, fixture.output_root, fixture.vault_root,
                    major_version="v2", suite_identity=reference["suite_identity"], level=5,
                )

    def test_current_cli_has_only_version_suite_production_path(self) -> None:
        source = (self.suite_root / "kernel_iteration_run.py").read_text(encoding="utf-8")
        self.assertNotIn("--blind-gate-config", source)
        self.assertNotIn("--blind-gate-plan-identity", source)
        self.assertIn("--blind-suite-prepare", source)
        self.assertIn("--blind-suite-evaluation-batch", source)
        self.assertNotIn("--blind-suite-previous-adjudication", source)
        self.assertNotIn("--blind-suite-process-budget", source)
        self.assertIn("--blind-suite-qualify-admission", source)
        self.assertIn("blind_suite.prepare", source)
        self.assertIn("blind_suite.run_partition", source)

    def test_process_wall_is_diagnostic_only(self) -> None:
        contract = suite.load_contract(self.suite_root)
        self.assertEqual(
            {"measurement": "partition-wall-seconds", "decision": "diagnostic-only"},
            contract["execution"]["evaluation_process_observation"],
        )
        source = Path(suite.__file__).read_text(encoding="utf-8")
        self.assertNotIn("process_passed", source)
        self.assertNotIn("evaluation-process-rejected", source)

    def test_measurement_observer_and_scorer_have_independent_identities(self) -> None:
        import kernel_iteration_blind_gate as evaluator

        roles = suite._measurement_role_identities(evaluator)
        self.assertEqual({"observer", "scorer"}, set(roles))
        self.assertNotEqual(roles["observer"], roles["scorer"])

    def test_active_suite_depends_on_selected_external_intelligence_not_legacy_codex_receipts(self) -> None:
        source = Path(suite.__file__).read_text(encoding="utf-8")
        validation_source = Path(validation.__file__).read_text(encoding="utf-8")
        self.assertNotIn("kernel_iteration_reader_reliability", source)
        self.assertNotIn("kernel_iteration_evaluator_reliability", source)
        self.assertNotIn('long_root / "codex_app_server.py"', source)
        self.assertNotIn('long_root / "codex_app_server.py"', validation_source)
        self.assertNotIn("gpt-5.6-terra", source)
        self.assertIn("external-intelligence-reader-role", source)
        self.assertIn("selected-provider-adapter", source)
        self.assertNotIn("evidence.calibrate_runtime", source)
        self.assertNotIn('"runtime-calibration"', source)

    def test_exhausted_reader_budget_is_not_attributed_to_the_kernel(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            run_root = Path(temporary)
            case_id = "budget-exhausted"
            question = run_root / "questions" / case_id
            question.mkdir(parents=True)
            (question / "diagnostic.json").write_text(json.dumps({
                "correct": False,
                "first_observed_gap": "target_evidence_not_read",
                "evidence_coverage": {
                    "active_reader_observation": {
                        "unread_expected_best_return_ranks": [8],
                        "read_limit": 8,
                        "read_units_used": 8,
                        "tool_call_limit": 12,
                        "tool_calls_used": 12,
                    },
                    "direct_question_retrieval_probe": {"all_expected_returned": False},
                },
            }) + "\n", encoding="utf-8")
            runtime = {
                "external_intelligence": {
                    "driver": "opencode-server/v1", "provider": "opencode-go",
                    "selection_sha256": "a" * 64,
                    "roles": {"reader": {"model": "reader", "reasoning_effort": "xhigh"}},
                },
                "protocol_value": {"reader": {"model": "reader", "reasoning_effort": "xhigh"}},
            }
            execution = {
                "run_root": str(run_root),
                "observation": {
                    "fact_delivery": {
                        "missing_questions": 1,
                        "by_first_observed_gap": {"target_evidence_not_read": 1},
                    },
                    "active_reader_observation": {},
                    "direct_question_retrieval_observation": {},
                },
            }
            result = suite._attribute_partition_answer_failure(
                self.suite_root, run_root, runtime, {"cases": [{"case_id": case_id}]}, execution,
                {"failures": [{"metric": "final_answer_accuracy"}]},
            )
            self.assertEqual("evaluation-process-failure", result["classification"])
            self.assertEqual("external-reader", result["responsible_boundary"])
            self.assertFalse(suite._is_retryable_reader_process_failure(result))

    def test_reader_skip_is_attributed_to_selected_external_role_without_model_rerun(self) -> None:
        runtime = {
            "external_intelligence": {
                "driver": "opencode-server/v1",
                "provider": "opencode-go",
                "selection_sha256": "a" * 64,
                "roles": {"reader": {"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}},
            },
            "protocol_value": {"reader": {"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}},
        }
        execution = {"observation": {
            "fact_delivery": {
                "missing_questions": 1,
                "by_first_observed_gap": {"target_evidence_not_read": 1},
            },
            "active_reader_observation": {
                "best_rank_within_read_limit": 1,
                "read_capacity_remaining": 1,
                "tool_capacity_remaining": 1,
            },
            "direct_question_retrieval_observation": {
                "direct_question_probe_questions": 0,
                "all_expected_returned": 0,
            },
        }}
        result = suite._attribute_partition_answer_failure(
            self.suite_root, self.suite_root, runtime, {"cases": []}, execution,
            {"failures": [{"metric": "final_answer_accuracy"}]},
        )
        self.assertEqual("evaluation-process-failure", result["classification"])
        self.assertEqual("external-reader", result["responsible_boundary"])
        self.assertEqual(0, result["model_calls"])

    def test_reader_process_failure_is_not_a_candidate_failure(self) -> None:
        absolute = {
            "failures": [
                {"metric": "final_answer_accuracy"},
                {"metric": "fact_delivery_missing"},
                {"metric": "temporal_correctness"},
                {"metric": "retrieval_p95_confirmation_required"},
            ],
            "retrieval_distribution": {"candidate_failure": False},
        }
        attribution = {
            "classification": "evaluation-process-failure",
            "responsible_boundary": "external-reader",
        }
        self.assertEqual(
            ("evaluation-process-error", None),
            suite._partition_failure_disposition(absolute, attribution),
        )
        self.assertEqual(
            ("evaluation-process-error", None),
            suite._partition_failure_disposition(absolute, attribution),
        )
        self.assertEqual(
            "external-intelligence",
            suite._partition_failure_boundary(
                status="evaluation-process-error", passed=False, attribution=attribution,
            ),
        )

    def test_reader_process_recovery_replays_only_invalid_reader_downstream(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary) / "public"
            scratch = Path(temporary) / "scratch"
            run_root = scratch / "candidate"
            root.mkdir(parents=True)
            question = run_root / "questions" / "private-case"
            question.mkdir(parents=True)
            for name in (
                "report.json", "hypotheses.jsonl", "official-evaluation.jsonl", "diagnostics.jsonl",
                "diagnostic-summary.json", "checkpoint-manifest.json", "submission.zip",
            ):
                (run_root / name).parent.mkdir(parents=True, exist_ok=True)
                (run_root / name).write_text("{}\n", encoding="utf-8")
            (question / "reader").mkdir()
            (question / "judge").mkdir()
            for name in ("result.json", "retrieval.json", "answer.json", "diagnostic.json"):
                (question / name).write_text("{}\n", encoding="utf-8")
            (question / "reader" / "output.json").write_text("{}\n", encoding="utf-8")
            (question / "judge" / "output.json").write_text("{}\n", encoding="utf-8")
            (question / "semantic-proof.json").write_text("{}\n", encoding="utf-8")
            (question / "diagnostic.json").write_text(json.dumps({
                "correct": False,
                "first_observed_gap": "target_evidence_not_read",
                "evidence_coverage": {
                    "active_reader_observation": {
                        "unread_expected_best_return_ranks": [8],
                        "read_limit": 8,
                        "read_units_used": 7,
                        "tool_call_limit": 12,
                        "tool_calls_used": 11,
                    },
                    "direct_question_retrieval_probe": {"all_expected_returned": False},
                },
            }) + "\n", encoding="utf-8")
            plan = {"identity": "1" * 64}
            execution = {
                "run_root": str(run_root),
                "report_sha256": "2" * 64,
                "checkpoint_sha256": "3" * 64,
                "diagnostic_summary_sha256": "4" * 64,
            }
            attribution = {
                "classification": "evaluation-process-failure",
                "reason": "external-reader-skipped-target-returned-within-read-budget",
                "responsible_boundary": "external-reader",
                "mechanical_observation": {"questions": 1},
            }
            recovery = suite._start_reader_process_recovery(
                root, scratch, plan, {"cases": [{"case_id": "private-case"}]}, execution, attribution,
            )
            self.assertEqual("invalidated", recovery["status"])
            self.assertTrue((question / "semantic-proof.json").is_file())
            self.assertFalse((question / "reader").exists())
            self.assertFalse((question / "result.json").exists())
            public = (root / "reader-process-recovery.json").read_text(encoding="utf-8")
            self.assertNotIn("private-case", public)
            self.assertIn("private-case", (scratch / "reader-process-recovery-private.json").read_text(encoding="utf-8"))

            for name in ("report.json", "diagnostic-summary.json", "checkpoint-manifest.json"):
                (run_root / name).write_text("{\"recovered\":true}\n", encoding="utf-8")
            completed = suite._complete_reader_process_recovery(
                root,
                plan,
                recovery,
                {
                    "report_sha256": "5" * 64,
                    "checkpoint_sha256": "6" * 64,
                    "diagnostic_summary_sha256": "7" * 64,
                },
            )
            self.assertEqual("completed", completed["status"])
            self.assertEqual(1, completed["affected_questions"])

    def test_mixed_reader_selection_misses_are_one_process_failure_and_unknown_gaps_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            run_root = Path(temporary)
            cases = [{"case_id": "unread"}, {"case_id": "search-choice"}]
            diagnostics = {
                "unread": {
                    "correct": False,
                    "first_observed_gap": "target_evidence_not_read",
                    "evidence_coverage": {
                        "active_reader_observation": {
                            "unread_expected_best_return_ranks": [4],
                            "read_limit": 8,
                            "read_units_used": 7,
                            "tool_call_limit": 12,
                            "tool_calls_used": 11,
                        },
                    },
                },
                "search-choice": {
                    "correct": False,
                    "first_observed_gap": "target_evidence_not_search_returned",
                    "evidence_coverage": {
                        "direct_question_retrieval_probe": {"all_expected_returned": True},
                    },
                },
            }
            for case_id, diagnostic in diagnostics.items():
                question = run_root / "questions" / case_id
                question.mkdir(parents=True)
                (question / "diagnostic.json").write_text(json.dumps(diagnostic) + "\n", encoding="utf-8")
            runtime = {
                "external_intelligence": {
                    "driver": "opencode-server/v1",
                    "provider": "opencode-go",
                    "selection_sha256": "a" * 64,
                    "roles": {"reader": {"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}},
                },
                "protocol_value": {"reader": {"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}},
            }
            execution = {
                "run_root": str(run_root),
                "observation": {
                    "fact_delivery": {
                        "missing_questions": 2,
                        "by_first_observed_gap": {
                            "target_evidence_not_read": 1,
                            "target_evidence_not_search_returned": 1,
                        },
                    },
                    "active_reader_observation": {},
                    "direct_question_retrieval_observation": {},
                },
            }
            result = suite._attribute_partition_answer_failure(
                self.suite_root, run_root, runtime, {"cases": cases}, execution,
                {"failures": [{"metric": "final_answer_accuracy"}]},
            )
            self.assertEqual("evaluation-process-failure", result["classification"])
            self.assertEqual("external-reader-mixed-search-and-read-selection-misses", result["reason"])
            self.assertEqual(2, result["mechanical_observation"]["questions"])
            self.assertCountEqual(
                ["unread", "search-choice"],
                suite._reader_process_recovery_case_ids({"cases": cases}, run_root, result["reason"]),
            )
            self.assertTrue(suite._is_retryable_reader_process_failure(result))

            diagnostics["search-choice"]["evidence_coverage"]["direct_question_retrieval_probe"]["all_expected_returned"] = False
            (run_root / "questions" / "search-choice" / "diagnostic.json").write_text(
                json.dumps(diagnostics["search-choice"]) + "\n", encoding="utf-8",
            )
            rejected = suite._attribute_partition_answer_failure(
                self.suite_root, run_root, runtime, {"cases": cases}, execution,
                {"failures": [{"metric": "final_answer_accuracy"}]},
            )
            self.assertEqual("unresolved-failure", rejected["classification"])
            self.assertEqual(
                ("unresolved-error", None),
                suite._partition_failure_disposition(
                    {"failures": [{"metric": "final_answer_accuracy"}]}, rejected,
                ),
            )
            self.assertFalse(suite._is_retryable_reader_process_failure(rejected))

    def test_preparation_identity_has_no_candidate_or_git_dependency(self) -> None:
        contract = suite.load_contract(self.suite_root)
        validation_contract = validation.load_validation_contract(self.suite_root)
        runtime = {"external_intelligence": {
            "driver": "codex-app-server/v1",
            "provider": "openai-codex",
            "selection_sha256": "8" * 64,
            "binary": Path(__file__),
            "credential_file": Path(__file__),
            "roles": {
                "generator": {"model": "generator-model", "reasoning_effort": "xhigh"},
                "quality_admission": {"model": "admission-model", "reasoning_effort": "medium"},
            },
        }}
        qualification = {"identity": "9" * 64}
        dependencies = suite._preparation_dependencies(self.suite_root, contract, validation_contract, runtime, qualification)
        self.assertFalse(any("candidate" in name or "git" in name for name in dependencies))
        plan = suite._plan_content("v2", contract, dependencies, "stable-version-seed-12345")
        self.assertIsNone(plan["candidate_identity"])
        self.assertIsNone(plan["candidate_output"])

    def test_preparation_role_identity_changes_without_business_controller_changes(self) -> None:
        contract = suite.load_contract(self.suite_root)
        runtime = {"external_intelligence": {
            "driver": "fixture-driver/v1",
            "provider": "fixture-provider",
            "selection_sha256": "1" * 64,
            "roles": {
                "generator": {"model": "model-a", "reasoning_effort": "xhigh"},
                "quality_admission": {"model": "model-a", "reasoning_effort": "medium"},
            },
        }}
        generator = suite._effective_role_settings(contract, runtime, "generator")
        admission = suite._effective_role_settings(contract, runtime, "quality_admission")
        self.assertEqual("model-a", generator["model"])
        self.assertEqual("xhigh", generator["reasoning_effort"])
        self.assertEqual("model-a", admission["model"])
        self.assertEqual("medium", admission["reasoning_effort"])
        self.assertEqual("generator", generator["role"])
        self.assertEqual("quality_admission", admission["role"])

    def test_execution_changes_do_not_invalidate_suite_preparation_and_frozen_contract_opens(self) -> None:
        contract = suite.load_contract(self.suite_root)
        changed = json.loads(json.dumps(contract))
        changed["execution"]["absolute_gate"]["read_limit"] = 7
        self.assertEqual(suite._preparation_contract_identity(contract), suite._preparation_contract_identity(changed))
        self.assertNotEqual(contract["identity"], suite.evidence.canonical_sha256({key: value for key, value in changed.items() if key != "identity"}))

    def test_incomplete_admission_preserves_slots_and_resume_only_regenerates_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            fixture = _PreparationFixture(self.suite_root, Path(temporary), reject_once=False, reject_attempts=3)
            first = fixture.prepare()
            self.assertFalse(first["passed"])
            self.assertEqual("quality-admission-incomplete-resume-rejected-or-missing-slots", first["status"])
            self.assertEqual(97, fixture.generator_calls)
            scratch = fixture.vault_root / "v2" / ".preparing" / first["plan_identity"]
            self.assertTrue((scratch / "preparation-state.json").is_file())
            accepted_certificate = scratch / "slots" / "vs-c002" / "certificate.json"
            certificate_identity = json.loads(accepted_certificate.read_text(encoding="utf-8"))["identity"]
            fixture.reject_attempts = 0
            with fixture.patches():
                second = suite.prepare(
                    self.suite_root, fixture.output_root, fixture.vault_root,
                    fixture.execution_config, fixture.state_path,
                    major_version="v2", plan_identity=first["plan_identity"], resume=True,
                    invokers=fixture.invokers,
                )
            self.assertTrue(second["passed"])
            self.assertEqual(98, fixture.generator_calls)
            sealed = json.loads((fixture.vault_root / "v2" / second["suite_identity"] / "suite.json").read_text(encoding="utf-8"))
            by_slot = {item["slot_id"]: item["identity"] for item in sealed["slot_certificates"]}
            self.assertEqual(certificate_identity, by_slot["vs-c002"])

    def test_sealed_suite_uses_frozen_contract_snapshot(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            fixture = _PreparationFixture(self.suite_root, Path(temporary), reject_once=False)
            reference = fixture.prepare()
            with mock.patch.object(suite, "load_contract", side_effect=suite.BlindSuiteError("current contract changed")), \
                    mock.patch.object(suite, "_validate_suite_case", side_effect=fixture._validate_case):
                opened = suite.open_partition_for_evaluation(
                    self.suite_root, fixture.output_root, fixture.vault_root,
                    major_version="v2", suite_identity=reference["suite_identity"], level=5,
                )
            self.assertEqual(5, len(opened["materials"]["cases"]))

    def test_evaluation_batch_requires_only_the_frozen_candidate(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            candidate = root / "candidate.json"
            candidate.write_text('{"kind":"v3-candidate"}\n', encoding="utf-8")
            candidate_config = root / "candidate-execution.json"
            candidate_config.write_text('{"config":"candidate"}\n', encoding="utf-8")
            candidate_freeze = root / "candidate-freeze.json"
            candidate_freeze.write_text(json.dumps({"identity": "5" * 64}) + "\n", encoding="utf-8")
            freeze_content = {
                "schema": suite.EVALUATION_FREEZE_SCHEMA,
                "major_version": "v3",
                "suite_identity": "8" * 64,
                "candidate_subject_identity": "3" * 64,
                "source_freezes": [
                    {"role": "candidate", "path": str(candidate_freeze), "sha256": suite.evidence.file_sha256(candidate_freeze), "identity": "5" * 64},
                ],
            }
            freeze = {**freeze_content, "identity": suite.evidence.canonical_sha256(freeze_content)}
            freeze_path = root / "freeze.json"
            freeze_path.write_text(json.dumps(freeze) + "\n", encoding="utf-8")
            content = {
                "schema": suite.EVALUATION_BATCH_SCHEMA,
                "major_version": "v3",
                "suite_identity": "8" * 64,
                "candidate": {
                    "subject_manifest": str(candidate), "subject_manifest_sha256": suite.evidence.file_sha256(candidate),
                    "subject_identity": "3" * 64,
                    "execution_config": str(candidate_config), "execution_config_sha256": suite.evidence.file_sha256(candidate_config),
                },
                "freeze_receipt": {"path": str(freeze_path), "sha256": suite.evidence.file_sha256(freeze_path), "identity": freeze["identity"]},
            }
            batch = {**content, "identity": suite.evidence.canonical_sha256(content)}
            path = root / "batch.json"
            path.write_text(json.dumps(batch) + "\n", encoding="utf-8")
            loaded = suite.load_evaluation_batch(path, "v3", "8" * 64)
            self.assertEqual("3" * 64, loaded["candidate"]["subject_identity"])
            contract = suite.load_contract(self.suite_root)
            level = suite.level_contract(contract, 5)
            self.assertNotIn("v0", json.dumps(contract).lower())
            self.assertNotIn("v0", json.dumps(level).lower())
            self.assertNotIn("relative_baseline_gate", level)

            freeze["candidate_subject_identity"] = "4" * 64
            frozen_content = {key: item for key, item in freeze.items() if key != "identity"}
            freeze["identity"] = suite.evidence.canonical_sha256(frozen_content)
            freeze_path.write_text(json.dumps(freeze) + "\n", encoding="utf-8")
            content["freeze_receipt"] = {"path": str(freeze_path), "sha256": suite.evidence.file_sha256(freeze_path), "identity": freeze["identity"]}
            changed = {**content, "identity": suite.evidence.canonical_sha256(content)}
            path.write_text(json.dumps(changed) + "\n", encoding="utf-8")
            with self.assertRaisesRegex(suite.BlindSuiteError, "candidate subject"):
                suite.load_evaluation_batch(path, "v3", "8" * 64)

    def test_evaluation_subject_accepts_only_exact_frozen_contract_subject(self) -> None:
        comparison = suite.evidence.load_contract(self.suite_root)
        baseline = suite.evidence.select_subject(comparison, "v0")
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "baseline-subject.json"
            path.write_text(json.dumps(baseline) + "\n", encoding="utf-8")
            loaded = suite._load_evaluation_subject(comparison, path)
            self.assertEqual("evaluation-baseline", loaded["role"])
            self.assertEqual(baseline["identity"], loaded["identity"])

            tampered = json.loads(json.dumps(baseline))
            tampered["content"]["formal_evaluation_baseline"] = False
            path.write_text(json.dumps(tampered) + "\n", encoding="utf-8")
            with self.assertRaisesRegex(suite.BlindSuiteError, "封存内容漂移"):
                suite._load_evaluation_subject(comparison, path)

    def test_failed_previous_partition_cannot_be_overridden(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            suite_identity = "1" * 64
            candidate_identity = "2" * 64
            previous_plan_identity = "3" * 64
            root = output / "blind-suite-runs" / suite_identity / candidate_identity / previous_plan_identity
            root.mkdir(parents=True)
            (root / "plan.json").write_text(json.dumps({
                "schema": suite.EXECUTION_PLAN_SCHEMA,
                "suite_identity": suite_identity,
                "candidate_subject_identity": candidate_identity,
                "level": 5,
            }) + "\n", encoding="utf-8")
            result_content = {
                "schema": suite.EXECUTION_RESULT_SCHEMA,
                "plan_identity": previous_plan_identity,
                "status": "candidate-rejected",
                "passed": False,
                "candidate_decision": False,
                "baseline_execution": None,
                "absolute_decision": {"passed": False},
                "formal_state_written": False,
                "contains_reversible_question_answer_evidence_or_case_ids": False,
            }
            result = {**result_content, "identity": suite.evidence.canonical_sha256(result_content)}
            (root / "result.json").write_text(json.dumps(result) + "\n", encoding="utf-8")
            contract = suite.level_contract(suite.load_contract(self.suite_root), 15)
            with self.assertRaisesRegex(suite.BlindSuiteError, "必须从 5 题重新开始"):
                suite._previous_partition_result(
                    output, suite_identity, candidate_identity, contract, previous_plan_identity,
                )

    def test_previous_partition_can_be_rejudged_from_immutable_candidate_evidence(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            suite_identity = "1" * 64
            candidate_identity = "2" * 64
            previous_plan_identity = "3" * 64
            root = output / "blind-suite-runs" / suite_identity / candidate_identity / previous_plan_identity
            root.mkdir(parents=True)
            (root / "plan.json").write_text(json.dumps({
                "schema": suite.EXECUTION_PLAN_SCHEMA,
                "suite_identity": suite_identity,
                "candidate_subject_identity": candidate_identity,
                "level": 5,
            }) + "\n", encoding="utf-8")
            observation = {
                "questions": 5,
                "fact_delivery": {"complete": True, "missing_questions": 0},
                "final_answer_accuracy": 1.0,
                "temporal_correctness": 1.0,
                "conflict_correctness": 1.0,
                "latency": {"kernel_call_latency": {"p95_ms": 10.0}},
                "resources": {"semantic_input_tokens": 10, "ownward_data_bytes": 20},
                "codex": {"calls": 0},
            }
            result_content = {
                "schema": suite.EXECUTION_RESULT_SCHEMA,
                "plan_identity": previous_plan_identity,
                "status": "candidate-rejected",
                "passed": False,
                "candidate_decision": False,
                "candidate_execution": observation,
                "formal_state_written": False,
                "contains_reversible_question_answer_evidence_or_case_ids": False,
            }
            result = {**result_content, "identity": suite.evidence.canonical_sha256(result_content)}
            (root / "result.json").write_text(json.dumps(result) + "\n", encoding="utf-8")
            contract = suite.level_contract(suite.load_contract(self.suite_root), 15)
            with mock.patch("kernel_iteration_blind_gate._absolute_decision", return_value={"passed": True}):
                decision = suite._previous_partition_result(
                    output, suite_identity, candidate_identity, contract, previous_plan_identity,
                    previous_policy={"identity": "4" * 64},
                )
            self.assertEqual({"result_identity": result["identity"], "rejudged": True}, decision)

    def test_execution_scratch_is_short_suite_bound_and_exactly_cleaned(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            runs = Path(temporary) / ("persistent-runs-" + "x" * 80)
            suite_identity = "7" * 64
            plan_identity = "8" * 64
            path = suite._execution_scratch_path(runs, suite_identity, plan_identity)
            other = suite._execution_scratch_path(runs, "6" * 64, plan_identity)
            self.assertNotEqual(path, other)
            self.assertEqual("kvs", path.parent.name)
            old = runs / "kernel-version-blind-suite" / suite_identity / plan_identity
            self.assertGreater(len(str(old)) - len(str(path)), 60)
            path.mkdir(parents=True)
            (path / "private.json").write_text("{}\n", encoding="utf-8")
            with self.assertRaisesRegex(suite.BlindSuiteError, "之外"):
                suite._destroy_execution_scratch(path, runs, "6" * 64, plan_identity)
            suite._finalize_execution_scratch(
                path, runs, suite_identity, plan_identity, passed=False,
            )
            self.assertTrue(path.exists())
            self.assertTrue((path / "private.json").is_file())
            self.assertTrue((path / "failed-batch-retention.json").is_file())

            replacement_plan = "9" * 64
            replacement = suite._execution_scratch_path(runs, suite_identity, replacement_plan)
            replacement.mkdir(parents=True)
            (replacement / "private.json").write_text("{}\n", encoding="utf-8")
            suite._finalize_execution_scratch(
                replacement, runs, suite_identity, replacement_plan, passed=False,
            )
            self.assertFalse(path.exists())
            self.assertTrue(replacement.exists())
            suite._finalize_execution_scratch(
                replacement, runs, suite_identity, replacement_plan, passed=True,
            )
            self.assertFalse(replacement.exists())

    def test_public_suite_evidence_has_no_v0_baseline_assumption(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            fixture = _PreparationFixture(self.suite_root, Path(temporary), reject_once=False)
            fixture.prepare()
            receipt = json.loads((fixture.output_root / "blind-suite" / "v2" / "suite-receipt.json").read_text(encoding="utf-8"))
            self.assertNotIn("v0", json.dumps(receipt).lower())

    def _assert_no_raw_content(self, root: Path) -> None:
        forbidden = {"question", "answer", "case_id", "sessions", "truth_claims"}

        def visit(value: object) -> None:
            if isinstance(value, dict):
                self.assertTrue(forbidden.isdisjoint(value))
                for item in value.values():
                    visit(item)
            elif isinstance(value, list):
                for item in value:
                    visit(item)

        for path in root.rglob("*.json"):
            visit(json.loads(path.read_text(encoding="utf-8")))


    def test_offline_rejudgment_preserves_source_and_executes_nothing(self) -> None:
        repository = self.suite_root.parents[2]
        (repository / ".tmp").mkdir(exist_ok=True)
        with tempfile.TemporaryDirectory(dir=repository / ".tmp") as temporary:
            output = Path(temporary)
            observation = {
                "questions": 5,
                "fact_delivery": {"complete": True, "missing_questions": 0},
                "final_answer_accuracy": 1.0,
                "temporal_correctness": 1.0,
                "conflict_correctness": 1.0,
                "latency": {"kernel_call_latency": {"p95_ms": 10.0}},
                "resources": {"semantic_input_tokens": 10, "ownward_data_bytes": 20},
                "codex": {"calls": 0},
            }
            content = {
                "schema": suite.EXECUTION_RESULT_SCHEMA,
                "plan_identity": "1" * 64,
                "suite_identity": "2" * 64,
                "candidate_subject_identity": "3" * 64,
                "major_version": "v2",
                "level": 5,
                "candidate_execution": observation,
                "formal_state_written": False,
                "contains_reversible_question_answer_evidence_or_case_ids": False,
            }
            source = {**content, "identity": suite.evidence.canonical_sha256(content)}
            source_path = output / "source" / "result.json"
            suite.evidence.atomic_json(source_path, source)
            before = source_path.read_bytes()
            policy = {"identity": "4" * 64}
            with (
                mock.patch.object(suite, "load_contract", return_value={}),
                mock.patch.object(suite, "level_contract", return_value=policy),
                mock.patch("kernel_iteration_blind_gate._absolute_decision", return_value={"passed": True}),
            ):
                result = suite.rejudge_partition(self.suite_root, output, source_path)
            self.assertTrue(result["passed"])
            self.assertEqual(0, result["model_calls"])
            self.assertEqual(0, result["product_executions"])
            self.assertEqual(before, source_path.read_bytes())
            self.assertNotEqual(source_path.resolve(), Path(result["result"]).resolve())


class _PreparationFixture:
    def __init__(self, suite_root: Path, root: Path, *, reject_once: bool, reject_attempts: int | None = None) -> None:
        self.suite_root = suite_root
        self.output_root = root / "public"
        self.vault_root = root / "vault"
        self.state_path = root / "state.json"
        self.state_path.write_bytes(b'{"immutable":true}\n')
        self.codex_binary = root / "codex.exe"
        self.codex_binary.write_bytes(b"fixture-codex")
        self.auth_file = root / "auth.json"
        self.auth_file.write_text("{}\n", encoding="utf-8")
        self.execution_config = root / "execution.json"
        self.execution_config.write_text(json.dumps({
            "schema": "ownward.acceptance-execution/v3",
            "community": {
                "codex_binary": str(self.codex_binary),
                "codex_auth_file": str(self.auth_file),
                "protocol": str(Path(__file__).resolve().parent / "fixtures/kernel_iteration_v2/protocol.json"),
            },
        }) + "\n", encoding="utf-8")
        self.contract = suite.load_contract(suite_root)
        self.spec_by_id = {item["case_id"]: item for item in suite._suite_specs(self.contract)}
        self.required_checks = list(validation.load_validation_contract(suite_root)["blind"]["quality_admission"]["required_checks"])
        self.dependencies = {
            "suite-contract": self.contract["identity"],
            "generator": "1" * 64,
            "quality-admission": "2" * 64,
            "controller": "3" * 64,
            "codex-executor": "4" * 64,
        }
        self.qualification = {"identity": "9" * 64, "passed": True}
        self.reject_once = reject_once
        self.reject_attempts = 1 if reject_once else (reject_attempts or 0)
        self.rejected = False
        self.generator_calls = 0
        self.admission_calls = 0
        self.lock = threading.Lock()
        self.invokers = [self._invoke for _ in range(8)]

    def prepare(self, *, seed: str = "version-suite-fixture-seed-12345") -> dict[str, object]:
        with self.patches():
            return suite.prepare(
                self.suite_root, self.output_root, self.vault_root,
                self.execution_config, self.state_path,
                major_version="v2", seed=seed, invokers=self.invokers,
            )

    def patches(self):
        return _PatchStack((
            mock.patch.object(suite, "_load_current_admission_qualification", return_value=self.qualification),
            mock.patch.object(suite, "_preparation_dependencies", return_value=self.dependencies),
            mock.patch.object(suite, "_implementation_identity", return_value={
                "generator": "a" * 64, "quality-admission": "b" * 64,
                "controller": "c" * 64, "execution-controller": "d" * 64,
            }),
            mock.patch.object(suite, "_validate_generated_case", side_effect=self._validate_generated),
            mock.patch.object(suite, "_validate_suite_case", side_effect=self._validate_case),
            mock.patch.object(suite, "_validate_material_isolation"),
            mock.patch.object(suite, "_admission_prompt", return_value="admit-only-current-generated-slots"),
            mock.patch.object(validation, "_admission_review_materials", side_effect=lambda materials, generated: materials),
        ))

    def _invoke(self, **kwargs: object) -> tuple[dict[str, object], dict[str, object]]:
        role = str(kwargs["role"])
        if role == "generator":
            case_id = Path(kwargs["stage"]).name
            with self.lock:
                self.generator_calls += 1
            return {"case": {"case_id": case_id}}, self._usage()
        case_ids = kwargs["schema"]["properties"]["assessments"]["items"]["properties"]["case_id"]["enum"]
        with self.lock:
            self.admission_calls += 1
            reject = self.reject_attempts > 0 and "vs-c001" in case_ids
            if reject:
                self.reject_attempts -= 1
                self.rejected = True
        assessments = []
        for case_id in case_ids:
            checks = {name: True for name in self.required_checks}
            if reject and case_id == "vs-c001":
                checks[self.required_checks[0]] = False
            assessments.append({"case_id": case_id, "checks": checks})
        return {"assessments": assessments}, self._usage()

    def _validate_generated(self, output: dict[str, object], spec: dict[str, object], _contract: dict[str, object]) -> dict[str, object]:
        self.assert_equal(output["case"]["case_id"], spec["case_id"])
        sessions = [
            {
                "session_id": f"{spec['case_id']}-s{index:02d}",
                "date": f"2035-01-{index:02d}",
                "turns": [{"role": "user", "content": f"Independent fact {spec['case_id']} {index}."}],
            }
            for index in range(1, int(spec["session_count"]) + 1)
        ]
        return {
            "case_id": spec["case_id"],
            "coverage": spec["primary"],
            "question_type": "fixture",
            "question_date": "2035-02-01",
            "question": f"Which independent result belongs to {spec['case_id']}?",
            "answer": f"result-{spec['case_id']}",
            "answer_session_ids": [sessions[0]["session_id"]],
            "stale_session_ids": [],
            "distractor_session_ids": [sessions[-2]["session_id"], sessions[-1]["session_id"]],
            "truth_claims": [{"claim": f"result-{spec['case_id']}", "evidence_session_ids": [sessions[0]["session_id"]]}],
            "sessions": sessions,
            "suite_profile": dict(spec),
            "_mechanical_admission_proof": {"schema": "ownward.kernel-iteration-blind-mechanical-admission-proof/v1"},
        }

    @staticmethod
    def _validate_case(case: dict[str, object]) -> None:
        profile = case["suite_profile"]
        if case["case_id"] != profile["case_id"] or len(case["sessions"]) != profile["session_count"]:
            raise suite.BlindSuiteError("fixture case/profile mismatch")

    @staticmethod
    def assert_equal(left: object, right: object) -> None:
        if left != right:
            raise suite.BlindSuiteError("fixture generator identity mismatch")

    @staticmethod
    def _usage() -> dict[str, object]:
        return {
            "input_tokens": 10, "cached_input_tokens": 0, "output_tokens": 5,
            "reasoning_output_tokens": 1, "calls": 1, "attempts": 1,
            "retries": 0, "rate_limit_events": 0, "interrupted_attempts": 0,
            "wall_seconds": 0.01, "elapsed_seconds": 0.01,
        }


class _PatchStack:
    def __init__(self, patches: tuple[object, ...]) -> None:
        self.patches = patches

    def __enter__(self) -> "_PatchStack":
        for patch in self.patches:
            patch.start()
        return self

    def __exit__(self, exc_type: object, exc: object, traceback: object) -> None:
        for patch in reversed(self.patches):
            patch.stop()


if __name__ == "__main__":
    unittest.main()
