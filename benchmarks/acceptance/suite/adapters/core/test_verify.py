from __future__ import annotations

import hashlib
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import verify


class VerifyTests(unittest.TestCase):
    def _seed_sqlite_deployment(self, data: Path, *, leaked_orgs: int = 0, asset_count: int = 1) -> Path:
        store_id = "1" * 48
        db_dir = data / "stores" / store_id
        db_dir.mkdir(parents=True)
        (data / "assets").mkdir(parents=True)
        verify.write_json(data / "storage.json", {"format": "ownward.sqlite-storage/v1", "id": store_id})
        verify.write_json(data / "assets" / "manifest.json", {"format": "ownward.deployment-marker/active-v1", "id": store_id})
        db_path = db_dir / "ownward.sqlite"
        conn = sqlite3.connect(str(db_path))
        try:
            conn.executescript(
                """
                CREATE TABLE store_compat(key TEXT PRIMARY KEY, value TEXT NOT NULL);
                CREATE TABLE payloads(id TEXT PRIMARY KEY, content_bytes INTEGER NOT NULL, details_bytes INTEGER NOT NULL, digest TEXT NOT NULL);
                CREATE TABLE content_chunks(payload TEXT NOT NULL, part INTEGER NOT NULL, ordinal INTEGER NOT NULL, bytes BLOB NOT NULL, PRIMARY KEY(payload,part,ordinal));
                CREATE TABLE assets(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL, lifecycle_state INTEGER NOT NULL DEFAULT 0);
                CREATE VIEW searchable_assets AS SELECT * FROM assets WHERE lifecycle_state IN (0,1);
                CREATE TABLE explicit_links(payload TEXT NOT NULL, ordinal INTEGER NOT NULL, target TEXT NOT NULL, qualifies INTEGER NOT NULL, start_rune INTEGER NOT NULL, end_rune INTEGER NOT NULL, PRIMARY KEY(payload,ordinal));
                CREATE TABLE lexical_documents(payload TEXT PRIMARY KEY, asset TEXT NOT NULL, length INTEGER NOT NULL);
                CREATE TABLE lexical_payload_ids(id INTEGER PRIMARY KEY, payload TEXT NOT NULL UNIQUE);
                CREATE TABLE lexical_stats(singleton INTEGER PRIMARY KEY, documents INTEGER NOT NULL, terms INTEGER NOT NULL);
                CREATE TABLE postings(term BLOB NOT NULL, payload INTEGER NOT NULL, frequency INTEGER NOT NULL, PRIMARY KEY(term,payload));
                CREATE TABLE semantic_jobs(asset TEXT PRIMARY KEY, revision INTEGER NOT NULL, reason TEXT NOT NULL);
                CREATE TABLE authority_header(singleton INTEGER PRIMARY KEY, data BLOB NOT NULL);
                CREATE TABLE generations(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, space TEXT NOT NULL, state TEXT NOT NULL);
                CREATE TABLE derived_state(singleton INTEGER PRIMARY KEY, generation TEXT NOT NULL, epoch INTEGER NOT NULL);
                CREATE TABLE organizations(id INTEGER PRIMARY KEY AUTOINCREMENT, gen_id INTEGER NOT NULL, asset TEXT NOT NULL, revision INTEGER NOT NULL, snapshot TEXT NOT NULL, state TEXT NOT NULL, status TEXT NOT NULL);
                CREATE TABLE vectors(organization INTEGER PRIMARY KEY, data BLOB NOT NULL, digest BLOB NOT NULL);
                CREATE TABLE derived_reclaim(kind TEXT NOT NULL, id TEXT NOT NULL, reason TEXT NOT NULL, PRIMARY KEY(kind,id));
                """
            )
            conn.execute("INSERT INTO store_compat VALUES('storage_format', 'ownward.sqlite-storage/v1'), ('derived_state_mode', 'populated')")
            fixtures = [
                ("a1", "Citrine Quartz Compass Atlas", ["a1", "citrine", "quartz", "compass", "atlas"]),
                ("a2", "İstanbul", ["a2", "istanbul"]),
            ]
            total_terms = 0
            for i in range(asset_count):
                aid, content_str, go_terms = fixtures[i % len(fixtures)]
                if i >= len(fixtures):
                    aid = f"a{i + 1}"
                pid_str = f"p{i + 1}"
                pid_num = i + 1
                raw_content = content_str.encode("utf-8")
                raw_details = b"{}"
                conn.execute("INSERT INTO payloads VALUES(?, ?, ?, ?)", (pid_str, len(raw_content), len(raw_details), f"dig{i + 1}"))
                conn.execute("INSERT INTO content_chunks VALUES(?, 0, 0, ?)", (pid_str, raw_content))
                conn.execute("INSERT INTO content_chunks VALUES(?, 1, 0, ?)", (pid_str, raw_details))
                conn.execute("INSERT INTO assets VALUES(?, 1, 't0', 't0', 'general', ?, 0)", (aid, pid_str))
                postings_map: dict[bytes, int] = {}
                for term in go_terms:
                    digest = hashlib.sha256(term.encode("utf-8")).digest()
                    postings_map[digest] = postings_map.get(digest, 0) + 1
                doc_len = sum(postings_map.values())
                total_terms += doc_len
                conn.execute("INSERT INTO lexical_documents VALUES(?, ?, ?)", (pid_str, aid, doc_len))
                conn.execute("INSERT INTO lexical_payload_ids VALUES(?, ?)", (pid_num, pid_str))
                for term_bytes, freq in sorted(postings_map.items()):
                    conn.execute("INSERT INTO postings VALUES(?, ?, ?)", (term_bytes, pid_num, freq))
            conn.execute("INSERT INTO lexical_stats VALUES(1, ?, ?)", (asset_count, total_terms))
            conn.execute("INSERT INTO authority_header VALUES(1, ?)", (json.dumps({"schema": "ownward.control-state/v1"}).encode("utf-8"),))
            conn.execute("INSERT INTO generations(id, space, state) VALUES('gen-one', 'space-one', 'active')")
            conn.execute("INSERT INTO derived_state VALUES(1, 'gen-one', 1)")
            for idx in range(leaked_orgs):
                conn.execute(
                    "INSERT INTO organizations(gen_id, asset, revision, snapshot, state, status) VALUES(1, ?, 1, 's1', 'active', 'ready')",
                    (f"a{idx + 1}",),
                )
            conn.commit()
        finally:
            conn.close()
        return db_path

    def test_generation_snapshot_binds_sqlite_pointer_space_and_state(self) -> None:
        with tempfile.TemporaryDirectory() as root_value:
            data = Path(root_value)
            self._seed_sqlite_deployment(data, leaked_orgs=1)
            snapshot = verify.generation_snapshot(data)
            assets = verify.authoritative_assets_snapshot(data)
        self.assertEqual(snapshot["pointer"]["generation"], "gen-one")
        self.assertEqual(snapshot["manifest"]["embedding_space"], "space-one")
        self.assertEqual(snapshot["generation_directories"], ["gen-one"])
        self.assertEqual(len(snapshot["state_tree_sha256"]), 64)
        self.assertEqual(len(assets), 1)
        self.assertEqual(assets[0]["id"], "a1")

    def test_verify_stripped_backup_db_preserves_lexical_and_rejects_semantic_derived_leak(self) -> None:
        with tempfile.TemporaryDirectory() as root_value:
            root = Path(root_value)
            leaked_db = self._seed_sqlite_deployment(root / "leaked", leaked_orgs=1)
            with self.assertRaisesRegex(RuntimeError, "leaked derived rows"):
                verify.verify_stripped_backup_db(leaked_db)

            stripped_db = self._seed_sqlite_deployment(root / "stripped", leaked_orgs=0, asset_count=2)
            conn = sqlite3.connect(str(stripped_db))
            try:
                conn.execute("DELETE FROM generations")
                conn.execute("DELETE FROM derived_state")
                conn.execute("DELETE FROM sqlite_sequence WHERE name IN ('generations','organizations','vector_blocks')")
                conn.execute("UPDATE store_compat SET value='empty' WHERE key='derived_state_mode'")
                conn.execute("INSERT INTO semantic_jobs VALUES('a1', 1, 'restored'), ('a2', 1, 'restored')")
                conn.commit()
            finally:
                conn.close()
            # Preserved per-asset postings & lexical_documents for both assets MUST pass!
            assets = verify.verify_stripped_backup_db(stripped_db)
            self.assertEqual(len(assets), 2)

            # Cached precomputed_vectors row in ordinary backup MUST fail!
            conn_pv = sqlite3.connect(str(stripped_db))
            try:
                conn_pv.execute(
                    "CREATE TABLE precomputed_vectors(asset TEXT, revision INTEGER, payload_digest TEXT, org_snapshot TEXT, space TEXT, dimensions INTEGER, data BLOB, digest BLOB)"
                )
                conn_pv.execute(
                    "INSERT INTO precomputed_vectors VALUES('a1', 1, 'dig1', 's1', 'space-one', 512, ?, ?)",
                    (bytes(2048), bytes(32)),
                )
                conn_pv.commit()
            finally:
                conn_pv.close()
            with self.assertRaisesRegex(RuntimeError, "precomputed_vectors"):
                verify.verify_stripped_backup_db(stripped_db)

            conn_clean = sqlite3.connect(str(stripped_db))
            try:
                conn_clean.execute("DELETE FROM precomputed_vectors")
                conn_clean.commit()
            finally:
                conn_clean.close()
            self.assertEqual(len(verify.verify_stripped_backup_db(stripped_db)), 2)

            # Deleting postings of ONE asset while the second asset's postings remain MUST fail!
            conn_one = sqlite3.connect(str(stripped_db))
            try:
                conn_one.execute("DELETE FROM postings WHERE payload=1")
                conn_one.commit()
            finally:
                conn_one.close()
            with self.assertRaisesRegex(RuntimeError, "postings mismatch for asset a1"):
                verify.verify_stripped_backup_db(stripped_db)

    def test_main_cleans_isolated_account_root_on_early_failure(self) -> None:
        with tempfile.TemporaryDirectory() as root_value:
            root = Path(root_value)
            fake_bin = root / "ownward.exe"
            fake_bin.write_bytes(b"stub")
            emb_dir = root / "embedding"
            emb_dir.mkdir()
            verify.write_json(emb_dir / "manifest.json", {"space": {"id": "space-one"}})
            evidence_dir = root / "failed-evidence"
            output_path = root / "report.json"

            class FailsOnStart:
                def __init__(self, binary: Path, data: Path, environment: dict[str, str]) -> None:
                    acct = Path(environment["OWNWARD_ISOLATED_ACCOUNT_ROOT"])
                    assert acct == evidence_dir.resolve() / ".isolated-account"
                    (acct / ".synthetic-marker").write_text("SYNTHETIC", encoding="utf-8")

                def __enter__(self) -> object:
                    raise RuntimeError("simulated startup failure")

                def __exit__(self, *exc: object) -> None:
                    return None

            fake_args = SimpleNamespace(
                binary=fake_bin,
                repository=root,
                candidate="cand-1",
                evidence_dir=evidence_dir,
                output=output_path,
                suite_version="1.0.0",
                environment_sha256="0" * 64,
                input_manifest_sha256="1" * 64,
            )
            fake_ver = subprocess.CompletedProcess(args=[str(fake_bin), "version"], returncode=0, stdout="cand-1\n", stderr="")
            with (
                mock.patch.object(verify, "parse_args", return_value=fake_args),
                mock.patch.object(verify.subprocess, "run", return_value=fake_ver),
                mock.patch.object(verify, "OwnwardRuntime", FailsOnStart),
            ):
                with self.assertRaisesRegex(RuntimeError, "simulated startup failure"):
                    verify.main()
            self.assertFalse((evidence_dir / ".isolated-account").exists())

    def test_submissions_bind_work_asset_and_capability(self) -> None:
        work = {"id": "W1", "asset": {"id": "I1", "revision": 2}}
        complete = verify.complete_submission(work, summary="summary", execution="test", inferred_context=True)
        uncertain = verify.uncertain_submission(work)
        self.assertEqual(complete["asset_revision"], 2)
        self.assertEqual(complete["capability"]["id"], "module-lifecycle-controller")
        self.assertEqual(uncertain["status"], "uncertain")
        self.assertTrue(uncertain["uncertainty"])


if __name__ == "__main__":
    unittest.main()
