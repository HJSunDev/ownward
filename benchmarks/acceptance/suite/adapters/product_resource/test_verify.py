#!/usr/bin/env python3
from __future__ import annotations

import copy
from pathlib import Path
import tempfile
import unittest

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
            "sqlite_format": 2,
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

    def test_rejects_non_v2_sqlite_format_or_layout(self) -> None:
        for patch in ({"sqlite_format": 1}, {"sqlite_format": 7}, {"derived_layout": 2}, {"derived_schema": "ownward.derived/v4"}):
            bad = copy.deepcopy(self.valid_report)
            bad.update(patch)
            with self.assertRaisesRegex(RuntimeError, "SQLite format 2 / derived layout 1"):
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


if __name__ == "__main__":
    unittest.main()
