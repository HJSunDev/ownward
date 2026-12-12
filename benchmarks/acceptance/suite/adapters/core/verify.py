#!/usr/bin/env python3
from __future__ import annotations

import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
from typing import Any
import zipfile

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parents[3]))
sys.path.insert(0, str(HERE.parents[1]))
from support.ownward_mcp import MCPError, OwnwardRuntime, isolated_account_environment  # noqa: E402
import process_control  # noqa: E402

REPORT_SCHEMA = "ownward.core-baseline-report/v1"
REQUIRED_BACKUP_TABLES = frozenset({
    "store_compat",
    "payloads",
    "content_chunks",
    "assets",
    "explicit_links",
    "authority_header",
    "lexical_documents",
    "lexical_payload_ids",
    "postings",
    "semantic_jobs",
})
ALLOWED_NONEMPTY_BACKUP_TABLES = frozenset({
    "store_meta",
    "store_compat",
    "storage_migration",
    "payloads",
    "content_chunks",
    "assets",
    "asset_originals",
    "explicit_links",
    "authority_header",
    "access_header",
    "operation_receipts",
    "source_epochs",
    "reclaim_jobs",
    "purge_operations",
    "purge_targets",
    "lexical_documents",
    "lexical_payload_ids",
    "lexical_contexts",
    "lexical_stats",
    "postings",
    "semantic_jobs",
    "staging_owners",
    "reclaim_estimates",
    "sqlite_sequence",
})
STRIPPED_DERIVED_TABLES = (
    "vector_delta",
    "vector_members",
    "vector_filter_pages",
    "vector_blocks",
    "vectors",
    "organization_heads",
    "organization_headers",
    "organization_chunks",
    "dependencies",
    "organization_contexts",
    "organization_publications",
    "organization_current",
    "graph_links",
    "graph_units",
    "graph_names",
    "navigation_cursors",
    "organizations",
    "derived_reclaim",
    "controlled_copies",
    "invalidation_jobs",
    "derived_state",
    "generations",
    "organization_execution",
    "rebuild_state",
)


def require(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def canonical_sha256(value: Any) -> str:
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    temporary.replace(path)


def load_json(path: Path) -> dict[str, Any]:
    value = json.loads(path.read_text(encoding="utf-8"))
    require(isinstance(value, dict), f"JSON document is not an object: {path}")
    return value


def _isolated_account_environment(root: Path) -> dict[str, str]:
    return isolated_account_environment(os.environ, root)


def run_json(
    command: list[str],
    *,
    expected_success: bool = True,
    timeout: float = 180,
    env: dict[str, str] | None = None,
) -> tuple[dict[str, Any] | None, subprocess.CompletedProcess[str]]:
    try:
        completed = process_control.run(command, cwd=Path.cwd(), timeout=timeout, env=env)
    except process_control.ProcessTimeout as error:
        raise RuntimeError("command exceeded its wall-clock budget and its process tree was stopped") from error
    if expected_success:
        require(completed.returncode == 0, f"command failed: {command!r}\n{completed.stderr[-2000:]}")
        value = json.loads(completed.stdout)
        require(isinstance(value, dict), f"command returned invalid JSON: {command!r}")
        return value, completed
    require(completed.returncode != 0, f"command unexpectedly succeeded: {command!r}")
    return None, completed


def _resolve_active_sqlite(data: Path) -> tuple[str, Path]:
    pointer_path = data / "storage.json"
    marker_path = data / "assets" / "manifest.json"
    require(pointer_path.is_file() and marker_path.is_file(), "SQLite deployment pointer or isolation marker is missing")
    pointer = load_json(pointer_path)
    marker = load_json(marker_path)
    store_id = str(pointer.get("id", "")).strip()
    require(
        pointer.get("format") == "ownward.sqlite-storage/v1"
        and marker.get("format") == "ownward.deployment-marker/active-v1"
        and bool(store_id)
        and marker.get("id") == store_id,
        "SQLite deployment pointer and isolation marker are inconsistent",
    )
    db_path = data / "stores" / store_id / "ownward.sqlite"
    require(db_path.is_file(), "active SQLite database file is missing")
    return store_id, db_path


def generation_snapshot(data: Path) -> dict[str, Any]:
    store_id, db_path = _resolve_active_sqlite(data)
    conn = sqlite3.connect(f"file:{db_path.resolve().as_posix()}?mode=ro", uri=True)
    try:
        cur = conn.cursor()
        state_row = cur.execute("SELECT generation, epoch FROM derived_state WHERE singleton=1").fetchone()
        require(state_row is not None, "SQLite derived_state singleton is missing")
        active_generation, epoch = str(state_row[0]), int(state_row[1])
        gen_rows = list(cur.execute("SELECT seq, id, space, state FROM generations ORDER BY seq"))
        active_matches = [row for row in gen_rows if str(row[1]) == active_generation and str(row[3]) == "active"]
        require(len(active_matches) == 1, "active derived generation row is missing or not active")
        active_seq, _, active_space, _ = active_matches[0]
        org_rows = [
            [str(asset), int(rev), str(snap), str(status)]
            for asset, rev, snap, status in cur.execute(
                "SELECT asset, revision, snapshot, status FROM organizations WHERE gen_id=? AND state='active' ORDER BY asset",
                (int(active_seq),),
            )
        ]
        reclaim_count = int(cur.execute("SELECT count(*) FROM derived_reclaim").fetchone()[0])
        pointer = {"generation": active_generation, "epoch": epoch, "store_id": store_id}
        manifest = {"generation": active_generation, "embedding_space": str(active_space)}
        logical_state = {
            "store_id": store_id,
            "derived_state": [active_generation, epoch],
            "generations": [[str(gid), str(space), str(st)] for _seq, gid, space, st in gen_rows],
            "organizations": org_rows,
            "reclaim_count": reclaim_count,
        }
        return {
            "pointer": pointer,
            "pointer_sha256": canonical_sha256({"generation": active_generation}),
            "manifest": manifest,
            "manifest_sha256": canonical_sha256(manifest),
            "state_tree_sha256": canonical_sha256(logical_state),
            "generation_directories": [str(gid) for _seq, gid, _space, _st in gen_rows],
        }
    finally:
        conn.close()


def authoritative_assets_from_db(db_path: Path) -> list[dict[str, Any]]:
    conn = sqlite3.connect(f"file:{db_path.resolve().as_posix()}?mode=ro", uri=True)
    try:
        cur = conn.cursor()
        rows = list(cur.execute(
            "SELECT a.id, a.revision, a.created, a.updated, a.kind, a.payload, "
            "p.content_bytes, p.details_bytes, p.digest "
            "FROM searchable_assets a JOIN payloads p ON p.id = a.payload "
            "ORDER BY a.id"
        ))
        items: list[dict[str, Any]] = []
        for aid, rev, created, updated, kind, payload_id, expected_cb, expected_db, payload_digest in rows:
            content_bytes = b"".join(
                bytes(b) for (b,) in cur.execute(
                    "SELECT bytes FROM content_chunks WHERE payload=? AND part=0 ORDER BY ordinal",
                    (payload_id,),
                )
            )
            details_bytes = b"".join(
                bytes(b) for (b,) in cur.execute(
                    "SELECT bytes FROM content_chunks WHERE payload=? AND part=1 ORDER BY ordinal",
                    (payload_id,),
                )
            )
            require(
                len(content_bytes) == int(expected_cb) and len(details_bytes) == int(expected_db),
                f"authoritative asset chunk byte count mismatch for {aid}",
            )
            links = [
                {
                    "ordinal": int(ord_),
                    "target": str(tgt),
                    "qualifies": int(qual),
                    "start_rune": int(sr),
                    "end_rune": int(er),
                }
                for ord_, tgt, qual, sr, er in cur.execute(
                    "SELECT ordinal, target, qualifies, start_rune, end_rune FROM explicit_links WHERE payload=? ORDER BY ordinal",
                    (payload_id,),
                )
            ]
            items.append({
                "id": str(aid),
                "revision": int(rev),
                "created": str(created),
                "updated": str(updated),
                "kind": str(kind),
                "payload_digest": str(payload_digest),
                "content_bytes": len(content_bytes),
                "content_sha256": hashlib.sha256(content_bytes).hexdigest(),
                "details_bytes": len(details_bytes),
                "details_sha256": hashlib.sha256(details_bytes).hexdigest(),
                "explicit_links": links,
            })
        return items
    finally:
        conn.close()


def lexical_index_from_db(db_path: Path) -> dict[str, Any]:
    conn = sqlite3.connect(f"file:{db_path.resolve().as_posix()}?mode=ro", uri=True)
    try:
        cur = conn.cursor()
        tables = {str(r[0]) for r in cur.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        live_rows = list(cur.execute("SELECT id, payload FROM searchable_assets ORDER BY id"))
        reclaim_payloads: set[str] = set()
        if "reclaim_jobs" in tables:
            reclaim_payloads = {str(r[0]) for r in cur.execute("SELECT payload FROM reclaim_jobs")}
        live_payloads = {str(payload_id) for _aid, payload_id in live_rows}
        allowed_payloads = live_payloads | reclaim_payloads

        for table in ("lexical_documents", "lexical_payload_ids"):
            for (payload_val,) in cur.execute(f"SELECT payload FROM {table}"):
                require(
                    str(payload_val) in allowed_payloads,
                    f"orphan {table} row not bound to live asset or pending reclaim: {payload_val}",
                )
        orphan_postings = int(
            cur.execute(
                "SELECT count(*) FROM postings p LEFT JOIN lexical_payload_ids i ON i.id = p.payload WHERE i.id IS NULL"
            ).fetchone()[0]
        )
        require(orphan_postings == 0, f"orphan postings without lexical_payload_ids entry: {orphan_postings}")

        documents: dict[str, Any] = {}
        total_terms = 0
        for aid_raw, payload_raw in live_rows:
            aid = str(aid_raw)
            payload_id = str(payload_raw)
            doc_row = cur.execute(
                "SELECT asset, length FROM lexical_documents WHERE payload=?",
                (payload_id,),
            ).fetchone()
            require(
                doc_row is not None and str(doc_row[0]) == aid and int(doc_row[1]) > 0,
                f"lexical_documents missing or invalid length for asset {aid}: {doc_row}",
            )
            doc_len = int(doc_row[1])
            pid_row = cur.execute(
                "SELECT id FROM lexical_payload_ids WHERE payload=?",
                (payload_id,),
            ).fetchone()
            require(pid_row is not None, f"lexical_payload_ids missing row for asset {aid}")
            pid = int(pid_row[0])
            post_rows = list(
                cur.execute("SELECT term, frequency FROM postings WHERE payload=? ORDER BY term", (pid,))
            )
            actual_counts: dict[bytes, int] = {}
            for term_blob, freq_val in post_rows:
                term_bytes = bytes(term_blob)
                freq = int(freq_val)
                require(
                    len(term_bytes) == 32 and freq > 0,
                    f"invalid posting row for asset {aid}: term_len={len(term_bytes)} freq={freq}",
                )
                actual_counts[term_bytes] = freq
            require(
                len(actual_counts) > 0 and sum(actual_counts.values()) == doc_len,
                f"per-asset lexical postings mismatch for asset {aid}: sum_freq={sum(actual_counts.values())} doc_length={doc_len}",
            )
            total_terms += doc_len
            documents[aid] = {
                "length": doc_len,
                "postings": [[term.hex(), freq] for term, freq in sorted(actual_counts.items())],
            }

        if "lexical_stats" in tables:
            stats_row = cur.execute("SELECT documents, terms FROM lexical_stats WHERE singleton=1").fetchone()
            require(
                stats_row is not None and int(stats_row[0]) == len(live_rows) and int(stats_row[1]) == total_terms,
                f"lexical_stats mismatch: got {stats_row}, expected ({len(live_rows)}, {total_terms})",
            )
        return {
            "document_count": len(live_rows),
            "total_terms": total_terms,
            "documents": documents,
        }
    finally:
        conn.close()


def lexical_index_snapshot(data: Path) -> dict[str, Any]:
    _, db_path = _resolve_active_sqlite(data)
    return lexical_index_from_db(db_path)


def authoritative_assets_snapshot(data: Path) -> list[dict[str, Any]]:
    _, db_path = _resolve_active_sqlite(data)
    return authoritative_assets_from_db(db_path)


def verify_stripped_backup_db(db_path: Path) -> list[dict[str, Any]]:
    assets = authoritative_assets_from_db(db_path)
    conn = sqlite3.connect(f"file:{db_path.resolve().as_posix()}?mode=ro", uri=True)
    try:
        cur = conn.cursor()
        tables = {str(r[0]) for r in cur.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        quick = [str(r[0]) for r in cur.execute("PRAGMA quick_check")]
        require(quick == ["ok"], f"authority backup failed SQLite quick_check: {quick}")
        missing_required = sorted(REQUIRED_BACKUP_TABLES - tables)
        require(not missing_required, f"authority backup is missing required first-version tables: {missing_required}")
        for table in STRIPPED_DERIVED_TABLES:
            if table in tables:
                count = int(cur.execute(f"SELECT count(*) FROM {table}").fetchone()[0])
                require(count == 0, f"authority backup leaked derived rows in table {table}: {count}")
        for table in sorted(tables):
            if table not in ALLOWED_NONEMPTY_BACKUP_TABLES:
                count = int(cur.execute(f'SELECT count(*) FROM "{table}"').fetchone()[0])
                require(count == 0, f"authority backup leaked rows in unapproved table {table}: {count}")
        if "sqlite_sequence" in tables:
            seq_leak = int(
                cur.execute(
                    "SELECT count(*) FROM sqlite_sequence WHERE name IN ('generations','organizations','vector_blocks')"
                ).fetchone()[0]
            )
            require(seq_leak == 0, f"authority backup leaked derived sqlite_sequence counters: {seq_leak}")
        if "staging_owners" in tables:
            non_payload = int(cur.execute("SELECT count(*) FROM staging_owners WHERE kind != 'payload'").fetchone()[0])
            require(non_payload == 0, f"authority backup leaked non-payload staging_owners: {non_payload}")
        if "reclaim_estimates" in tables:
            non_payload_rec = int(cur.execute("SELECT count(*) FROM reclaim_estimates WHERE kind != 'payload'").fetchone()[0])
            require(non_payload_rec == 0, f"authority backup leaked non-payload reclaim_estimates: {non_payload_rec}")
        compat = {str(k): str(v) for k, v in cur.execute("SELECT key, value FROM store_compat")}
        require(compat.get("derived_state_mode") == "empty", "authority backup store_compat.derived_state_mode is not empty")
        for forbidden_key in ("derived_schema", "derived_layout", "vector_capability"):
            require(forbidden_key not in compat, f"authority backup retained derived compat key: {forbidden_key}")
        jobs = [(str(a), int(r), str(reason)) for a, r, reason in cur.execute("SELECT asset, revision, reason FROM semantic_jobs ORDER BY asset")]
        expected_jobs = [(item["id"], item["revision"], "restored") for item in assets]
        require(jobs == expected_jobs, f"authority backup semantic_jobs mismatch: {jobs} != {expected_jobs}")
        hdr_row = cur.execute("SELECT data FROM authority_header WHERE singleton=1").fetchone()
        require(hdr_row is not None, "authority backup omitted authority_header")
        hdr = json.loads(bytes(hdr_row[0]).decode("utf-8"))
        require(isinstance(hdr.get("schema"), str) and hdr["schema"].startswith("ownward."), "authority backup control schema is invalid")
    finally:
        conn.close()
    lexical_index_from_db(db_path)
    return assets


def complete_submission(work: dict[str, Any], *, summary: str, execution: str, inferred_context: bool = False) -> dict[str, Any]:
    analysis: dict[str, Any] = {"summary": summary, "cues": [{"text": "Project Atlas", "kind": "project"}], "topics": ["migration"]}
    if inferred_context:
        analysis["inferred_contexts"] = [
            {"key": "project", "value": "atlas", "confidence": 0.95, "evidence": "Project Atlas"}
        ]
    asset = work["asset"]
    return {
        "schema": "ownward.semantic-submission/v1", "work_id": work["id"], "asset_id": asset["id"],
        "asset_revision": asset["revision"],
        "capability": {"id": "module-lifecycle-controller", "version": "1", "execution": execution},
        "status": "complete", "analysis": analysis,
    }


def uncertain_submission(work: dict[str, Any]) -> dict[str, Any]:
    asset = work["asset"]
    return {
        "schema": "ownward.semantic-submission/v1", "work_id": work["id"], "asset_id": asset["id"],
        "asset_revision": asset["revision"],
        "capability": {"id": "module-lifecycle-controller", "version": "1", "execution": "uncertainty"},
        "status": "uncertain", "uncertainty": "The asset explicitly says the deployment window is not determined.",
        "analysis": {"summary": "Deployment window remains uncertain", "cues": [], "topics": ["deployment"]},
    }


def tool(runtime: OwnwardRuntime, name: str, arguments: dict[str, Any]) -> Any:
    client = runtime.semantic_client if name.startswith("ownward_semantic_") else runtime.client
    require(client is not None, "Ownward MCP client is unavailable")
    return client.call_tool(name, arguments)


def authoritative_read(runtime: OwnwardRuntime, asset_id: str) -> dict[str, Any]:
    read = tool(runtime, "ownward_read", {"id": asset_id})
    require(read.get("id") == asset_id and not read["has_more"], "incomplete authoritative fixture read")
    return {key: read.get(key) for key in (
        "id", "revision", "created_at", "updated_at", "content", "contexts", "explicit_relations",
        "source", "lifecycle_state", "retrieval_tier", "original",
    )}


def change_fixture_vector_space(target_bundle: Path) -> str:
    manifest = load_json(target_bundle / "manifest.json")
    manifest["capability"] = str(manifest["capability"]) + "-lifecycle-alternate"
    space = dict(manifest["space"])
    space["id"] = ""
    binding = {"capability": manifest["capability"], "model": manifest["model"], "runtime": manifest["runtime"], "space": space}
    encoded = json.dumps(binding, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    alternate_space = "emb_" + hashlib.sha256(encoded).hexdigest()[:32]
    manifest["space"]["id"] = alternate_space
    write_json(target_bundle / "manifest.json", manifest)
    return alternate_space


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--repository", type=Path, default=Path("."))
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--suite-version", required=True)
    parser.add_argument("--environment-sha256", required=True)
    parser.add_argument("--input-manifest-sha256", required=True)
    return parser.parse_args()


def main() -> None:
    started_at = datetime.now(timezone.utc).isoformat()
    args = parse_args()
    args.binary = args.binary.resolve()
    args.repository = args.repository.resolve()
    args.evidence_dir = args.evidence_dir.resolve()
    args.output = args.output.resolve()
    require(args.binary.is_file(), "release binary does not exist")
    require(not args.evidence_dir.exists(), "module lifecycle evidence directory must be new")
    version = subprocess.run([str(args.binary), "version"], check=True, capture_output=True, text=True, encoding="utf-8", timeout=30).stdout.strip()
    require(version == args.candidate, "release binary version differs from the candidate")
    bundle_manifest = load_json(args.binary.parent / "embedding" / "manifest.json")
    args.evidence_dir.mkdir(parents=True)
    data = args.evidence_dir / "data"
    account_env_root = args.evidence_dir / ".isolated-account"
    environment = _isolated_account_environment(account_env_root)
    try:
        _run_verification(
            args,
            started_at=started_at,
            version=version,
            bundle_manifest=bundle_manifest,
            data=data,
            account_env_root=account_env_root,
            environment=environment,
        )
    finally:
        try:
            shutil.rmtree(account_env_root)
        except OSError as error:
            print(f"Isolated fixture cleanup pending at {account_env_root}: {error}", file=sys.stderr)


def _run_verification(
    args: argparse.Namespace,
    *,
    started_at: str,
    version: str,
    bundle_manifest: dict[str, Any],
    data: Path,
    account_env_root: Path,
    environment: dict[str, str],
) -> None:
    contract: dict[str, Any] = {"schema": "ownward.module-lifecycle-evidence/v1"}

    with OwnwardRuntime(args.binary, data, environment) as runtime:
        created = tool(runtime, "ownward_create_batch", {"items": [
            {
                "content": "Project Atlas migration requires verified backups.",
                "contexts": [{"key": "project", "value": "atlas"}],
                "source": {"actor": "module-lifecycle", "ref": "atlas"},
            },
            {"content": "Project Atlas deployment window remains uncertain.", "source": {"actor": "module-lifecycle", "ref": "window"}},
        ]})
        results = created.get("results")
        require(isinstance(results, list) and len(results) == 2, "batch creation did not return two results")
        asset_ids = [str(value["result"]["id"]) for value in results]
        works = tool(runtime, "ownward_semantic_work", {"asset_ids": asset_ids}).get("work")
        require(isinstance(works, list) and len(works) == 2, "semantic work was not created for both assets")
        by_id = {str(work["asset"]["id"]): work for work in works}
        complete = complete_submission(by_id[asset_ids[0]], summary="Atlas migration backup requirement", execution="initial", inferred_context=True)
        uncertain = uncertain_submission(by_id[asset_ids[1]])
        accepted = tool(runtime, "ownward_semantic_submit_batch", {"submissions": [complete, uncertain]})
        accepted_results = accepted.get("results")
        require(isinstance(accepted_results, list) and [value.get("organization", {}).get("status") for value in accepted_results] == ["organized", "local_vector_ready"], "complete and uncertain semantic results were not preserved")
        require(accepted_results[1]["organization"].get("error") == uncertain["uncertainty"],
                "uncertain semantic result lost the reason supplied by its author")
        conflicting = json.loads(json.dumps(complete))
        conflicting["analysis"]["summary"] = "Conflicting replacement"
        conflict_rejected = False
        try:
            tool(runtime, "ownward_semantic_submit", {"submission": conflicting})
        except MCPError:
            conflict_rejected = True
        require(conflict_rejected, "conflicting semantic result was accepted")

        updated = tool(runtime, "ownward_update", {"id": asset_ids[0], "expected_revision": 1, "content": "Project Atlas migration requires verified backups and a tested restoration."})
        require(updated["revision"] == 2, "asset revision did not advance")
        stale_rejected = False
        try:
            tool(runtime, "ownward_semantic_submit", {"submission": complete})
        except MCPError:
            stale_rejected = True
        require(stale_rejected, "semantic result from the old asset revision was accepted")
        pending = tool(runtime, "ownward_read", {"id": asset_ids[0], "max_runes": 0})
        require(pending["organization"]["status"] in {"indexing", "local_vector_ready"}, "missing semantic capability was not exposed as pending")
        updated_work = tool(runtime, "ownward_semantic_work", {"asset_ids": [asset_ids[0]]})["work"][0]
        updated_submission = complete_submission(updated_work, summary="Atlas backup and restoration requirement", execution="reevaluation", inferred_context=True)
        reevaluated = tool(runtime, "ownward_semantic_submit", {"submission": updated_submission})
        require(reevaluated["organization"]["status"] == "organized", "semantic reevaluation did not recover organization")
        contract.update({"asset_ids": asset_ids, "initial_works": works, "accepted": accepted, "conflict_rejected": conflict_rejected, "stale_rejected": stale_rejected, "pending_without_semantics": pending, "updated_work": updated_work, "reevaluated": reevaluated})

    # Updating asset_ids[0] to revision 2 invalidates dependent candidate references on asset_ids[1] (derived/v5 dependency_changed);
    # drain maintenance and reevaluate asset_ids[1] against current inputs before verifying generation-switching rebuild.
    drained, _ = run_json([str(args.binary), "maintain", "--data-dir", str(data)], timeout=120, env=environment)
    require(drained is not None and drained.get("organized") == 1, "post-update maintenance lost ready semantic state")
    if drained.get("pending_work", 0) > 0:
        with OwnwardRuntime(args.binary, data, environment) as runtime:
            dep_pending = tool(runtime, "ownward_read", {"id": asset_ids[1], "max_runes": 0})
            require(dep_pending["organization"]["status"] in {"indexing", "local_vector_ready"}, "dependency invalidation did not expose dependent asset as pending")
            dep_work = tool(runtime, "ownward_semantic_work", {"asset_ids": [asset_ids[1]]})["work"][0]
            dep_reevaluated = tool(runtime, "ownward_semantic_submit", {"submission": uncertain_submission(dep_work)})
            require(dep_reevaluated["organization"]["status"] == "local_vector_ready" and bool(dep_reevaluated["organization"].get("error")), "dependent uncertain semantic reevaluation failed")
            contract["dependency_reevaluated"] = dep_reevaluated

    rebuild_command = [str(args.binary), "rebuild", "--data-dir", str(data)]
    first_rebuild, _ = run_json(rebuild_command, timeout=300, env=environment)
    require(first_rebuild is not None and first_rebuild.get("organized") == 1 and first_rebuild.get("local_vector_ready") == 1, "initial generation rebuild lost semantic state")
    before = generation_snapshot(data)

    outage_root = account_env_root / "release-fixture"
    outage_binary = outage_root / args.binary.name
    outage_root.mkdir()
    shutil.copy2(args.binary, outage_binary)
    shutil.copytree(args.binary.parent / "embedding", outage_root / "embedding")
    outage_manifest = load_json(outage_root / "embedding" / "manifest.json")
    runtime_entry = outage_root / "embedding" / str(outage_manifest["runtime"]["entry"])
    unavailable_runtime = runtime_entry.with_suffix(runtime_entry.suffix + ".unavailable")
    runtime_entry.replace(unavailable_runtime)
    _, failed = run_json([str(outage_binary), "rebuild", "--data-dir", str(data)], expected_success=False, timeout=120, env=environment)
    after_failure = generation_snapshot(data)
    require(after_failure["pointer_sha256"] == before["pointer_sha256"], "failed rebuild changed the active generation")
    unavailable_runtime.replace(runtime_entry)
    try:
        with OwnwardRuntime(outage_binary, data, environment) as outage_runtime:
            runtime_entry.replace(unavailable_runtime)
            durable = tool(outage_runtime, "ownward_read", {"id": asset_ids[0]})
            require(durable.get("revision") == 2, "embedding failure affected the authoritative asset")
            unavailable = tool(outage_runtime, "ownward_create", {
                "content": "Project Atlas recovery review is scheduled for Friday."
            })
            require(unavailable.get("organization", {}).get("status") == "indexing", "embedding outage did not preserve a pending asset")
            unavailable_id = str(unavailable["id"])
    finally:
        if unavailable_runtime.is_file() and not runtime_entry.exists():
            unavailable_runtime.replace(runtime_entry)

    recovered_rebuild, _ = run_json(rebuild_command, timeout=300, env=environment)
    require(recovered_rebuild is not None and recovered_rebuild.get("pending_work") == 2
            and recovered_rebuild.get("local_vector_ready") == 2 and recovered_rebuild.get("organized") == 1,
            "rebuild must requeue the uncertain source and the source written during the vector outage")
    _, recovered_db = _resolve_active_sqlite(data)
    conn = sqlite3.connect(recovered_db.resolve().as_uri() + "?mode=ro", uri=True)
    try:
        pending_ids = {row[0] for row in conn.execute("SELECT asset FROM semantic_jobs")}
        require(pending_ids == {asset_ids[1], unavailable_id}, "rebuild requeued the wrong source identities")
    finally:
        conn.close()
    with OwnwardRuntime(args.binary, data, environment) as runtime:
        recovered_work = tool(runtime, "ownward_semantic_work", {"asset_ids": [unavailable_id]})["work"][0]
        recovered_submission = complete_submission(recovered_work, summary="Friday recovery review", execution="embedding-recovery")
        recovered_semantics = tool(runtime, "ownward_semantic_submit", {"submission": recovered_submission})
        require(recovered_semantics["organization"]["status"] == "organized", "recovered embedding did not complete semantic organization")
        contract["embedding_recovery"] = {"work": recovered_work, "result": recovered_semantics}

    alternate_binary = outage_binary
    alternate_space = change_fixture_vector_space(outage_root / "embedding")
    require(alternate_space != bundle_manifest["space"]["id"], "alternate vector space was not distinct")
    isolation_before = generation_snapshot(data)
    mismatch_rejected = False
    try:
        with OwnwardRuntime(alternate_binary, data, environment):
            pass
    except MCPError:
        mismatch_rejected = True
    require(mismatch_rejected, "release accepted a vector space not sealed by its composition")
    isolation_after = generation_snapshot(data)
    require(isolation_after["state_tree_sha256"] == isolation_before["state_tree_sha256"], "vector space mismatch changed derived state")
    contract["space_isolation"] = {
        "alternate_space": alternate_space,
        "rejected_before_open": True,
        "state_unchanged": True,
    }

    final_rebuild, _ = run_json(rebuild_command, timeout=300, env=environment)
    require(final_rebuild is not None and final_rebuild.get("organized") == 2 and final_rebuild.get("local_vector_ready") == 1, "final capability recovery did not restore all organization states")
    after = generation_snapshot(data)
    require(after["pointer_sha256"] != before["pointer_sha256"], "successful recovery did not switch generations")
    require(len(after["generation_directories"]) == 1, "old derived generations were not reclaimed")
    require(after["manifest"].get("embedding_space") == bundle_manifest["space"]["id"], "active generation is not bound to the release vector space")
    source_information: dict[str, dict[str, Any]] = {}
    with OwnwardRuntime(args.binary, data, environment) as runtime:
        statuses = [tool(runtime, "ownward_read", {"id": value, "max_runes": 0})["organization"]["status"] for value in [*asset_ids, unavailable_id]]
        require(statuses == ["organized", "local_vector_ready", "organized"], "final module states differ after restart")
        search = tool(runtime, "ownward_search", {"query": "Which project needs backup and restoration verification?", "limit": 5})
        require(any("semantic" in item.get("signals", []) for item in search.get("results", [])), "recovered vector capability did not participate in retrieval")
        source_information = {
            value: authoritative_read(runtime, value)
            for value in [*asset_ids, unavailable_id]
        }
        contract["final_statuses"] = statuses

    source_assets = authoritative_assets_snapshot(data)
    source_lexical = lexical_index_snapshot(data)
    source_asset_files = {
        "authoritative_assets_sha256": canonical_sha256(source_assets),
        "asset_count": len(source_assets),
    }
    backup_path = args.evidence_dir / "independent-backup.ownward"
    backup_result, _ = run_json(
        [str(args.binary), "backup", "--data-dir", str(data), "--output", str(backup_path)],
        timeout=120,
        env=environment,
    )
    require(backup_result is not None and Path(str(backup_result.get("backup", ""))).resolve() == backup_path, "production backup did not return the independent archive")
    extracted_backup_db = args.evidence_dir / ".backup-inspect.sqlite"
    try:
        with zipfile.ZipFile(backup_path) as archive:
            backup_entries = sorted(archive.namelist())
            require(backup_entries == ["ownward.sqlite", "storage.json"], "authority backup contains derived or runtime state")
            backup_manifest = json.loads(archive.read("storage.json"))
            require(backup_manifest.get("format") == "ownward.sqlite-backup/v1", "authority backup schema changed")
            sqlite_bytes = archive.read("ownward.sqlite")
            require(
                hashlib.sha256(sqlite_bytes).hexdigest() == backup_manifest.get("sha256"),
                "authority backup member digest changed",
            )
            extracted_backup_db.write_bytes(sqlite_bytes)
        backup_assets = verify_stripped_backup_db(extracted_backup_db)
        backup_lexical = lexical_index_from_db(extracted_backup_db)
        require(backup_assets == source_assets, "backup asset bytes differ from the authoritative source")
        require(backup_lexical == source_lexical, "backup deterministic lexical index differs from the authoritative source")
    finally:
        for suffix in ("", "-wal", "-shm"):
            temp_item = Path(str(extracted_backup_db) + suffix)
            if temp_item.exists():
                temp_item.unlink()

    # Verify true assets-only full derived rebuild: wipe ALL derived tables INCLUDING
    # lexical_documents, lexical_payload_ids, lexical_contexts, postings, lexical_stats,
    # organizations, generations, derived_state, vectors, vector_blocks, vector_filter_pages,
    # graph_*, and semantic_jobs on an isolated copy, then rebuild from authoritative assets alone!
    assets_only_data = args.evidence_dir / "assets-only-rebuild-data"
    shutil.copytree(data, assets_only_data)
    _, assets_only_db = _resolve_active_sqlite(assets_only_data)
    wipe_conn = sqlite3.connect(str(assets_only_db))
    try:
        wipe_conn.execute("PRAGMA foreign_keys=OFF")
        wipe_tables = {
            str(r[0])
            for r in wipe_conn.execute("SELECT name FROM sqlite_master WHERE type='table'")
        }
        for derived_tbl in (
            *STRIPPED_DERIVED_TABLES,
            "postings",
            "lexical_contexts",
            "lexical_payload_ids",
            "lexical_documents",
            "lexical_stats",
            "semantic_jobs",
        ):
            if derived_tbl in wipe_tables:
                wipe_conn.execute(f'DELETE FROM "{derived_tbl}"')
        wipe_conn.commit()
    finally:
        wipe_conn.close()
    wiped_check = sqlite3.connect(f"file:{assets_only_db.resolve().as_posix()}?mode=ro", uri=True)
    try:
        require(
            int(wiped_check.execute("SELECT count(*) FROM postings").fetchone()[0]) == 0
            and int(wiped_check.execute("SELECT count(*) FROM lexical_documents").fetchone()[0]) == 0
            and int(wiped_check.execute("SELECT count(*) FROM organizations").fetchone()[0]) == 0,
            "assets-only rebuild fixture retained derived rows before rebuild",
        )
    finally:
        wiped_check.close()
    assets_only_rebuild, _ = run_json(
        [str(args.binary), "rebuild", "--data-dir", str(assets_only_data)],
        timeout=300,
        env=environment,
    )
    require(
        assets_only_rebuild is not None and assets_only_rebuild.get("local_vector_ready") == 3 and assets_only_rebuild.get("pending_work") == 3,
        f"assets-only full derived rebuild did not restore pending organization work: {assets_only_rebuild}",
    )
    require(
        authoritative_assets_snapshot(assets_only_data) == source_assets,
        "assets-only full derived rebuild altered authoritative assets",
    )
    require(
        lexical_index_snapshot(assets_only_data) == source_lexical,
        "assets-only full derived rebuild did not restore exact deterministic lexical index",
    )
    assets_only_backup = args.evidence_dir / ".assets-only-rebuilt.ownward"
    try:
        run_json(
            [str(args.binary), "backup", "--data-dir", str(assets_only_data), "--output", str(assets_only_backup)],
            timeout=120,
            env=environment,
        )
        rebuilt_inspect_db = args.evidence_dir / ".assets-only-inspect.sqlite"
        try:
            with zipfile.ZipFile(assets_only_backup) as archive:
                rebuilt_inspect_db.write_bytes(archive.read("ownward.sqlite"))
            require(
                verify_stripped_backup_db(rebuilt_inspect_db) == source_assets
                and lexical_index_from_db(rebuilt_inspect_db) == source_lexical,
                "backup after assets-only full derived rebuild failed lexical or asset verification",
            )
        finally:
            for suffix in ("", "-wal", "-shm"):
                temp_item = Path(str(rebuilt_inspect_db) + suffix)
                if temp_item.exists():
                    temp_item.unlink()
    finally:
        if assets_only_backup.exists():
            assets_only_backup.unlink()
        shutil.rmtree(assets_only_data, ignore_errors=True)

    restored_data = args.evidence_dir / "blank-restored-data"
    require(not restored_data.exists(), "restore destination was not blank")
    restore_result, _ = run_json(
        [str(args.binary), "restore", "--data-dir", str(restored_data), "--backup", str(backup_path)],
        timeout=300,
        env=environment,
    )
    require(
        restore_result is not None
        and restore_result.get("restored") == str(backup_path) and bool(restore_result.get("system_id")),
        "blank restore did not confirm the requested archive and restored system identity",
    )
    restored_assets = authoritative_assets_snapshot(restored_data)
    restored_lexical = lexical_index_snapshot(restored_data)
    restored_asset_files = {
        "authoritative_assets_sha256": canonical_sha256(restored_assets),
        "asset_count": len(restored_assets),
    }
    require(
        restored_assets == source_assets and restored_asset_files == source_asset_files,
        "restored authoritative asset bytes differ from the backup source",
    )
    require(
        restored_lexical == source_lexical,
        "restored deterministic lexical index differs from the backup source",
    )
    restored_generation = generation_snapshot(restored_data)
    require(restored_generation["manifest"].get("embedding_space") == bundle_manifest["space"]["id"], "restored generation belongs to another vector space")

    with OwnwardRuntime(args.binary, restored_data, environment) as runtime:
        restored_information = {
            value: authoritative_read(runtime, value)
            for value in [*asset_ids, unavailable_id]
        }
        require(restored_information == source_information, "restored information identity, content, revision, or explicit semantics changed")
        restore_initial_statuses = [tool(runtime, "ownward_read", {"id": value, "max_runes": 0})["organization"]["status"] for value in [*asset_ids, unavailable_id]]
        require(len(restore_initial_statuses) == 3 and all(state in {"indexing", "local_vector_ready"} for state in restore_initial_statuses), "restored assets did not expose the required semantic work")
        restored_works = tool(runtime, "ownward_semantic_work", {"asset_ids": [*asset_ids, unavailable_id]})["work"]
        require(len(restored_works) == 3, "current semantic capability could not obtain every restored work item")
        restored_by_id = {str(work["asset"]["id"]): work for work in restored_works}
        restored_submissions = [
            complete_submission(restored_by_id[asset_ids[0]], summary="Atlas backup and restoration requirement", execution="blank-restore", inferred_context=True),
            uncertain_submission(restored_by_id[asset_ids[1]]),
            complete_submission(restored_by_id[unavailable_id], summary="Friday recovery review", execution="blank-restore"),
        ]
        restored_organization = tool(runtime, "ownward_semantic_submit_batch", {"submissions": restored_submissions})
        require(
            [value.get("organization", {}).get("status") for value in restored_organization.get("results", [])] == ["organized", "local_vector_ready", "organized"],
            "current semantic capability did not rebuild restored organization state",
        )
        restored_statuses = [tool(runtime, "ownward_read", {"id": value, "max_runes": 0})["organization"]["status"] for value in [*asset_ids, unavailable_id]]
        require(restored_statuses == ["organized", "local_vector_ready", "organized"], "restored organization states differ after semantic reorganization")
        rules = tool(runtime, "ownward_rules", {})
        require(isinstance(rules, dict) and str(rules.get("rules", "")).strip(), "restored product did not expose collaboration rules")
        restored_search = tool(runtime, "ownward_search", {"query": "Project Atlas backup and restoration requirement", "limit": 5})
        require(any(item.get("id") == asset_ids[0] for item in restored_search.get("results", [])), "restored assets are not searchable")
        created_after_restore = tool(runtime, "ownward_create", {
            "content": "Project Atlas restored environment requires a quarterly recovery drill.",
            "source": {"actor": "module-lifecycle", "ref": "post-restore"},
        })
        created_id = str(created_after_restore["id"])
        created_work = tool(runtime, "ownward_semantic_work", {"asset_ids": [created_id]})["work"][0]
        created_submission = complete_submission(created_work, summary="Quarterly recovery drill", execution="post-restore-create", inferred_context=True)
        created_organized = tool(runtime, "ownward_semantic_submit", {"submission": created_submission})
        require(created_organized["organization"]["status"] == "organized", "restored environment could not organize a new asset")
        updated_after_restore = tool(runtime, "ownward_update", {
            "id": created_id,
            "expected_revision": 1,
            "content": "Project Atlas restored environment requires a monthly recovery drill.",
        })
        require(updated_after_restore["revision"] == 2, "restored environment could not update an asset")
        updated_work = tool(runtime, "ownward_semantic_work", {"asset_ids": [created_id]})["work"][0]
        updated_submission = complete_submission(updated_work, summary="Monthly recovery drill", execution="post-restore-update", inferred_context=True)
        updated_organized = tool(runtime, "ownward_semantic_submit", {"submission": updated_submission})
        require(updated_organized["organization"]["status"] == "organized", "restored environment could not reorganize an updated asset")
        updated_read = tool(runtime, "ownward_read", {"id": created_id})
        require(updated_read["revision"] == 2 and "monthly recovery drill" in updated_read["content"], "restored update was not durably readable")

    with OwnwardRuntime(args.binary, restored_data, environment) as runtime:
        independent_read = tool(runtime, "ownward_read", {"id": created_id})
        independent_search = tool(runtime, "ownward_search", {"query": "monthly recovery drill", "limit": 5})
        require(
            independent_read["revision"] == 2 and any(item.get("id") == created_id for item in independent_search.get("results", [])),
            "an independent restored session could not use the post-restore mutation",
        )

    recovery_contract = {
        "schema": "ownward.recovery-evidence/v1",
        "source_asset_files": source_asset_files,
        "source_information": source_information,
        "backup_entries": backup_entries,
        "backup_sha256": sha256(backup_path),
        "restore_destination_was_blank": True,
        "restore_result": restore_result,
        "restored_asset_files_before_mutation": restored_asset_files,
        "restored_information_before_mutation": restored_information,
        "restore_initial_statuses": restore_initial_statuses,
        "restored_semantic_work_count": len(restored_works),
        "restored_organization": restored_organization,
        "restored_statuses": restored_statuses,
        "restored_generation": restored_generation,
        "rules_sha256": hashlib.sha256(str(rules["rules"]).encode("utf-8")).hexdigest(),
        "restored_search_ids": [item.get("id") for item in restored_search.get("results", [])],
        "post_restore_mutation": {
            "id": created_id,
            "revision": independent_read["revision"],
            "content_sha256": hashlib.sha256(independent_read["content"].encode("utf-8")).hexdigest(),
            "organization_status": updated_organized["organization"]["status"],
            "independent_search_ids": [item.get("id") for item in independent_search.get("results", [])],
        },
    }

    asset_evidence = args.evidence_dir / "asset-log.jsonl"
    asset_evidence.write_text(
        "\n".join(json.dumps(item, ensure_ascii=False, sort_keys=True) for item in source_assets) + "\n",
        encoding="utf-8",
    )
    before["failed_rebuild"] = {"returncode": failed.returncode, "stderr_sha256": hashlib.sha256(failed.stderr.encode("utf-8")).hexdigest()}
    before["after_failure_pointer_sha256"] = after_failure["pointer_sha256"]
    before["authoritative_asset_after_failure"] = {"id": durable["id"], "revision": durable["revision"], "content_sha256": hashlib.sha256(durable["content"].encode("utf-8")).hexdigest()}
    before_path = args.evidence_dir / "generation-before-failure.json"
    after_path = args.evidence_dir / "generation-after-recovery.json"
    contract_path = args.evidence_dir / "semantic-contract.json"
    recovery_path = args.evidence_dir / "recovery-contract.json"
    write_json(before_path, before)
    write_json(after_path, after)
    write_json(contract_path, contract)
    write_json(recovery_path, recovery_contract)
    shutil.rmtree(data)
    shutil.rmtree(restored_data)
    checks = [
        "derived-generation-atomic-switch", "derived-generation-failure-fallback", "old-generation-reclamation",
        "embedding-capability-generation-consistency", "embedding-space-isolation", "embedding-unavailable-safe-degradation",
        "embedding-recovery", "semantic-work-version-binding", "semantic-provenance-and-evidence", "semantic-uncertainty",
        "semantic-conflict-rejection", "semantic-stale-result-rejection", "semantic-unavailable-safe-degradation",
        "semantic-recovery-reevaluation", "asset-only-independent-backup", "blank-environment-restore",
        "asset-byte-equivalence", "assets-only-derived-rebuild", "post-restore-core-closure",
    ]
    invariant_names = (
        "asset_preservation", "asset_update", "backup_restore", "derived_rebuild",
        "stable_identity", "disposable_derived_state", "replaceable_model",
    )
    report = {
        "schema": REPORT_SCHEMA,
        "suite_version": args.suite_version,
        "candidate": args.candidate,
        "binary_sha256": sha256(args.binary),
        "environment": {"sha256": args.environment_sha256},
        "inputs": {"sha256": args.input_manifest_sha256},
        "invariants": {name: True for name in invariant_names},
        "passed": True,
        "started_at": started_at,
        "finished_at": datetime.now(timezone.utc).isoformat(),
        "details": {
            "release_binary_version": version,
            "embedding_space": bundle_manifest["space"]["id"],
            "evidence": {
                "asset_log": {"path": str(asset_evidence), "sha256": sha256(asset_evidence)},
                "generation_before_failure": {"path": str(before_path), "sha256": sha256(before_path)},
                "generation_after_recovery": {"path": str(after_path), "sha256": sha256(after_path)},
                "semantic_contract": {"path": str(contract_path), "sha256": sha256(contract_path)},
                "backup_archive": {"path": str(backup_path), "sha256": sha256(backup_path)},
                "recovery_contract": {"path": str(recovery_path), "sha256": sha256(recovery_path)},
            },
            "checks": [{"name": name, "passed": True} for name in checks],
        },
    }
    write_json(args.output, report)
    print(json.dumps(report, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
