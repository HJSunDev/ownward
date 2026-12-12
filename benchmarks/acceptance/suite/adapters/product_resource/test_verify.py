#!/usr/bin/env python3
from __future__ import annotations

import copy
import itertools
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import verify


class VerifyProductionStorageReportTests(unittest.TestCase):
    def setUp(self) -> None:
        self.thresholds_path = Path(verify.__file__).with_name("thresholds.json").resolve()
        self.thresholds = verify.load(self.thresholds_path)
        self.candidate = "a" * 40
        self.binary_digest = "b" * 64
        self.comp_id, self.kern_id = verify.expected_composition_identities()
        self.space_id = "emb_3ea351940b656cd8366a5581c2758852"

        raw_bytes = verify.REALISTIC_20K_RAW_ASSET_BYTES
        vec_bytes = verify.REALISTIC_20K_VECTOR_BYTES
        page_size = 16384
        page_count = 25000
        compacted_bytes = page_size * page_count
        derived_bytes = 186_777_600
        authority_bytes = compacted_bytes - derived_bytes
        aux_bytes = 256
        mib = 1024 * 1024
        self.valid_report = {
            "schema": "ownward.production-storage-report/v1",
            "generator_version": verify.PRODUCTION_STORAGE_GENERATOR_VERSION,
            "mode": "gate",
            "workload_profile": "realistic",
            "candidate": self.candidate,
            "release_binary_version": self.candidate,
            "release_binary_sha256": self.binary_digest,
            "thresholds_sha256": verify.sha256(self.thresholds_path),
            "active_composition": self.comp_id,
            "active_kernel_generation": self.kern_id,
            "sqlite_format": 1,
            "derived_layout": 1,
            "derived_schema": "ownward.derived/v5",
            "embedding_space": self.space_id,
            "logical_input_sha256": verify.REALISTIC_20K_LOGICAL_SHA256,
            "import_fixture_sha256": verify.REALISTIC_20K_IMPORT_SHA256_BY_SPACE[self.space_id],
            "scale": 20000,
            "dimensions": 512,
            "raw_asset_mib": raw_bytes / mib,
            "vector_mib": vec_bytes / mib,
            "derived_storage_mib": derived_bytes / mib,
            "storage_mib_at_scale": (compacted_bytes + aux_bytes) / mib,
            "derived_storage_over_raw_plus_vectors_ratio": derived_bytes / (raw_bytes + vec_bytes),
            "breakdown": {
                "raw_asset_bytes": raw_bytes,
                "vector_bytes": vec_bytes,
                "active_uncompacted_sqlite_bytes": compacted_bytes + 65536,
                "active_freelist_pages": 2,
                "compacted_full_sqlite_bytes": compacted_bytes,
                "authority_backup_sqlite_bytes": authority_bytes,
                "derived_storage_bytes": derived_bytes,
                "auxiliary_non_sqlite_bytes": aux_bytes,
                "page_size": page_size,
                "compacted_page_count": page_count,
                "dbstat_available": True,
                "derived_object_bytes": {
                    "vectors": 40_976_384,
                    "vector_filter_pages": 10_649_600,
                    "organization_headers": 32_768_000,
                },
                "overflow_pages_by_object": {},
                "live_asset_count": 20000,
                "active_organization_count": 20000,
                "vector_count": 20000,
                "packed_member_count": 20000,
                "vector_block_count": 21,
                "full_vector_block_count": 20,
                "tail_vector_block_members": 160,
                "level0_filter_page_count": 323,
                "level1_filter_page_count": 323,
                "vector_filter_page_count": 646,
                "vectors_btree_depth": 3,
                "vector_delta_count": 0,
            },
            "passed": True,
        }

    def _validate(self, report: dict, **overrides) -> None:
        kwargs = dict(
            candidate=self.candidate,
            binary_digest=self.binary_digest,
            thresholds_path=self.thresholds_path,
            thresholds=self.thresholds,
            expected_thresholds_path=self.thresholds_path,
            expected_embedding_space=self.space_id,
            expected_composition=self.comp_id,
            expected_kernel_generation=self.kern_id,
        )
        kwargs.update(overrides)
        verify.validate_production_storage_report(report, **kwargs)

    def test_valid_gate_report_passes(self) -> None:
        self._validate(self.valid_report)

    def test_rejects_missing_input_digests_or_breakdown_or_identities(self) -> None:
        for missing_key in (
            "generator_version",
            "logical_input_sha256",
            "import_fixture_sha256",
            "embedding_space",
            "active_composition",
            "active_kernel_generation",
            "derived_schema",
            "breakdown",
        ):
            bad = copy.deepcopy(self.valid_report)
            bad.pop(missing_key, None)
            with self.assertRaises(RuntimeError, msg=f"accepted report missing {missing_key}"):
                self._validate(bad)

    def test_rejects_modified_workload_or_mismatched_space_or_composition(self) -> None:
        bad_logical = copy.deepcopy(self.valid_report)
        bad_logical["logical_input_sha256"] = "1" * 64
        with self.assertRaisesRegex(RuntimeError, "logical_input_sha256"):
            self._validate(bad_logical)

        bad_import = copy.deepcopy(self.valid_report)
        bad_import["import_fixture_sha256"] = "2" * 64
        with self.assertRaisesRegex(RuntimeError, "import_fixture_sha256"):
            self._validate(bad_import)

        bad_space = copy.deepcopy(self.valid_report)
        bad_space["embedding_space"] = "emb_wrong_space"
        with self.assertRaisesRegex(RuntimeError, "embedding_space"):
            self._validate(bad_space)

        bad_comp = copy.deepcopy(self.valid_report)
        bad_comp["active_composition"] = "3" * 64
        with self.assertRaisesRegex(RuntimeError, "active_composition"):
            self._validate(bad_comp)

    def test_rejects_inconsistent_breakdown_or_doctored_ratio(self) -> None:
        doctored_ratio = copy.deepcopy(self.valid_report)
        doctored_ratio["derived_storage_over_raw_plus_vectors_ratio"] = 0.65
        with self.assertRaisesRegex(RuntimeError, "disagrees with breakdown recomputation"):
            self._validate(doctored_ratio)

        bad_delta = copy.deepcopy(self.valid_report)
        bad_delta["breakdown"]["vector_delta_count"] = 1
        with self.assertRaisesRegex(RuntimeError, "steady-state structure is incomplete"):
            self._validate(bad_delta)

        bad_pages = copy.deepcopy(self.valid_report)
        bad_pages["breakdown"]["compacted_page_count"] += 1
        with self.assertRaisesRegex(RuntimeError, "byte accounting is inconsistent"):
            self._validate(bad_pages)

    def test_rejects_custom_thresholds_path(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            alt_path = Path(tmp) / "thresholds.json"
            alt_path.write_bytes(self.thresholds_path.read_bytes())
            with self.assertRaisesRegex(RuntimeError, "pinned product_resource thresholds.json"):
                self._validate(self.valid_report, thresholds_path=alt_path)

    def test_rejects_ratio_limit_diverging_from_calibrated_baseline(self) -> None:
        tampered_thresholds = copy.deepcopy(self.thresholds)
        tampered_thresholds["limits"]["derived_storage_over_raw_plus_vectors_ratio_max"] = 1.35
        with self.assertRaisesRegex(RuntimeError, "calibrated 20k realistic baseline"):
            self._validate(self.valid_report, thresholds=tampered_thresholds)

    def test_rejects_diagnostic_mode_or_frozen_short_profile(self) -> None:
        for patch in ({"mode": "diagnostic"}, {"workload_profile": "frozen-short"}):
            bad = copy.deepcopy(self.valid_report)
            bad.update(patch)
            with self.assertRaisesRegex(RuntimeError, "formal gate mode"):
                self._validate(bad)

    def test_rejects_unsupported_sqlite_format_or_layout(self) -> None:
        for patch in ({"sqlite_format": 2}, {"sqlite_format": 7}, {"derived_layout": 2}, {"derived_schema": "ownward.derived/v4"}):
            bad = copy.deepcopy(self.valid_report)
            bad.update(patch)
            with self.assertRaisesRegex(RuntimeError, "SQLite format 1 / derived layout 1"):
                self._validate(bad)

    def test_failed_report_produces_distinct_failure_message(self) -> None:
        bad = copy.deepcopy(self.valid_report)
        bad["passed"] = False
        with self.assertRaisesRegex(RuntimeError, "failed its gate checks"):
            self._validate(bad)

    def test_rejects_non_steady_state_block_filter_or_btree_layout(self) -> None:
        one_block = copy.deepcopy(self.valid_report)
        one_block["breakdown"]["vector_block_count"] = 1
        one_block["breakdown"]["vector_filter_page_count"] = 1
        with self.assertRaisesRegex(RuntimeError, "steady-state structure"):
            self._validate(one_block)

        wrong_filter = copy.deepcopy(self.valid_report)
        wrong_filter["breakdown"]["level0_filter_page_count"] = 324
        wrong_filter["breakdown"]["vector_filter_page_count"] = 647
        with self.assertRaisesRegex(RuntimeError, "steady-state structure"):
            self._validate(wrong_filter)

        shallow_tree = copy.deepcopy(self.valid_report)
        shallow_tree["breakdown"]["vectors_btree_depth"] = 2
        with self.assertRaisesRegex(RuntimeError, "steady-state structure"):
            self._validate(shallow_tree)


class VerifyColdAndWarmHybridWorkloadTests(unittest.TestCase):
    def test_require_hybrid_search_result_rejects_degraded_or_lexical_only(self) -> None:
        verify._require_hybrid_search_result(
            {"vector_degraded": False, "results": [{"id": "a1", "signals": ["lexical", "semantic"]}]},
            "sample",
        )
        with self.assertRaisesRegex(RuntimeError, "degraded"):
            verify._require_hybrid_search_result(
                {"vector_degraded": True, "results": [{"id": "a1", "signals": ["semantic"]}]},
                "sample",
            )
        with self.assertRaisesRegex(RuntimeError, "semantic"):
            verify._require_hybrid_search_result(
                {"vector_degraded": False, "results": [{"id": "a1", "signals": ["lexical"]}]},
                "sample",
            )
        with self.assertRaisesRegex(RuntimeError, "semantic"):
            verify._require_hybrid_search_result(
                {"vector_degraded": False, "results": [{"id": "a1", "signals": "not_semantic"}]},
                "sample",
            )
        with self.assertRaisesRegex(RuntimeError, "semantic"):
            verify._require_hybrid_search_result(
                {"vector_degraded": False, "results": [{"id": "a1", "signals": ["not_semantic"]}]},
                "sample",
            )

    def test_run_cold_samples_preseeds_vectors_and_requires_llama_server_and_semantic_signal(self) -> None:
        class FakeClient:
            def __init__(self, search_payload: dict) -> None:
                self._payload = search_payload

            def call_tool(self, name: str, arguments: dict) -> dict:
                if name == "ownward_create":
                    return {"id": "c1", "revision": 1}
                if name != "ownward_search":
                    raise AssertionError(f"unexpected tool {name}")
                return self._payload

        class FakeRuntime:
            def __init__(self, binary: Path, data_dir: Path, environment: dict, **_: object) -> None:
                self.data_directory = data_dir
                self.process = SimpleNamespace(pid=4242)
                self.client = FakeClient(self.search_payload)
                self.runtime_environment = environment

            search_payload = {"vector_degraded": False, "results": [{"id": "c1", "signals": ["lexical", "semantic"]}]}

            def __enter__(self) -> "FakeRuntime":
                return self

            def __exit__(self, *_: object) -> None:
                self.close()

            def close(self) -> None:
                pass

        class FakeSampler:
            def __init__(self, root_pid: int) -> None:
                self.root_pid = root_pid
                self.samples: list[dict] = []

            def __enter__(self) -> "FakeSampler":
                return self

            def __exit__(self, *_: object) -> None:
                pass

        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp)
            cli_calls: list[list[str]] = []

            def fake_cli(binary: Path, args: list[str], env: dict[str, str], *, timeout: float = 60.0) -> dict:
                cli_calls.append(args)
                if args[0] == "stop":
                    return {"stopped": True}
                if args[0] == "maintain":
                    return {"local_vector_ready": 1, "pending_work": 1}
                raise AssertionError(args)

            with (
                mock.patch.object(verify, "_run_cli_json", side_effect=fake_cli),
                mock.patch.object(verify, "OwnwardRuntime", FakeRuntime),
                mock.patch.object(verify, "TreeSampler", FakeSampler),
                mock.patch.object(verify, "time") as mock_time,
                mock.patch.object(
                    verify,
                    "sample_tree",
                    return_value={
                        "captured_at": 1.0,
                        "rss_bytes": 100,
                        "cpu_100ns": 10,
                        "processes": [{"pid": 4242, "name": "ownward.exe", "rss_bytes": 50}, {"pid": 4243, "name": "llama-server.exe", "rss_bytes": 50}],
                    },
                ),
            ):
                mock_time.perf_counter.side_effect = itertools.count(1.0, 0.1)
                durations, samples = verify.run_cold_samples(ws / "ownward.exe", ws, {}, 2)
                self.assertEqual(len(durations), 2)
                self.assertEqual([c[0] for c in cli_calls], ["maintain", "stop"])
                self.assertTrue(all(d["observed_model_runtime"] and d["semantic_signal"] and not d["vector_degraded"] for d in durations))
                self.assertEqual(len(samples), 2)

            # Missing llama-server.exe in cold sample MUST fail!
            with (
                mock.patch.object(verify, "_run_cli_json", side_effect=fake_cli),
                mock.patch.object(verify, "OwnwardRuntime", FakeRuntime),
                mock.patch.object(verify, "TreeSampler", FakeSampler),
                mock.patch.object(
                    verify,
                    "sample_tree",
                    return_value={
                        "captured_at": 1.0,
                        "rss_bytes": 100,
                        "cpu_100ns": 10,
                        "processes": [{"pid": 4242, "name": "ownward.exe", "rss_bytes": 100}],
                    },
                ),
            ):
                with self.assertRaisesRegex(RuntimeError, "llama-server.exe"):
                    verify.run_cold_samples(ws / "ownward.exe", ws / "ws2", {}, 1)

    def test_run_warm_workload_embeds_batch_via_maintain_and_verifies_hybrid_queries(self) -> None:
        def seed_workload_sqlite(workload_dir: Path, vectorized_ids: set[str]) -> None:
            store_dir = workload_dir / "stores" / "s1"
            store_dir.mkdir(parents=True, exist_ok=True)
            (workload_dir / "storage.json").write_text(json.dumps({"id": "s1"}), encoding="utf-8")
            db_path = store_dir / "ownward.sqlite"
            if db_path.exists():
                db_path.unlink()
            conn = sqlite3.connect(str(db_path))
            try:
                conn.executescript(
                    """
                    CREATE TABLE derived_state(singleton INTEGER PRIMARY KEY, generation TEXT);
                    CREATE TABLE generations(seq INTEGER PRIMARY KEY, id TEXT);
                    CREATE TABLE live_assets(id TEXT PRIMARY KEY, revision INTEGER, deleted INTEGER);
                    CREATE TABLE organizations(id INTEGER PRIMARY KEY, gen_id INTEGER, asset TEXT, revision INTEGER, state TEXT);
                    CREATE TABLE vectors(organization INTEGER PRIMARY KEY, data BLOB);
                    INSERT INTO derived_state VALUES(1, 'gen-1');
                    INSERT INTO generations VALUES(1, 'gen-1');
                    """
                )
                for idx, aid in enumerate(["w0", "d0", "d1", "d2"], start=1):
                    conn.execute("INSERT INTO live_assets VALUES(?, 1, 0)", (aid,))
                    conn.execute("INSERT INTO organizations VALUES(?, 1, ?, 1, 'active')", (idx, aid))
                    if aid in vectorized_ids:
                        conn.execute("INSERT INTO vectors VALUES(?, X'01020304')", (idx,))
                conn.commit()
            finally:
                conn.close()

        class FakeClient:
            def call_tool(self, name: str, arguments: dict) -> dict:
                if name == "ownward_create":
                    return {"id": "w0", "revision": 1}
                if name == "ownward_create_batch":
                    return {"results": [{"result": {"id": f"d{i}", "revision": 1}} for i in range(len(arguments["items"]))]}
                if name == "ownward_search":
                    return {"vector_degraded": False, "results": [{"id": "d0", "signals": ["lexical", "semantic"]}]}
                raise AssertionError(name)

        class FakeRuntime:
            def __init__(self, binary: Path, data_dir: Path, environment: dict, **_: object) -> None:
                self.data_directory = data_dir
                self.runtime_environment = dict(environment)
                self.process = SimpleNamespace(pid=5252)
                self.client = FakeClient()

            def __enter__(self) -> "FakeRuntime":
                return self

            def close(self) -> None:
                pass

        class FakeSampler:
            def __init__(self, root_pid: int) -> None:
                self.samples: list[dict] = []

            def __enter__(self) -> "FakeSampler":
                return self

            def __exit__(self, *_: object) -> None:
                pass

        sample_seq = [
            {"captured_at": 10.0, "rss_bytes": 200, "cpu_100ns": 100, "processes": [{"pid": 5252, "name": "ownward.exe", "rss_bytes": 100}, {"pid": 5253, "name": "llama-server.exe", "rss_bytes": 100}]},
            {"captured_at": 12.0, "rss_bytes": 180, "cpu_100ns": 110, "processes": [{"pid": 5252, "name": "ownward.exe", "rss_bytes": 90}, {"pid": 5253, "name": "llama-server.exe", "rss_bytes": 90}]},
            {"captured_at": 22.0, "rss_bytes": 180, "cpu_100ns": 110, "processes": [{"pid": 5252, "name": "ownward.exe", "rss_bytes": 90}, {"pid": 5253, "name": "llama-server.exe", "rss_bytes": 90}]},
        ]

        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp)
            seed_workload_sqlite(ws / "workload", {"w0", "d0", "d1", "d2"})
            maintain_calls: list[list[str]] = []

            def fake_cli(binary: Path, args: list[str], env: dict[str, str], *, timeout: float = 60.0) -> dict:
                maintain_calls.append(args)
                if len(maintain_calls) == 1:
                    return {"local_vector_ready": 1, "pending_work": 1}
                return {"local_vector_ready": 4, "pending_work": 4}

            with (
                mock.patch.object(verify, "_run_cli_json", side_effect=fake_cli),
                mock.patch.object(verify, "OwnwardRuntime", FakeRuntime),
                mock.patch.object(verify, "TreeSampler", FakeSampler),
                mock.patch.object(verify, "sample_tree", side_effect=list(sample_seq)),
                mock.patch.object(verify.time, "sleep"),
            ):
                warm, _ = verify.run_warm_workload(ws / "ownward.exe", ws, {}, query_count=2, document_count=3, idle_seconds=1)
                self.assertEqual(len(maintain_calls), 2)
                self.assertEqual(warm["embedded_document_count"], 3)
                self.assertTrue(warm["observed_model_runtime"])
                self.assertEqual(len(warm["query_samples_ms"]), 2)

            # Warmup vector intact, pending=4 and search hits d0 with 'semantic', but d2 is missing its vectors row -> MUST reject!
            ws_missing = ws / "missing-vec"
            seed_workload_sqlite(ws_missing / "workload", {"w0", "d0", "d1"})
            maintain_calls.clear()
            with (
                mock.patch.object(verify, "_run_cli_json", side_effect=fake_cli),
                mock.patch.object(verify, "OwnwardRuntime", FakeRuntime),
                mock.patch.object(verify, "TreeSampler", FakeSampler),
                mock.patch.object(verify, "sample_tree", side_effect=list(sample_seq)),
                mock.patch.object(verify.time, "sleep"),
            ):
                with self.assertRaisesRegex(RuntimeError, "missing an active generation vector row"):
                    verify.run_warm_workload(ws_missing / "ownward.exe", ws_missing, {}, query_count=2, document_count=3, idle_seconds=1)


if __name__ == "__main__":
    unittest.main()
