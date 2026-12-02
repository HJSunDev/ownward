from __future__ import annotations

import copy
import json
import tempfile
import time
from pathlib import Path
import unittest
from unittest import mock

import external_intelligence as subject


def runtime_identity() -> dict[str, object]:
    return subject.RuntimeIdentity(
        driver="test-driver/v1",
        provider="test-provider",
        transport="in-process-test/v1",
        selection_sha256="d" * 64,
        artifact_sha256="a" * 64,
        implementation_sha256="e" * 64,
        credential_locator_sha256="b" * 64,
        max_active=2,
        worker_processes=1,
    ).value()


class ExternalIntelligenceContractTests(unittest.TestCase):
    def test_validation_retry_carries_feedback_without_changing_model_or_budget(self):
        captured = []
        class Transport:
            identity = runtime_identity()
            def invoke(self, **request):
                captured.append(request)
                return {'id': 'wrong' if len(captured) == 1 else 'right'}, {}, {}
            def diagnostics(self):
                return {'rate_limit_observed': False}
        def validate(value):
            if value['id'] != 'right':
                raise subject.ExternalIntelligenceError('id must reference the supplied source')
        with tempfile.TemporaryDirectory() as root:
            output, usage = subject.ExternalIntelligenceExecutor(Transport()).invoke(
                role='semantic-organization', prompt='original', schema={'type': 'object'}, stage=Path(root),
                model='same', effort='medium', timeout_seconds=240, attempts=2, validate=validate)
        self.assertEqual(output['id'], 'right')
        self.assertEqual(usage['attempts'], 2)
        self.assertIn('id must reference', captured[1]['prompt'])
        self.assertIn('wrong', captured[1]['prompt'])
        self.assertEqual(captured[0]['schema'], captured[1]['schema'])
        self.assertEqual(captured[0]['effort'], captured[1]['effort'])

    def test_interrupted_work_is_request_local_and_retry_budget_is_unchanged(self):
        class Transport:
            identity = runtime_identity()
            def invoke(self, **request):
                captured.append(request)
                if len(captured) < 3:
                    error = subject.ExternalIntelligenceTimeout('interrupted')
                    error.working_notes = f'progress {len(captured)}'
                    raise error
                return {'answer': 'done'}, {}, {}
            def diagnostics(self):
                return {'rate_limit_observed': False}
        with tempfile.TemporaryDirectory() as directory:
            captured = []
            executor = subject.ExternalIntelligenceExecutor(Transport())
            arguments = dict(role='reader', prompt='original task', schema={'type': 'object'},
                             model='model', effort='xhigh', timeout_seconds=240, attempts=3,
                             lifecycle=subject.InvocationLifecycle(retrieval_mode='no-tools',
                                 resume_prompt=lambda notes: 'original task\n' + notes))
            _, usage = executor.invoke(stage=Path(directory)/'first', **arguments)
            self.assertEqual(['original task', 'original task\nprogress 1',
                              'original task\nprogress 1\n\nprogress 2'], [r['prompt'] for r in captured])
            self.assertEqual(3, usage['attempts'])
            self.assertTrue(all(r['timeout_seconds'] == 240 and r['effort'] == 'xhigh' for r in captured))
            self.assertTrue((Path(directory)/'first/attempt-001/interrupted-work.json').is_file())
            executor.invoke(stage=Path(directory)/'second', **arguments)
            self.assertEqual('original task', captured[-1]['prompt'])

    def test_ordinary_errors_empty_progress_and_tool_turns_do_not_resume(self):
        for kind in ('ordinary', 'empty', 'tools', 'no-hook'):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as directory:
                captured = []
                class Transport:
                    identity = runtime_identity()
                    def invoke(self, **request):
                        captured.append(request)
                        if len(captured) == 1:
                            error = (subject.ExternalIntelligenceError('failed') if kind == 'ordinary'
                                     else subject.ExternalIntelligenceTimeout('interrupted'))
                            error.working_notes = '' if kind == 'empty' else 'progress'
                            raise error
                        return {'answer': 'done'}, {}, {}
                    def diagnostics(self):
                        return {'rate_limit_observed': False}
                subject.ExternalIntelligenceExecutor(Transport()).invoke(
                    role='reader', prompt='original', schema={'type': 'object'}, stage=Path(directory),
                    model='model', effort='xhigh', timeout_seconds=240, attempts=2,
                    lifecycle=subject.InvocationLifecycle(retrieval_mode='no-tools',
                        dynamic_tools=[] if kind == 'tools' else None,
                        resume_prompt=None if kind == 'no-hook' else lambda _: 'resumed'))
                self.assertEqual(['original', 'original'], [r['prompt'] for r in captured])

    def test_judges_use_xhigh_in_transport_and_checkpoint(self) -> None:
        class Transport:
            identity = runtime_identity()

            def invoke(self, **request):
                captured.append(request)
                return {"answer": "done"}, {}, {}

            def diagnostics(self):
                return {"rate_limit_observed": False}

        for role in ("judge", "quality-admission", "quality_admission", "quality-admission-qualification", "reader", "semantic"):
            with self.subTest(role=role), tempfile.TemporaryDirectory() as directory:
                captured = []
                executor = subject.ExternalIntelligenceExecutor(Transport())
                arguments = dict(role=role, prompt="task", schema={"type": "object"},
                                 stage=Path(directory), model="model", effort="medium", timeout_seconds=10, attempts=1)
                executor.invoke(**arguments)
                expected = "medium" if role in {"reader", "semantic"} else "xhigh"
                self.assertEqual(expected, captured[0]["effort"])
                request = json.loads((Path(directory) / "request.json").read_text())
                self.assertEqual(expected, request["reasoning_effort"])
                executor.invoke(**arguments)
                self.assertEqual(1, len(captured))

    def test_instructions_reach_transport_with_and_without_tools(self) -> None:
        class Transport:
            identity = runtime_identity()

            def invoke(self, **request):
                captured.append(request)
                return {"answer": "done"}, {}, {"transport": "fixture"}

            def diagnostics(self):
                return {"rate_limit_observed": False}

        for with_tools in (False, True):
            with self.subTest(with_tools=with_tools), tempfile.TemporaryDirectory() as directory:
                captured = []
                subject.ExternalIntelligenceExecutor(Transport()).invoke(
                    role="reader", prompt="task", schema={"type": "object"}, stage=Path(directory),
                    model="model", effort="high", timeout_seconds=10, attempts=1,
                    lifecycle=subject.InvocationLifecycle(
                        retrieval_mode="tools/v1" if with_tools else "no-tools",
                        base_instructions="Follow the source evidence contract.",
                        dynamic_tools=[] if with_tools else None,
                        tool_handler=(lambda name, args: {}) if with_tools else None,
                    ),
                )
                self.assertEqual("Follow the source evidence contract.", captured[0]["base_instructions"])
                self.assertEqual(with_tools, "dynamic_tools" in captured[0])

    def test_tool_evidence_survives_timeout_and_is_separate_for_each_attempt(self) -> None:
        calls = []

        def tool(name, arguments):
            calls.append({"tool": name, "arguments": arguments})
            if arguments.get("fail"):
                raise ValueError("read budget exhausted")
            return {"content": "source evidence"}

        class Transport:
            identity = runtime_identity()
            count = 0

            def invoke(self, **request):
                self.count += 1
                request["tool_handler"]("search", {"attempt": self.count})
                trace = request["work_dir"].parent / "active-retrieval.json"
                self_test.assertTrue(trace.is_file())
                if self.count == 1:
                    with self_test.assertRaisesRegex(ValueError, "read budget"):
                        request["tool_handler"]("read", {"fail": True})
                    self_test.assertEqual(2, len(json.loads(trace.read_text())["selection_steps"]))
                    raise subject.ExternalIntelligenceTimeout("model timed out after reading")
                return {"answer": "done"}, {}, {"transport": "fixture"}

            def diagnostics(self):
                return {"rate_limit_observed": False, "transport": "fixture"}

        self_test = self
        with tempfile.TemporaryDirectory() as directory:
            stage = Path(directory)
            subject.ExternalIntelligenceExecutor(Transport()).invoke(
                role="reader", prompt="task", schema={"type": "object"}, stage=stage,
                model="model", effort="high", timeout_seconds=10, attempts=2,
                lifecycle=subject.InvocationLifecycle(
                    retrieval_mode="tools/v1", dynamic_tools=[], tool_handler=tool,
                    reset_attempt=calls.clear, report=lambda: {"selection_steps": list(calls)},
                ),
            )
            first = json.loads((stage / "attempt-001/active-retrieval.json").read_text())
            second = json.loads((stage / "attempt-002/active-retrieval.json").read_text())
            self.assertEqual(2, len(first["selection_steps"]))
            self.assertEqual(1, first["selection_steps"][0]["arguments"]["attempt"])
            self.assertEqual(2, second["selection_steps"][0]["arguments"]["attempt"])

    def test_initial_context_uses_traced_budget_after_reset_and_is_reused_on_resume(self):
        calls, requests = ['old attempt'], []
        def tool(name, args):
            calls.append(name)
            return {'content': 'Original source'}
        def prepare(call):
            self.assertEqual([], calls)
            return str(call('search', {'query': 'original task'}))
        class Transport:
            identity = runtime_identity()
            def invoke(self, **request):
                requests.append(request)
                self_test.assertIn('Original source', request['initial_context'])
                self_test.assertEqual(['search'], calls)
                self_test.assertLessEqual(request['timeout_seconds'], 10)
                self_test.assertEqual('xhigh', request['effort'])
                return {'answer': 'done'}, {}, {}
            def diagnostics(self):
                return {'rate_limit_observed': False}
        self_test = self
        with tempfile.TemporaryDirectory() as directory:
            args = dict(role='reader', prompt='original task', schema={'type':'object'},
                model='unchanged', effort='xhigh', timeout_seconds=10, attempts=1, stage=Path(directory),
                lifecycle=subject.InvocationLifecycle(retrieval_mode='tools/v1', dynamic_tools=[],
                    tool_handler=tool, reset_attempt=calls.clear, prepare_context=prepare,
                    report=lambda: {'steps': list(calls)}))
            executor = subject.ExternalIntelligenceExecutor(Transport())
            executor.invoke(**args)
            executor.invoke(**args)
            self.assertEqual(1, len(requests))
            trace = json.loads((Path(directory)/'attempt-001/active-retrieval.json').read_text())
            self.assertEqual({'steps': ['search']}, trace)

    def test_executor_preserves_role_and_reuses_atomic_checkpoint(self) -> None:
        class Transport:
            def __init__(self) -> None:
                self.calls: list[dict[str, object]] = []

            @property
            def identity(self) -> dict[str, object]:
                return runtime_identity()

            def invoke(self, **request: object):
                self.calls.append(request)
                return {"answer": "stable"}, {"input_tokens": 1, "output_tokens": 1}, {"transport": "fixture"}

            def diagnostics(self) -> dict[str, object]:
                return {"rate_limit_observed": False, "transport": "fixture"}

        with tempfile.TemporaryDirectory() as directory:
            transport = Transport()
            executor = subject.ExternalIntelligenceExecutor(transport)
            arguments = {
                "role": "generator",
                "prompt": "prompt",
                "schema": {"type": "object"},
                "stage": Path(directory) / "stage",
                "model": "model",
                "effort": "high",
                "timeout_seconds": 10,
                "attempts": 1,
            }
            first, _usage = executor.invoke(**arguments)
            second, _reused_usage = executor.invoke(**arguments)
            self.assertEqual(first, second)
            self.assertEqual(1, len(transport.calls))
            request = json.loads((Path(directory) / "stage" / "request.json").read_text(encoding="utf-8"))
            self.assertEqual("generator", request["role"])

    def test_provider_server_failure_resumes_without_losing_failed_attempts(self) -> None:
        class Transport:
            identity = runtime_identity()
            unavailable = True
            calls = 0

            def invoke(self, **request):
                self.calls += 1
                if self.unavailable:
                    raise subject.ExternalIntelligenceError('OpenCode turn failed: {"data":{"statusCode":500}}')
                return {"answer": "stable"}, {}, {"transport": "fixture"}

            def diagnostics(self):
                return {"rate_limit_observed": False, "transport": "fixture"}

        with tempfile.TemporaryDirectory() as directory:
            stage = Path(directory)
            transport = Transport()
            executor = subject.ExternalIntelligenceExecutor(transport)
            arguments = dict(role="reader", prompt="prompt", schema={"type": "object"}, stage=stage,
                             model="model", effort="high", timeout_seconds=10, attempts=3)
            with self.assertRaisesRegex(subject.ExternalIntelligenceError, "after 3 bounded attempts"):
                executor.invoke(**arguments)
            self.assertEqual(3, transport.calls)
            failed = {p.parent.name: p.read_bytes() for p in stage.glob("attempt-*/metadata.json")}
            transport.unavailable = False
            value, _usage = executor.invoke(**arguments)
            self.assertEqual({"answer": "stable"}, value)
            self.assertEqual(4, transport.calls)
            archived = next((stage / "_audit").iterdir())
            self.assertEqual(failed, {p.parent.name: p.read_bytes() for p in archived.glob("attempt-*/metadata.json")})
            executor.invoke(**arguments)
            self.assertEqual(4, transport.calls)
            subject._write_json(stage / "attempt-001/metadata.json", {
                "outcome": "failed", "error_type": "ExternalIntelligenceError",
                "error_message": "OpenCode structured output is not strict JSON",
            })
            self.assertFalse(subject._retryable_failed_attempt(stage / "attempt-001"))

    def test_request_identity_binds_runtime_role_and_tools_without_credentials(self) -> None:
        identity, request = subject.request_identity(
            role="reader",
            prompt="prompt",
            schema={"type": "object"},
            model="model",
            effort="high",
            retrieval_mode="tools/v1",
            tool_manifest_identity="c" * 64,
            base_instructions="instructions",
            timeout_seconds=120,
            maximum_attempts=3,
            runtime_identity=runtime_identity(),
        )
        self.assertEqual(identity, request["identity"])
        self.assertEqual(subject.REQUEST_SCHEMA, request["schema"])
        self.assertEqual("reader", request["role"])
        self.assertEqual("instructions", request["base_instructions"])
        self.assertEqual(120, request["timeout_seconds"])
        self.assertEqual(3, request["maximum_attempts"])
        self.assertFalse(request["runtime_identity"]["credential_content_read"])
        changed = runtime_identity()
        changed["driver"] = "other-driver/v1"
        changed_identity, _ = subject.request_identity(
            role="reader",
            prompt="prompt",
            schema={"type": "object"},
            model="model",
            effort="high",
            retrieval_mode="tools/v1",
            tool_manifest_identity="c" * 64,
            base_instructions="instructions",
            timeout_seconds=120,
            maximum_attempts=3,
            runtime_identity=changed,
        )
        self.assertNotEqual(identity, changed_identity)
        changed_role_identity, _ = subject.request_identity(
            role="judge",
            prompt="prompt",
            schema={"type": "object"},
            model="model",
            effort="high",
            retrieval_mode="tools/v1",
            tool_manifest_identity="c" * 64,
            base_instructions="instructions",
            timeout_seconds=120,
            maximum_attempts=3,
            runtime_identity=runtime_identity(),
        )
        self.assertNotEqual(identity, changed_role_identity)

    def test_invalid_runtime_identity_fails_before_use(self) -> None:
        for mutation in (
            lambda value: value.pop("driver"),
            lambda value: value.__setitem__("credential_content_read", True),
            lambda value: value.__setitem__("artifact_sha256", "not-a-digest"),
        ):
            value = copy.deepcopy(runtime_identity())
            mutation(value)
            with self.assertRaises(subject.ExternalIntelligenceError):
                subject.validate_runtime_identity(value)

    def test_runtime_selection_is_versioned_and_provider_explicit(self) -> None:
        selection = subject.load_runtime_selection(Path(__file__).parent / "fixtures/external-intelligence-runtime.json")
        self.assertEqual(subject.CONTRACT_SCHEMA, selection["contract"])
        self.assertEqual("opencode-go-api/v1", selection["default_driver"])
        self.assertEqual("opencode-go-api/v1", selection["driver"])
        self.assertEqual("aliyun-bailian", selection["provider"])
        self.assertEqual("opencode-server/v1", subject.select_runtime_implementation(selection, "opencode-server/v1")["driver"])
        qwen = subject.select_runtime_role_profile(selection)
        self.assertEqual({"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}, qwen["reader"])
        self.assertEqual({"model": "qwen3.8-flash", "reasoning_effort": "xhigh"}, qwen["judge"])
        self.assertEqual(64, len(selection["selection_sha256"]))

    def test_implementation_identity_changes_only_for_its_direct_selection(self) -> None:
        selection = subject.load_runtime_selection(Path(__file__).parent / "fixtures/external-intelligence-runtime.json")
        codex = subject.select_runtime_implementation(selection, "codex-app-server/v1")["selection_sha256"]
        qwen = subject.select_runtime_implementation(selection, "opencode-server/v1")["selection_sha256"]
        changed = copy.deepcopy(selection)
        next(item for item in changed["implementations"] if item["driver"] == "opencode-server/v1")["models"].append("future-model")
        self.assertEqual(codex, subject.select_runtime_implementation(changed, "codex-app-server/v1")["selection_sha256"])
        self.assertNotEqual(qwen, subject.select_runtime_implementation(changed, "opencode-server/v1")["selection_sha256"])

    def test_runtime_catalog_rejects_duplicate_unknown_and_missing_implementations(self) -> None:
        source = json.loads((Path(__file__).parent / "fixtures/external-intelligence-runtime.json").read_text(encoding="utf-8"))
        mutations = []
        duplicate = copy.deepcopy(source)
        duplicate["implementations"].append(copy.deepcopy(duplicate["implementations"][0]))
        mutations.append(duplicate)
        unknown_default = copy.deepcopy(source)
        unknown_default["default_driver"] = "missing/v1"
        mutations.append(unknown_default)
        missing = copy.deepcopy(source)
        missing["implementations"] = []
        mutations.append(missing)
        with tempfile.TemporaryDirectory() as directory:
            for index, value in enumerate(mutations):
                path = Path(directory) / f"invalid-{index}.json"
                path.write_text(json.dumps(value), encoding="utf-8")
                with self.assertRaises(subject.ExternalIntelligenceError):
                    subject.load_runtime_selection(path)

    def test_scheduler_is_provider_neutral_and_bounded(self) -> None:
        with subject.BoundedScheduler(2) as scheduler:
            futures = [scheduler.submit(lambda: (time.sleep(0.01), 1)[1]) for _ in range(4)]
            self.assertEqual([1, 1, 1, 1], [future.result() for future in futures])
            self.assertEqual(2, scheduler.snapshot()["max_active"])

    def test_active_longmemeval_orchestration_does_not_import_provider_transport(self) -> None:
        repository = Path(__file__).resolve().parents[2]
        business_paths = (
            repository / "benchmarks" / "longmemeval_s" / "run.py",
            repository / "benchmarks" / "acceptance" / "suite" / "community.py",
            repository / "benchmarks" / "acceptance" / "suite" / "preflight.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_validation.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_blind_gate.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_blind_suite.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_longmemeval.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_admission_reliability.py",
            repository / "benchmarks" / "acceptance" / "suite" / "kernel_iteration_answer_sufficiency.py",
        )
        for path in business_paths:
            source = path.read_text(encoding="utf-8")
            self.assertNotIn("import codex_app_server", source, path.name)
            self.assertNotIn("from codex_app_server import", source, path.name)
            for provider in ("codex", "opencode", "go_api", "lightweight"):
                self.assertNotIn(f"import {provider}_external_intelligence", source, path.name)
            if path.name == "kernel_iteration_validation.py":
                self.assertNotIn("module.ExternalIntelligenceCapability", source)
            self.assertNotIn('community.get("codex_binary"', source, path.name)
            self.assertNotIn('community.get("codex_auth_file"', source, path.name)
            self.assertNotIn('config["codex_binary"]', source, path.name)
            self.assertNotIn('config["codex_auth_file"]', source, path.name)
        adapter_source = (
            repository / "benchmarks" / "longmemeval_s" / "external_intelligence_runtime.py"
        ).read_text(encoding="utf-8")
        self.assertNotIn("CodexAppServer(", adapter_source)
        self.assertNotIn("OpenCodeServer(", adapter_source)


class HostExecutionBudgetTests(unittest.TestCase):
    def test_usable_cpu_budget_always_leaves_headroom_on_multicore_hosts(self) -> None:
        self.assertEqual((9, 3), subject.usable_cpu_budget(12))
        self.assertEqual((6, 2), subject.usable_cpu_budget(8))
        self.assertEqual((2, 2), subject.usable_cpu_budget(4))
        self.assertEqual((1, 1), subject.usable_cpu_budget(2))
        self.assertEqual((1, 0), subject.usable_cpu_budget(1))

    def test_in_process_lightweight_decouples_cloud_concurrency_while_protecting_local_headroom(self) -> None:
        # 12 logical CPUs, 16 GiB RAM, 5.2 GiB free RAM (real workstation profile)
        host = subject.HostResources(logical_cpus=12, total_memory_mib=16214, available_memory_mib=5345)
        budget = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=24,
            in_process_external=True,
            resources=host,
        )
        self.assertEqual(3, budget.reserved_cpus)
        self.assertEqual(9, budget.usable_cpus)
        self.assertEqual(4, budget.local_workers)
        self.assertEqual(2, budget.per_runtime_gomaxprocs)
        self.assertLessEqual(budget.local_workers * budget.per_runtime_gomaxprocs, budget.usable_cpus)
        self.assertEqual(24, budget.external_max_active)
        self.assertFalse(budget.memory_throttled)

    def test_tight_free_memory_throttles_local_runtimes_without_crushing_lightweight_cloud_slots(self) -> None:
        # 16 GiB RAM, reserved 3242 MiB, only 3600 MiB free -> usable_memory_mib = 358 MiB -> 1 local + 16 in-process
        tight = subject.HostResources(logical_cpus=12, total_memory_mib=16214, available_memory_mib=3600)
        lightweight = subject.plan_host_execution_budget(
            requested_local_workers=6,
            requested_external_max_active=16,
            in_process_external=True,
            resources=tight,
        )
        self.assertEqual(1, lightweight.local_workers)
        self.assertEqual(4, lightweight.per_runtime_gomaxprocs)
        self.assertEqual(16, lightweight.external_max_active)
        self.assertTrue(lightweight.memory_throttled)

        # Heavy process-pool client needs 260 + 160 = 420 MiB > 358 MiB usable -> fails closed instead of violating reserve
        with self.assertRaises(subject.HostResourceHeadroomError):
            subject.plan_host_execution_budget(
                requested_local_workers=6,
                requested_external_max_active=16,
                in_process_external=False,
                resources=tight,
            )

    def test_fail_closed_admission_rejects_underprovisioned_hosts_and_admits_exact_minimum(self) -> None:
        # Case 1: 12 cores, 16,384 MiB total (reserve 3,276 MiB), 2,000 MiB free -> usable 0 -> must reject both modes
        exhausted = subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=2000)
        for in_proc in (True, False):
            with self.subTest(case="exhausted", in_process=in_proc), self.assertRaises(subject.HostResourceHeadroomError):
                subject.plan_host_execution_budget(
                    requested_local_workers=4,
                    requested_external_max_active=8,
                    in_process_external=in_proc,
                    resources=exhausted,
                )

        # Case 2: 12 cores, 16,384 MiB total (reserve 3,276 MiB), 3,550 MiB free -> usable 274 MiB < 260+160=420 MiB
        below_proc_min = subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=3550)
        with self.assertRaises(subject.HostResourceHeadroomError):
            subject.plan_host_execution_budget(
                requested_local_workers=4,
                requested_external_max_active=8,
                in_process_external=False,
                resources=below_proc_min,
            )

        # Case 3: Exact positive boundary: 3,276 + 260 + 160 = 3,696 MiB -> admits 1+1 safely without breaching reserve
        exact_proc_min = subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=3696)
        throttled = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=8,
            in_process_external=False,
            resources=exact_proc_min,
        )
        self.assertEqual((1, 1), (throttled.local_workers, throttled.external_max_active))
        self.assertTrue(throttled.memory_throttled)
        exact_req = subject.plan_host_execution_budget(
            requested_local_workers=1,
            requested_external_max_active=1,
            in_process_external=False,
            resources=exact_proc_min,
        )
        self.assertEqual((1, 1), (exact_req.local_workers, exact_req.external_max_active))
        self.assertFalse(exact_req.memory_throttled)

        # Case 4: dry-plan with requested_external_max_active=0 admits local-only work at 3,276 + 260 = 3,536 MiB
        dry = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=0,
            in_process_external=True,
            resources=subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=3536),
        )
        self.assertEqual((1, 0), (dry.local_workers, dry.external_max_active))
        self.assertTrue(dry.memory_throttled)

    def test_require_exact_concurrency_and_bounded_wait_probe(self) -> None:
        # Formal workload: 4 local (1,040 MiB) + 12 in-process (48 MiB) = 1,088 MiB usable needed above 3,276 MiB reserve
        ample = subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=3276 + 1088)
        exact = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=12,
            in_process_external=True,
            resources=ample,
            require_exact_concurrency=True,
        )
        self.assertEqual((4, 12, False), (exact.local_workers, exact.external_max_active, exact.memory_throttled))

        # 1 MiB short or too few usable CPUs -> fails closed
        with self.assertRaises(subject.HostResourceHeadroomError):
            subject.plan_host_execution_budget(
                requested_local_workers=4,
                requested_external_max_active=12,
                in_process_external=True,
                resources=subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=3276 + 1087),
                require_exact_concurrency=True,
            )
        with self.assertRaises(subject.HostResourceHeadroomError):
            subject.plan_host_execution_budget(
                requested_local_workers=4,
                requested_external_max_active=12,
                in_process_external=True,
                resources=subject.HostResources(logical_cpus=4, total_memory_mib=16384, available_memory_mib=10000),
                require_exact_concurrency=True,
            )

        # Bounded wait retries until transient memory pressure clears
        samples = iter([
            subject.HostResources(logical_cpus=12, total_memory_mib=16384, available_memory_mib=2000),
            ample,
        ])
        recovered = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=12,
            in_process_external=True,
            require_exact_concurrency=True,
            wait_seconds=1.0,
            poll_interval_seconds=0.01,
            probe_fn=lambda: next(samples),
        )
        self.assertEqual((4, 12), (recovered.local_workers, recovered.external_max_active))

    def test_posix_meminfo_affinity_and_probe_failure_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            meminfo = root / "meminfo"
            meminfo.write_text("MemTotal:       67108864 kB\nMemAvailable:   33554432 kB\n", encoding="utf-8")

            self.assertEqual(
                4,
                subject._host_logical_cpus(cpu_count_reader=lambda: 16, affinity_reader=lambda: {0, 1, 2, 3}),
            )
            self.assertEqual((65536, 32768), subject._host_memory_mib(os_name="posix", meminfo_path=meminfo))

            # sysconf fallback when /proc/meminfo is absent
            fake_sysconf = {"SC_PAGE_SIZE": 4096, "SC_PHYS_PAGES": 4194304, "SC_AVPHYS_PAGES": 2097152}
            self.assertEqual(
                (16384, 8192),
                subject._host_memory_mib(
                    os_name="posix",
                    meminfo_path=root / "no-meminfo",
                    sysconf_reader=lambda k: fake_sysconf[k],
                ),
            )

            # Probe failure MUST fail closed instead of guessing
            with self.assertRaises(subject.HostResourceHeadroomError):
                subject._host_memory_mib(
                    os_name="posix",
                    meminfo_path=root / "no-meminfo",
                    sysconf_reader=lambda _k: (_ for _ in ()).throw(ValueError("unsupported")),
                )

            # Incomplete /proc/meminfo without MemAvailable or MemFree MUST fail closed
            bad_meminfo = root / "bad-meminfo"
            bad_meminfo.write_text("MemTotal: 16777216 kB\n", encoding="utf-8")
            with self.assertRaises(subject.HostResourceHeadroomError):
                subject._host_memory_mib(os_name="posix", meminfo_path=bad_meminfo)

    def test_explicit_gomaxprocs_and_small_container_memory_are_respected(self) -> None:
        small = subject.HostResources(logical_cpus=2, total_memory_mib=2048, available_memory_mib=1500)
        budget = subject.plan_host_execution_budget(
            requested_local_workers=4,
            requested_external_max_active=8,
            in_process_external=True,
            resources=small,
            explicit_gomaxprocs=1,
        )
        self.assertEqual(1024, budget.reserved_memory_mib)
        self.assertEqual(1, budget.local_workers)
        self.assertEqual(1, budget.per_runtime_gomaxprocs)
        self.assertEqual(8, budget.external_max_active)

        # Sub-1 GiB container caps reserve at exactly 50% (not 512 MiB > 50%)
        tiny = subject.HostResources(logical_cpus=2, total_memory_mib=800, available_memory_mib=700)
        tiny_budget = subject.plan_host_execution_budget(
            requested_local_workers=2,
            requested_external_max_active=4,
            in_process_external=True,
            resources=tiny,
        )
        self.assertEqual(400, tiny_budget.reserved_memory_mib)
        self.assertEqual(300, tiny_budget.usable_memory_mib)
        self.assertEqual((1, 4), (tiny_budget.local_workers, tiny_budget.external_max_active))


if __name__ == "__main__":
    unittest.main()
