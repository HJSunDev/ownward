#!/usr/bin/env python3
from __future__ import annotations

import argparse
import copy
from concurrent.futures import ThreadPoolExecutor
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any

HERE = Path(__file__).resolve().parent
SUITE = HERE.parents[1]
REPOSITORY = SUITE.parents[2]


def _load_module(name: str, path: Path) -> Any:
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load adapter: {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def require(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


session_trace = _load_module("ownward_suite_external_intelligence_session", HERE / "external_intelligence_session.py")
resource = _load_module("ownward_suite_resource", SUITE / "adapters" / "product_resource" / "verify.py")
support = _load_module("ownward_suite_mcp_support", REPOSITORY / "benchmarks" / "support" / "ownward_mcp.py")
process_control = _load_module("ownward_suite_process_control", SUITE / "process_control.py")
for dependency_root in (REPOSITORY / "benchmarks" / "support", REPOSITORY / "benchmarks" / "longmemeval_s"):
    if str(dependency_root) not in sys.path:
        sys.path.insert(0, str(dependency_root))
import external_intelligence  # noqa: E402
import external_intelligence_runtime  # noqa: E402

SCENARIO_WORKERS = 4


def _scenario_runtime_environment(args: argparse.Namespace, account_root: Path) -> dict[str, str]:
    environment = support.isolated_account_environment(os.environ, account_root)
    budget = getattr(args, "host_budget", None)
    if budget is not None:
        per_runtime = int(budget.per_runtime_gomaxprocs)
    else:
        cpu_count = external_intelligence._host_logical_cpus()
        usable_cpus, _reserved = external_intelligence.usable_cpu_budget(cpu_count)
        per_runtime = max(1, min(4, usable_cpus // SCENARIO_WORKERS))
    try:
        explicit = int(environment.get("GOMAXPROCS", "0"))
        if explicit > 0:
            per_runtime = min(per_runtime, explicit)
    except ValueError:
        pass
    environment["GOMAXPROCS"] = str(per_runtime)
    return environment
PREFLIGHT_SAFETY_FACTOR = 1.25
PREFLIGHT_MAXIMUM_WALL_SECONDS = 1800.0
PREFLIGHT_REQUIRED_MARGIN_SECONDS = 300.0
SEMANTIC_TOOLS = ("ownward_semantic_work", "ownward_semantic_submit")
QUERY_TOOLS = ("ownward_search", "ownward_read", "ownward_navigate")
MAX_SEMANTIC_STAGE_ATTEMPTS = 3
MAX_QUERY_ATTEMPTS = 3
MAX_PREFLIGHT_INFRASTRUCTURE_RECOVERIES = 1
KNOWN_INFRASTRUCTURE_FAILURE_SIGNATURES = {
    "models-manager-child-exit-timeout": (
        "codex_models_manager",
        "timeout waiting for child process to exit",
    ),
}
WARM_READINESS_REQUIRED_CONSECUTIVE = 3
WARM_READINESS_MAX_SAMPLES = 12
WARM_READINESS_PROBE_STEMS = (
    "Readiness probe for an independent local memory search before the bound measurement. ",
    "Preparation probe exercising the public embedding and retrieval path with neutral text. ",
    "Stability probe confirming that comparable semantic-search work is consistently warm. ",
)


class ExternalIntelligenceStageTimeout(RuntimeError):
    def __init__(self, message: str, trace: Any, elapsed_seconds: float) -> None:
        super().__init__(message)
        self.trace = trace
        self.elapsed_seconds = elapsed_seconds


class QueryAttemptRejected(RuntimeError):
    pass


class WarmReadinessError(RuntimeError):
    def __init__(self, message: str, samples_ms: list[float]) -> None:
        super().__init__(message)
        self.samples_ms = list(samples_ms)


def query_require(condition: bool, message: str) -> None:
    if not condition:
        raise QueryAttemptRejected(message)


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def json_sha256(value: Any) -> str:
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def load_json(path: Path) -> dict[str, Any]:
    value = json.loads(path.read_text(encoding="utf-8"))
    require(isinstance(value, dict), f"JSON document is not an object: {path}")
    return value


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    with temporary.open("w", encoding="utf-8", newline="\n") as stream:
        stream.write(json.dumps(value, ensure_ascii=False, indent=2) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temporary, path)


def _safe_reset(path: Path, parent: Path) -> None:
    if not path.exists():
        return
    resolved = path.resolve()
    require(resolved.parent == parent.resolve(), f"refusing to clear unexpected path: {resolved}")
    shutil.rmtree(resolved)


def _cleanup_temporary(path: Path) -> None:
    last_error: OSError | None = None
    for _ in range(20):
        try:
            shutil.rmtree(path)
            return
        except FileNotFoundError:
            return
        except OSError as error:
            last_error = error
            time.sleep(0.1)
    assert last_error is not None
    raise last_error


def _scrub_ephemeral_runtime_roots(root: Path) -> None:
    if not root.exists():
        return
    resolved_root = root.resolve()
    temporary_roots = [
        path
        for path in root.rglob("codex-*")
        if path.is_dir() and path.parent.name.startswith("attempt-")
    ]
    for path in sorted(temporary_roots, key=lambda value: len(value.parts), reverse=True):
        resolved = path.resolve()
        require(
            not path.is_symlink() and resolved != resolved_root and resolved_root in resolved.parents,
            f"refusing to scrub unexpected external-intelligence temporary root: {resolved}",
        )
        _cleanup_temporary(resolved)


def _run_external_intelligence(
    args: argparse.Namespace,
    *,
    client: Any,
    stage: Path,
    prompt: str,
    schema: dict[str, Any],
    endpoint: str,
    bearer_token: str,
    timeout_seconds: float,
    enabled_tools: tuple[str, ...],
) -> tuple[dict[str, Any], Any, float]:
    stage.mkdir(parents=True, exist_ok=True)
    output = stage / "output.json"
    events = stage / "events.jsonl"
    work = stage / "work"
    require(not output.exists() and not events.exists() and not work.exists(), f"external-intelligence stage is not blank: {stage}")
    tool_session = session_trace.DynamicToolSession(client, enabled_tools)
    role = "semantic" if set(enabled_tools) == set(SEMANTIC_TOOLS) else "reader"
    profile = args.external_roles[role]
    lifecycle = external_intelligence.InvocationLifecycle(
        retrieval_mode="external-agent-progressive/v1",
        tool_manifest_identity=tool_session.tool_manifest_identity,
        dynamic_tools=tool_session.dynamic_tools,
        tool_handler=tool_session.call,
        base_instructions="Use only the supplied Ownward tools and return the requested structured JSON.",
        reset_attempt=tool_session.reset,
        restore=tool_session.restore,
        report=tool_session.report,
    )
    lifecycle_root = stage / "external-intelligence"
    started = time.perf_counter()
    try:
        value, _usage = external_intelligence.ExternalIntelligenceExecutor(args.external_transport).invoke(
            role=role, prompt=prompt, schema=schema, stage=lifecycle_root,
            model=profile["model"], effort=profile["reasoning_effort"],
            timeout_seconds=timeout_seconds, attempts=3, lifecycle=lifecycle,
        )
        elapsed = time.perf_counter() - started
        write_json(output, value)
        session_id = external_intelligence.canonical_sha256({
            "stage": str(stage.resolve()), "request": load_json(lifecycle_root / "request.json")["identity"]
        })
        events.write_text(tool_session.events(session_id), encoding="utf-8")
        (stage / "stderr.txt").write_text("", encoding="utf-8")
        work.mkdir()
        return value, tool_session.trace(session_id), elapsed
    except external_intelligence.ExternalIntelligenceError as error:
        elapsed = time.perf_counter() - started
        session_id = external_intelligence.canonical_sha256({"stage": str(stage.resolve()), "failed": True})
        events.write_text(tool_session.events(session_id), encoding="utf-8")
        (stage / "stderr.txt").write_text(str(error), encoding="utf-8")
        work.mkdir(exist_ok=True)
        raise ExternalIntelligenceStageTimeout(str(error), tool_session.trace(session_id), elapsed) from error
    finally:
        del endpoint, bearer_token


RELATION_CONTRACT = {
    "direction": "Every relation is stated as source_id TYPE target_id.",
    "types": {
        "same_as": "The source and target express the same underlying information.",
        "broader_than": "The source is a broader category or concept than the target.",
        "narrower_than": "The source is a narrower category or concept than the target.",
        "part_of": "The source is a component of the target mechanism, structure, process, system, or topic.",
        "has_part": "The source contains the target as a component.",
        "supports": "The source provides evidence, a mechanism, a condition, a method, or a solution for the target.",
        "contradicts": "The source and target make claims that cannot both hold in the stated context.",
        "derived_from": "The source conclusion, choice, or practice is derived from the target basis.",
        "applies_in": "The source is applicable in the context represented by the target.",
        "related_to": "The source and target have a direct semantic relation for which no other type is accurate.",
    },
}


def _semantic_prompt(asset_id: str, args: argparse.Namespace) -> str:
    provider = str(getattr(args, "external_provider", "legacy-provider"))
    roles = getattr(args, "external_roles", None)
    semantic_model = (
        str(roles["semantic"]["model"])
        if isinstance(roles, dict)
        else str(getattr(args, "codex_model", "legacy-model"))
    )
    return f"""Act only as Ownward's external semantic capability. The tool definitions are already loaded. Immediately use the semantic tools; do not use shell, files, web, query, read, navigation, status, mutation, or any other product capability. The only valid product calls in this stage are one `ownward_semantic_work` followed by one successful `ownward_semantic_submit` (plus at most two corrected submit retries after schema rejection).

Call `ownward_semantic_work` once with exactly this one asset ID:
{json.dumps([asset_id], ensure_ascii=False)}

Analyze only the returned asset and candidate contexts. Do not infer from a query, expected answer, test truth, or outside knowledge. Do one bounded pass over the strongest candidate evidence; do not exhaustively compare every candidate. Immediately call `ownward_semantic_submit` with exactly one top-level argument named `submission`. Its value must use this exact field nesting; replace placeholders only with values copied from the work item and your analysis:
{{"submission":{{"schema":"ownward.semantic-submission/v1","work_id":"<work.id>","asset_id":"<work.asset.id>","asset_revision":<work.asset.revision>,"capability":{{"id":"external-intelligence/{provider}","version":"{semantic_model}","execution":"ownward-product-dataset-v1"}},"status":"complete","analysis":{{"summary":"<summary>","topics":[],"cues":[],"inferred_contexts":[],"relations":[]}}}}}}
Keep `schema`, `work_id`, `asset_id`, `asset_revision`, `capability`, and `status` inside `submission`; keep `summary`, `topics`, `cues`, `inferred_contexts`, and `relations` inside `submission.analysis`. Never move those fields to the tool-call root or alongside `analysis`. Correct and retry a rejected submission at most twice.

Do not create a plan or todo list. After `ownward_semantic_work`, inspect each returned candidate once. If no explicit relation is already justified by the asset and those candidates, immediately submit complete with no relation; do not keep deliberating over the relation taxonomy.

Use this relation contract exactly:
{json.dumps(RELATION_CONTRACT, ensure_ascii=False, separators=(',', ':'))}

Relations must target candidates supplied for the same work item and must cite explicit evidence. Prefer the single most precise relation; topical similarity alone is not a relation. If the content is understandable but no reliable relation exists, submit complete with no relation. Submit uncertain only when the asset's basic meaning cannot be understood reliably.

Hard completion contract: a successful `ownward_semantic_submit` is mandatory before returning. Never continue analysis in place of submitting. If one bounded pass cannot justify a relation, immediately use the no-relation or uncertain outcome above; an omitted submission invalidates the attempt.

Return processed=1 and the number submitted as uncertain."""


def _query_prompt(question: str) -> str:
    return f"""Use only the connected Ownward read tools. Do not use shell, files, web, prior knowledge, or mutation tools.

Answer this question by actively searching Ownward, following useful relations when needed, and reading every item used as evidence:
{question}

Return `information_ids` containing only the stable IDs that jointly support the answer, and `answer_facts` containing the exact complete `content` copied from the corresponding successful reads. The arrays must have the same length and matching order: `answer_facts[i]` must be the unedited read content of `information_ids[i]`. Never answer from or paraphrase a search or navigation summary. Do not include irrelevant or merely related facts.

Before answering, identify every distinct fact requested by the question and ensure each one has a successfully read evidence item. Treat intermediate or modifying clauses as required parts of the answer; a response that covers only the beginning and end of a multi-part question is incomplete.

Use this ID-safe sequence: search first; copy only the exact top-level `id` field of a returned result; pass that copied value unchanged to `ownward_read.id` or `ownward_navigate.start_ids`; then answer once every supporting item has been read. Never construct, infer, transform, autocomplete, or copy an ID from the question, content, source metadata, or relation text. Use only `ownward_search`, `ownward_read`, and `ownward_navigate`.

Work efficiently: when a search already returns enough distinct candidate summaries to answer, read each candidate once and answer immediately; do not search again or navigate. Search again or navigate only when the current results do not expose enough supporting candidates. Aim to finish within eight Ownward calls, stop calling tools as soon as the supporting facts are complete, and recover from a failed read only through IDs actually observed from Ownward. The stage has a fixed wall-clock budget and every call remains in the evidence trace."""


SEMANTIC_SCHEMA = {
    "type": "object", "additionalProperties": False, "required": ["processed", "uncertain"],
    "properties": {"processed": {"type": "integer", "minimum": 0}, "uncertain": {"type": "integer", "minimum": 0}},
}
ANSWER_SCHEMA = {
    "type": "object", "additionalProperties": False, "required": ["information_ids", "answer_facts"],
    "properties": {
        "information_ids": {"type": "array", "items": {"type": "string"}},
        "answer_facts": {"type": "array", "items": {"type": "string"}},
    },
}


def _validated_answer(answer: dict[str, Any]) -> tuple[list[str], list[str]]:
    information_ids = answer.get("information_ids")
    facts = answer.get("answer_facts")
    query_require(isinstance(information_ids, list) and information_ids and all(isinstance(value, str) and value for value in information_ids), "query agent returned invalid information IDs")
    query_require(isinstance(facts, list) and facts and all(isinstance(value, str) and value for value in facts), "query agent returned invalid answer facts")
    query_require(len(information_ids) == len(set(information_ids)), "query agent returned duplicate information IDs")
    query_require(len(facts) == len(set(facts)), "query agent returned duplicate answer facts")
    query_require(len(information_ids) == len(facts), "query agent evidence IDs and answer facts are not one-to-one")
    return information_ids, facts


def _public_result_ids(call: Any) -> set[str]:
    result = call.result
    if not isinstance(result, dict):
        return set()
    if call.name == "ownward_search":
        values = result.get("results")
    elif call.name == "ownward_read":
        information = result.get("information")
        values = [information] if isinstance(information, dict) else None
    elif call.name == "ownward_navigate":
        navigation = result.get("result")
        values = navigation.get("nodes") if isinstance(navigation, dict) else None
    else:
        return set()
    if not isinstance(values, list):
        return set()
    return {
        identifier
        for value in values
        if isinstance(value, dict)
        and isinstance((identifier := value.get("id")), str)
        and identifier
    }


def _query_trace_metrics(trace: Any) -> dict[str, int]:
    require(not trace.bypassed and trace.calls, "query agent bypassed Ownward")
    allowed_calls = set(QUERY_TOOLS)
    require(all(call.name in allowed_calls for call in trace.calls), "query agent used a path outside public search/read/navigate")
    observed_ids: set[str] = set()
    for call in trace.calls:
        if call.name == "ownward_read":
            referenced_ids = [call.arguments.get("id")]
        elif call.name == "ownward_navigate":
            referenced_ids = call.arguments.get("start_ids")
            query_require(
                isinstance(referenced_ids, list)
                and referenced_ids
                and all(isinstance(value, str) and value for value in referenced_ids),
                "query agent used invalid navigation IDs",
            )
        else:
            referenced_ids = []
        query_require(
            all(isinstance(value, str) and value in observed_ids for value in referenced_ids),
            "query agent used an ID that was not observed from an earlier public result",
        )
        if call.name == "ownward_read" and not call.error:
            query_require(
                _public_result_ids(call) == set(referenced_ids),
                "query agent read result did not bind the requested information ID",
            )
        if not call.error:
            observed_ids.update(_public_result_ids(call))
    successful = sum(1 for call in trace.calls if not call.error)
    query_require(successful > 0, "query agent produced no successful Ownward evidence")
    return {
        "tool_calls": len(trace.calls),
        "successful_tool_calls": successful,
        "failed_tool_calls": len(trace.calls) - successful,
    }


def _successfully_read_ids(trace: Any) -> set[str]:
    return {
        str(call.arguments["id"])
        for call in trace.calls
        if call.name == "ownward_read"
        and not call.error
        and isinstance(call.arguments.get("id"), str)
    }


def _grounded_query_answer(trace: Any, returned_stable: list[str], facts: list[str]) -> bool:
    query_require(
        set(returned_stable) <= _successfully_read_ids(trace),
        "query agent returned evidence that was not successfully read",
    )
    read_contents: dict[str, set[str]] = {}
    for call in trace.calls:
        if call.name != "ownward_read" or call.error or not isinstance(call.result, dict):
            continue
        information = call.result.get("information")
        if not isinstance(information, dict):
            continue
        identifier = information.get("id")
        content = information.get("content")
        if isinstance(identifier, str) and identifier and isinstance(content, str) and content:
            read_contents.setdefault(identifier, set()).add(content)
    return len(returned_stable) == len(facts) and all(
        fact in read_contents.get(stable_id, set())
        for stable_id, fact in zip(returned_stable, facts)
    )


def _strings(value: Any) -> list[str]:
    if isinstance(value, dict):
        return [text for item in value.values() for text in _strings(item)]
    if isinstance(value, list):
        return [text for item in value for text in _strings(item)]
    return [value] if isinstance(value, str) else []


def _observed(trace: Any, call_names: set[str] | None = None) -> dict[str, list[str]]:
    evidence: dict[str, list[str]] = {}

    def visit(value: Any) -> None:
        if isinstance(value, dict):
            identifier = value.get("id")
            if isinstance(identifier, str) and identifier:
                evidence.setdefault(identifier, []).extend(_strings(value))
            for nested in value.values():
                visit(nested)
        elif isinstance(value, list):
            for nested in value:
                visit(nested)

    for call in trace.calls:
        if not call.error and (call_names is None or call.name in call_names):
            visit(call.result)
    return evidence


def _resource_values(report: dict[str, Any], candidate: str, binary_sha256: str) -> tuple[float, bool, float]:
    require(report.get("schema") == "ownward.delivery-resource-report/v1", "resource report schema is invalid")
    require(report.get("candidate") == candidate and report.get("release_binary_sha256") == binary_sha256, "resource report belongs to another candidate")
    checks = {item.get("name"): item for item in report.get("checks", []) if isinstance(item, dict)}
    working = checks.get("working-resources", {})
    throughput = checks.get("embedding-throughput", {})
    peak = float(working.get("actual_peak_rss_mib", -1))
    query_limit = float(throughput.get("query_maximum_ms", -1))
    require(peak >= 0 and query_limit > 0, "resource report lacks working-set or query budget evidence")
    return peak, report.get("passed") is True, query_limit


def _scenario_binding(args: argparse.Namespace, task: dict[str, Any], binding: dict[str, Any], resource_sha: str) -> dict[str, Any]:
    query = task.get("query")
    question = query.get("question") if isinstance(query, dict) else None
    require(isinstance(question, str) and question, "scenario query question is invalid")
    roles = getattr(args, "external_roles", None)
    if not isinstance(roles, dict):
        model = str(getattr(args, "codex_model", "legacy-model"))
        effort = str(getattr(args, "codex_reasoning_effort", "legacy-effort"))
        roles = {name: {"model": model, "reasoning_effort": effort} for name in ("semantic", "reader")}
    external_identity = getattr(args, "external_intelligence_identity", None)
    if not isinstance(external_identity, dict):
        external_identity = {
            "schema": "ownward.external-intelligence-runtime-identity/v1",
            "driver": "legacy-test-adapter",
            "roles": roles,
        }
    return {
        "suite_version": binding["suite_version"], "candidate": binding["candidate"],
        "binary_sha256": binding["binary_sha256"], "environment_sha256": binding["environment_sha256"],
        "input_manifest_sha256": binding["input_manifest_sha256"], "tool_sha256": binding["tool_sha256"],
        "task_sha256": json_sha256(task), "resource_report_sha256": resource_sha,
        "question_sha256": json_sha256(question), "question_chars": len(question),
        "external_intelligence": external_identity,
        "external_intelligence_roles": {
            name: roles[name] for name in ("semantic", "reader")
        },
    }


def _sqlite_logical_sha256(db_path: Path) -> str:
    uri = f"file:{db_path.resolve().as_posix()}?mode=ro"
    conn = sqlite3.connect(uri, uri=True, isolation_level=None)
    try:
        cur = conn.cursor()
        cur.execute("BEGIN DEFERRED")
        tables = {
            str(row[0])
            for row in cur.execute("SELECT name FROM sqlite_master WHERE type='table'")
        }
        quick = [str(r[0]) for r in cur.execute("PRAGMA quick_check")]
        if quick != ["ok"]:
            raise RuntimeError(f"SQLite quick_check failed for {db_path}: {quick}")

        def _blob_hex(val: Any) -> str:
            if val is None:
                return ""
            if isinstance(val, (bytes, bytearray, memoryview)):
                return hashlib.sha256(bytes(val)).hexdigest()
            return str(val)

        def _dump_table(name: str, *, where: str = "", exclude_cols: set[str] | None = None) -> list[list[Any]]:
            if name not in tables:
                return []
            cols = [
                str(r[1])
                for r in cur.execute(f"PRAGMA table_info({name})")
                if not exclude_cols or str(r[1]) not in exclude_cols
            ]
            if not cols:
                return []
            col_expr = ", ".join(cols)
            order_expr = ", ".join(str(i + 1) for i in range(len(cols)))
            clause = f" WHERE {where}" if where else ""
            rows_out: list[list[Any]] = []
            for row in cur.execute(f"SELECT {col_expr} FROM {name}{clause} ORDER BY {order_expr}"):
                rows_out.append([
                    _blob_hex(v) if isinstance(v, (bytes, bytearray, memoryview)) else v
                    for v in row
                ])
            return rows_out

        snapshot: dict[str, Any] = {
            "store_meta": _dump_table("store_meta", where="key NOT IN ('write_seq', 'run_epoch')"),
            "store_compat": _dump_table("store_compat"),
            "payloads": _dump_table("payloads"),
            "content_chunks": _dump_table("content_chunks"),
            "explicit_links": _dump_table("explicit_links"),
            "assets": _dump_table("assets"),
            "asset_originals": _dump_table("asset_originals"),
            "source_epochs": _dump_table("source_epochs"),
            "access_header": _dump_table("access_header"),
            "authority_header": _dump_table("authority_header"),
            "operation_receipts": _dump_table("operation_receipts"),
            "semantic_jobs": _dump_table("semantic_jobs"),
            "forget_operations": _dump_table("forget_operations"),
            "forget_targets": _dump_table("forget_targets"),
            "lexical_documents": _dump_table("lexical_documents"),
            "lexical_payload_ids": _dump_table("lexical_payload_ids"),
            "lexical_contexts": _dump_table("lexical_contexts"),
            "lexical_stats": _dump_table("lexical_stats"),
            "postings": _dump_table("postings"),
            "derived_state": _dump_table("derived_state"),
            "generations": _dump_table("generations", where="state='active'"),
        }
        if {"organizations", "generations"} <= tables:
            active_org_ids = [
                int(oid)
                for (oid,) in cur.execute(
                    "SELECT o.id FROM organizations o JOIN generations g ON g.seq = o.gen_id "
                    "WHERE o.state='active' AND g.state='active' ORDER BY o.asset"
                )
            ]
            snapshot["organizations"] = [
                [str(gid), str(asset), int(rev), str(snap), str(status), str(wid), int(exp)]
                for gid, asset, rev, snap, status, wid, exp in cur.execute(
                    "SELECT g.id, o.asset, o.revision, o.snapshot, o.status, o.work_id, o.expected "
                    "FROM organizations o JOIN generations g ON g.seq = o.gen_id "
                    "WHERE o.state='active' AND g.state='active' ORDER BY g.id, o.asset"
                )
            ]
            if active_org_ids:
                in_list = ",".join(str(oid) for oid in active_org_ids)
                for child_tbl, fk_col in (
                    ("organization_headers", "organization"),
                    ("organization_chunks", "organization"),
                    ("organization_contexts", "organization"),
                    ("dependencies", "organization"),
                    ("graph_links", "organization"),
                    ("graph_explicit", "organization"),
                    ("graph_units", "organization"),
                    ("graph_names", "organization"),
                    ("vectors", "organization"),
                ):
                    if child_tbl in tables:
                        snapshot[child_tbl] = _dump_table(child_tbl, where=f"{fk_col} IN ({in_list})")
            else:
                for child_tbl in (
                    "organization_headers", "organization_chunks", "organization_contexts",
                    "dependencies", "graph_links", "graph_explicit", "graph_units", "graph_names", "vectors",
                ):
                    snapshot[child_tbl] = []
        raw_encoded = json.dumps(snapshot, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
        return hashlib.sha256(raw_encoded).hexdigest()
    finally:
        try:
            cur.execute("ROLLBACK")
        except Exception:
            pass
        conn.close()

def _tree_manifest(root: Path) -> list[dict[str, Any]]:
    if not root.exists():
        return []
    entries: list[dict[str, Any]] = []
    for path in sorted(
        item for item in root.rglob("*")
        if item.is_file() and not item.is_symlink() and item.name != ".ownward.lock"
    ):
        if path.name in ("ownward.sqlite-wal", "ownward.sqlite-shm"):
            continue
        rel = path.relative_to(root).as_posix()
        if path.name == "ownward.sqlite":
            entries.append({"path": rel, "logical_sqlite_sha256": _sqlite_logical_sha256(path)})
        else:
            entries.append({"path": rel, "size": path.stat().st_size, "sha256": sha256(path)})
    return entries


def _tree_sha256(root: Path) -> str:
    return json_sha256(_tree_manifest(root))


def _evidence_valid(scenario_root: Path, evidence: dict[str, str]) -> bool:
    try:
        for relative, digest in evidence.items():
            path = scenario_root / relative
            require(path.is_file() and not path.is_symlink() and sha256(path) == digest, f"scenario evidence changed: {relative}")
    except RuntimeError:
        return False
    return True


def _progress_evidence_complete(progress: dict[str, Any]) -> bool:
    completed = progress.get("completed_units")
    evidence = progress.get("evidence")
    if not isinstance(completed, dict) or not isinstance(evidence, dict):
        return False
    groups: dict[str, set[str]] = {}
    for relative in evidence:
        path = Path(relative)
        parent = path.parent.as_posix()
        if not (parent.startswith("semantic-initial/") or parent.startswith("semantic-update/")) or "/attempt-" not in parent:
            return False
        groups.setdefault(parent, set()).add(path.name)
    complete_attempts = (
        {"output.json", "events.jsonl", "stderr.txt"},
        {"terminal.json", "events.jsonl", "stderr.txt"},
    )
    rejected_attempts = (
        {"events.jsonl", "stderr.txt", "attempt.json"},
        {"output.json", "events.jsonl", "stderr.txt", "attempt.json"},
    )
    units: dict[str, list[set[str]]] = {}
    for parent, names in groups.items():
        units.setdefault(Path(parent).parent.as_posix(), []).append(names)
    return (
        len(units) == len(completed)
        and all(
            sum(names in complete_attempts for names in attempts) == 1
            and all(names in complete_attempts or names in rejected_attempts for names in attempts)
            for attempts in units.values()
        )
    )


def _scenario_evidence_files(has_updates: bool) -> tuple[str, ...]:
    """Legacy v1 checkpoint paths, retained only to validate existing sealed evidence."""
    semantic = ["semantic-initial/output.json", "semantic-initial/events.jsonl"]
    if has_updates:
        semantic.extend(["semantic-update/output.json", "semantic-update/events.jsonl"])
    return (*semantic, "query/output.json", "query/events.jsonl")


def _scenario_evidence(scenario_root: Path, has_updates: bool) -> dict[str, str]:
    result: dict[str, str] = {}
    for relative in _scenario_evidence_files(has_updates):
        path = scenario_root / relative
        require(path.is_file() and not path.is_symlink(), f"scenario evidence is missing: {relative}")
        result[relative] = sha256(path)
    return result


def _agent_checkpoint_valid(checkpoint: dict[str, Any], scenario_root: Path, binding: dict[str, Any]) -> bool:
    try:
        require(
            checkpoint.get("schema") in {
                "ownward.product-scenario-checkpoint/v2",
                "ownward.product-scenario-agent-checkpoint/v1",
                "ownward.product-scenario-agent-checkpoint/v2",
            },
            "scenario agent checkpoint schema is invalid",
        )
        require(checkpoint.get("binding") == binding and isinstance(checkpoint.get("result"), dict), "scenario agent checkpoint binding is invalid")
        evidence = checkpoint.get("evidence")
        require(isinstance(evidence, dict), "scenario agent raw evidence is invalid")
        progress_path = scenario_root / "progress.json"
        require(progress_path.is_file() and sha256(progress_path) == checkpoint.get("progress_sha256"), "scenario progress checkpoint changed")
        progress = load_json(progress_path)
        progress_evidence = progress.get("evidence")
        require(isinstance(progress_evidence, dict) and _progress_evidence_complete(progress), "scenario progress evidence is incomplete")
        require(all(evidence.get(path) == digest for path, digest in progress_evidence.items()), "scenario checkpoint omits committed semantic evidence")
        query_evidence = {path: digest for path, digest in evidence.items() if path not in progress_evidence}
        query_parents = {Path(path).parent.as_posix() for path in query_evidence}
        query_names = {Path(path).name for path in query_evidence}
        query_groups: dict[str, set[str]] = {}
        for path in query_evidence:
            query_groups.setdefault(Path(path).parent.as_posix(), set()).add(Path(path).name)
        if checkpoint.get("schema") == "ownward.product-scenario-agent-checkpoint/v2":
            attempts = checkpoint.get("query_attempts")
            require(isinstance(attempts, list) and 1 <= len(attempts) <= MAX_QUERY_ATTEMPTS, "scenario checkpoint has invalid query attempts")
            expected_parents = {str(item.get("path")) for item in attempts if isinstance(item, dict)}
            require(
                len(expected_parents) == len(attempts)
                and expected_parents == query_parents
                and all(path.startswith("query/attempt-") for path in expected_parents),
                "scenario checkpoint query attempt paths are incomplete",
            )
            require(
                all(isinstance(item, dict) and item.get("status") == "rejected" for item in attempts[:-1])
                and isinstance(attempts[-1], dict)
                and attempts[-1].get("status") == "accepted",
                "scenario checkpoint query attempts do not end in one accepted attempt",
            )
            require(
                all(names == {"output.json", "events.jsonl", "stderr.txt", "attempt.json"} for names in query_groups.values())
                and checkpoint["result"].get("agent_query_attempts") == len(attempts),
                "scenario checkpoint lacks complete bounded query evidence",
            )
        else:
            require(
                len(query_parents) == 1
                and next(iter(query_parents)).startswith("query/attempt-")
                and query_names == {"output.json", "events.jsonl", "stderr.txt"},
                "scenario checkpoint lacks one complete query evidence attempt",
            )
        require(_evidence_valid(scenario_root, evidence), "scenario raw evidence changed")
    except RuntimeError:
        return False
    return True


def _direct_measurement_valid(
    measurement: dict[str, Any], binding: dict[str, Any], progress: dict[str, Any], agent_sha: str,
    scenario_root: Path,
) -> bool:
    try:
        require(measurement.get("schema") == "ownward.product-direct-measurement/v4", "direct measurement schema is invalid")
        require(measurement.get("binding") == binding, "direct measurement binding is invalid")
        require(measurement.get("progress_sha256") == json_sha256(progress), "direct measurement progress binding changed")
        require(measurement.get("agent_checkpoint_sha256") == agent_sha, "direct measurement agent binding changed")
        require(measurement.get("data_tree_sha256") == progress.get("data_tree_sha256"), "direct measurement data binding changed")
        require(measurement.get("question_sha256") == binding.get("question_sha256"), "direct measurement query binding is invalid")
        for name in ("warmup_ms", "latency_ms", "stage_ms", "sampled_peak_mib"):
            require(isinstance(measurement.get(name), (int, float)) and float(measurement[name]) >= 0, f"direct measurement {name} is invalid")
        limit = measurement.get("query_limit_ms")
        require(isinstance(limit, (int, float)) and float(limit) > 0, "direct measurement latency limit is invalid")
        require(measurement.get("warmup_probe_chars") == binding.get("question_chars"), "direct measurement warm readiness workload is invalid")
        failures = measurement.get("prior_readiness_failures")
        require(isinstance(failures, dict) and failures == _readiness_failure_evidence(scenario_root / "direct", scenario_root), "direct measurement readiness failure evidence is incomplete")
        require(
            all(
                _warm_readiness_failure_valid(load_json(scenario_root / relative), binding, progress, agent_sha)
                for relative in failures
            ),
            "direct measurement readiness failure evidence is invalid",
        )
        warmup_samples = measurement.get("warmup_samples_ms")
        require(
            isinstance(warmup_samples, list)
            and WARM_READINESS_REQUIRED_CONSECUTIVE <= len(warmup_samples) <= WARM_READINESS_MAX_SAMPLES
            and all(isinstance(sample, (int, float)) and float(sample) >= 0 for sample in warmup_samples),
            "direct measurement warm readiness samples are invalid",
        )
        require(
            all(float(sample) <= float(limit) for sample in warmup_samples[-WARM_READINESS_REQUIRED_CONSECUTIVE:]),
            "direct measurement started before the warm-query path was ready",
        )
        require(abs(float(measurement["warmup_ms"]) - sum(float(sample) for sample in warmup_samples)) < 1.0, "direct measurement warmup total is inconsistent")
        decision = measurement.get("within_latency_budget")
        require(isinstance(decision, bool) and decision == (float(measurement["latency_ms"]) <= float(limit)), "direct measurement latency decision is inconsistent")
        direct = measurement.get("direct_result")
        values = direct.get("results") if isinstance(direct, dict) else None
        require(isinstance(values, list), "direct measurement result is invalid")
        stable_by_node = progress.get("stable_by_node")
        require(isinstance(stable_by_node, dict), "scenario progress has no stable identity map")
        reverse = {str(stable): str(node) for node, stable in stable_by_node.items()}
        direct_ids = [reverse[str(item.get("id", ""))] for item in values if isinstance(item, dict) and str(item.get("id", "")) in reverse]
        relation_ids = [
            reverse[str(item.get("id", ""))]
            for item in values
            if isinstance(item, dict)
            and str(item.get("id", "")) in reverse
            and "relation" in item.get("signals", [])
        ]
        require(measurement.get("direct_ids") == list(dict.fromkeys(direct_ids)), "direct measurement IDs do not match its raw result")
        require(
            measurement.get("relation_ids") == list(dict.fromkeys(relation_ids)),
            "direct measurement relation evidence does not match its raw result",
        )
    except RuntimeError:
        return False
    return True


def _merge_direct_result(agent_result: dict[str, Any], measurement: dict[str, Any]) -> dict[str, Any]:
    result = dict(agent_result)
    result.update({
        "direct_ids": list(measurement["direct_ids"]),
        "relation_ids": list(measurement["relation_ids"]),
        "latency_ms": float(measurement["latency_ms"]),
        "direct_stage_ms": float(measurement["stage_ms"]),
        "peak_mib": max(float(result.get("peak_mib", 0)), float(measurement["sampled_peak_mib"])),
        "within_latency_budget": bool(measurement["within_latency_budget"]),
    })
    result["end_to_end_ms"] = float(agent_result.get("end_to_end_ms", 0)) + float(measurement["stage_ms"])
    return result


def _establish_warm_query_readiness(
    client: Any,
    query_limit_ms: float,
    deadline: float,
    label: str,
    query_chars: int,
) -> list[float]:
    require(query_chars > 0, f"{label} requires a positive bound-query length")
    probes = [
        (stem * ((query_chars // len(stem)) + 1))[:query_chars]
        for stem in WARM_READINESS_PROBE_STEMS
    ]
    samples: list[float] = []
    consecutive = 0
    for index in range(WARM_READINESS_MAX_SAMPLES):
        require(time.monotonic() < deadline, f"{label} exceeded its bounded warm-readiness time")
        started = time.perf_counter()
        result = client.call_tool(
            "ownward_search",
            {"query": probes[index % len(probes)], "limit": 10},
        )
        latency_ms = (time.perf_counter() - started) * 1000
        require(isinstance(result, dict) and isinstance(result.get("results"), list), f"{label} warm-readiness query failed")
        samples.append(latency_ms)
        consecutive = consecutive + 1 if latency_ms <= query_limit_ms else 0
        if consecutive == WARM_READINESS_REQUIRED_CONSECUTIVE:
            return samples
    raise WarmReadinessError(
        f"{label} did not reach {WARM_READINESS_REQUIRED_CONSECUTIVE} consecutive warm-query samples "
        f"within {query_limit_ms:.1f} ms after {WARM_READINESS_MAX_SAMPLES} bounded checks",
        samples,
    )


def _readiness_failure_evidence(root: Path, relative_to: Path) -> dict[str, str]:
    if not root.exists():
        return {}
    return {
        path.relative_to(relative_to).as_posix(): sha256(path)
        for path in sorted(root.rglob("readiness.json"))
        if path.is_file() and not path.is_symlink()
    }


def _warm_readiness_failure_valid(
    failure: dict[str, Any], binding: dict[str, Any], progress: dict[str, Any], agent_sha: str,
) -> bool:
    try:
        require(failure.get("schema") == "ownward.product-warm-readiness-failure/v1", "warm readiness failure schema is invalid")
        require(failure.get("binding") == binding, "warm readiness failure binding is invalid")
        require(failure.get("progress_sha256") == json_sha256(progress), "warm readiness failure progress binding changed")
        require(failure.get("agent_checkpoint_sha256") == agent_sha, "warm readiness failure agent binding changed")
        require(failure.get("data_tree_sha256") == progress.get("data_tree_sha256"), "warm readiness failure data binding changed")
        require(failure.get("question_sha256") == binding.get("question_sha256"), "warm readiness failure query binding changed")
        require(failure.get("warmup_probe_chars") == binding.get("question_chars"), "warm readiness failure workload is invalid")
        limit = failure.get("query_limit_ms")
        samples = failure.get("warmup_samples_ms")
        require(isinstance(limit, (int, float)) and float(limit) > 0, "warm readiness failure limit is invalid")
        require(
            isinstance(samples, list)
            and len(samples) == WARM_READINESS_MAX_SAMPLES
            and all(isinstance(sample, (int, float)) and float(sample) >= 0 for sample in samples),
            "warm readiness failure samples are invalid",
        )
        require(
            not any(
                all(float(sample) <= float(limit) for sample in samples[start : start + WARM_READINESS_REQUIRED_CONSECUTIVE])
                for start in range(len(samples) - WARM_READINESS_REQUIRED_CONSECUTIVE + 1)
            ),
            "warm readiness failure contains a successful readiness window",
        )
    except RuntimeError:
        return False
    return True


def _sealed_scenario_valid(
    sealed: dict[str, Any], scenario_root: Path, binding: dict[str, Any], has_updates: bool
) -> bool:
    try:
        schema = sealed.get("schema")
        require(schema in {"ownward.product-scenario-checkpoint/v1", "ownward.product-scenario-checkpoint/v2", "ownward.product-scenario-checkpoint/v3"}, "scenario checkpoint schema is invalid")
        require(sealed.get("binding") == binding and isinstance(sealed.get("result"), dict), "scenario checkpoint binding is invalid")
        if schema == "ownward.product-scenario-checkpoint/v1":
            evidence = sealed.get("evidence")
            require(isinstance(evidence, dict), "scenario raw evidence is invalid")
            require(evidence == _scenario_evidence(scenario_root, has_updates), "legacy scenario raw evidence is incomplete or changed")
            require(_evidence_valid(scenario_root, evidence), "scenario raw evidence changed")
        elif schema == "ownward.product-scenario-checkpoint/v2":
            require(_agent_checkpoint_valid(sealed, scenario_root, binding), "scenario checkpoint evidence is invalid")
        else:
            agent_path = scenario_root / "agent-result.json"
            require(agent_path.is_file() and sha256(agent_path) == sealed.get("agent_checkpoint_sha256"), "scenario agent checkpoint changed")
            agent = load_json(agent_path)
            require(_agent_checkpoint_valid(agent, scenario_root, binding), "scenario agent checkpoint is invalid")
            relative = Path(str(sealed.get("direct_evidence_path", "")))
            require(not relative.is_absolute() and ".." not in relative.parts, "scenario direct evidence path is invalid")
            direct_path = scenario_root / relative
            require(direct_path.is_file() and sha256(direct_path) == sealed.get("direct_evidence_sha256"), "scenario direct evidence changed")
            progress = load_json(scenario_root / "progress.json")
            measurement = load_json(direct_path)
            require(_direct_measurement_valid(measurement, binding, progress, sha256(agent_path), scenario_root), "scenario direct evidence is invalid")
            require(sealed["result"] == _merge_direct_result(agent["result"], measurement), "scenario result differs from its checkpoints")
    except RuntimeError:
        return False
    return True


def _archive_incomplete(scenario_root: Path, evidence_root: Path, reason: str) -> None:
    _scrub_ephemeral_runtime_roots(scenario_root)
    audit = evidence_root / "_audit"
    audit.mkdir(parents=True, exist_ok=True)
    destination = audit / f"{scenario_root.name}-{time.time_ns()}"
    shutil.move(str(scenario_root), destination)
    write_json(destination / "archive.json", {"schema": "ownward.product-scenario-archive/v1", "reason": reason})


def _rollback_paths(scenario_root: Path) -> tuple[Path, Path]:
    root = scenario_root / "rollback"
    return root, root / "manifest.json"


def _begin_rollback(scenario_root: Path, progress: dict[str, Any], unit: str) -> float:
    started = time.perf_counter()
    data_dir = scenario_root / "data"
    rollback_root, marker = _rollback_paths(scenario_root)
    require(not rollback_root.exists(), "a previous scenario mutation still has an unresolved rollback point")
    rollback_root.mkdir(parents=True)
    before = _tree_manifest(data_dir)
    shutil.copytree(data_dir, rollback_root / "data", ignore=shutil.ignore_patterns(".ownward.lock"))
    after = _tree_manifest(data_dir)
    copied = _tree_manifest(rollback_root / "data")
    require(before == after == copied, "scenario data changed while creating its rollback point")
    write_json(marker, {
        "schema": "ownward.product-scenario-rollback/v1",
        "unit": unit,
        "progress_sha256": json_sha256(progress),
        "data_tree_sha256": json_sha256(before),
    })
    return time.perf_counter() - started


def _recover_rollback(scenario_root: Path, progress: dict[str, Any]) -> None:
    data_dir = scenario_root / "data"
    rollback_root, marker = _rollback_paths(scenario_root)
    if not rollback_root.exists():
        return
    if not marker.is_file():
        _safe_reset(rollback_root, scenario_root)
        return
    rollback = load_json(marker)
    current_digest = _tree_sha256(data_dir)
    evidence = progress.get("evidence", {})
    if (
        current_digest == progress.get("data_tree_sha256")
        and isinstance(evidence, dict)
        and _evidence_valid(scenario_root, evidence)
    ):
        _safe_reset(rollback_root, scenario_root)
        return
    require(rollback.get("progress_sha256") == json_sha256(progress), "rollback point does not bind the current progress checkpoint")
    require(_tree_sha256(rollback_root / "data") == rollback.get("data_tree_sha256"), "rollback data is damaged")
    _safe_reset(data_dir, scenario_root)
    shutil.copytree(rollback_root / "data", data_dir)
    require(_tree_sha256(data_dir) == progress.get("data_tree_sha256"), "restored scenario data does not match the checkpoint")
    _safe_reset(rollback_root, scenario_root)


def _next_attempt(stage_root: Path) -> Path:
    stage_root.mkdir(parents=True, exist_ok=True)
    attempts = [item for item in stage_root.iterdir() if item.is_dir() and item.name.startswith("attempt-")]
    return stage_root / f"attempt-{len(attempts) + 1:03d}"


def _relative_evidence(scenario_root: Path, stage: Path) -> dict[str, str]:
    evidence: dict[str, str] = {}
    for name in ("output.json", "terminal.json", "events.jsonl", "stderr.txt", "attempt.json"):
        path = stage / name
        if path.is_file():
            evidence[path.relative_to(scenario_root).as_posix()] = sha256(path)
    return evidence


def _semantic_trace_identity(trace: Any, asset_id: str, revision: int) -> dict[str, Any]:
    require(
        all(call.name in {"ownward_semantic_work", "ownward_semantic_submit"} for call in trace.calls),
        "semantic capability used an invalid path",
    )
    work_calls = [call for call in trace.calls if call.name == "ownward_semantic_work"]
    submit_calls = [call for call in trace.calls if call.name == "ownward_semantic_submit"]
    require(len(work_calls) == 1 and not work_calls[0].error, "semantic attempt lacks one successful work call")
    require(
        1 <= len(submit_calls) <= 3
        and not submit_calls[-1].error
        and all(call.error for call in submit_calls[:-1]),
        "semantic attempt did not end with one successful submit after at most two rejected submissions",
    )
    work_items = work_calls[0].result.get("work") if isinstance(work_calls[0].result, dict) else None
    require(isinstance(work_items, list) and len(work_items) == 1, "semantic work did not return exactly one item")
    work = work_items[0]
    require(isinstance(work, dict) and isinstance(work.get("asset"), dict), "semantic work evidence is invalid")
    submission = submit_calls[-1].arguments.get("submission")
    require(isinstance(submission, dict), "semantic submit evidence is invalid")
    require(
        work["asset"].get("id") == asset_id
        and int(work["asset"].get("revision", -1)) == revision
        and submission.get("work_id") == work.get("id")
        and submission.get("asset_id") == asset_id
        and int(submission.get("asset_revision", -1)) == revision,
        "semantic work and submission do not bind the requested asset revision",
    )
    return {
        "work_id": str(work["id"]),
        "submission_sha256": json_sha256(submission),
        "protocol_operations": list(getattr(trace, "protocol_operations", ())),
    }


def _recoverable_semantic_rejection(trace: Any) -> bool:
    if trace.bypassed or not trace.calls:
        return False
    if any(call.name not in SEMANTIC_TOOLS for call in trace.calls):
        return False
    work_calls = [call for call in trace.calls if call.name == "ownward_semantic_work"]
    submit_calls = [call for call in trace.calls if call.name == "ownward_semantic_submit"]
    return (
        len(work_calls) == 1
        and not work_calls[0].error
        and len(submit_calls) <= 2
        and all(call.error for call in submit_calls)
    )


def _external_infrastructure_failure_signature(
    stage: Path,
    trace: Any,
    elapsed_seconds: float,
    stage_timeout: float,
) -> str | None:
    if elapsed_seconds < stage_timeout * 0.95 or trace.bypassed:
        return None
    work_calls = [call for call in trace.calls if call.name == "ownward_semantic_work"]
    submit_calls = [call for call in trace.calls if call.name == "ownward_semantic_submit"]
    if (
        len(work_calls) != 1
        or work_calls[0].error
        or submit_calls
        or any(call.name not in SEMANTIC_TOOLS for call in trace.calls)
    ):
        return None
    stderr_path = stage / "stderr.txt"
    if not stderr_path.is_file():
        return None
    stderr = stderr_path.read_text(encoding="utf-8", errors="replace")
    for signature, markers in KNOWN_INFRASTRUCTURE_FAILURE_SIGNATURES.items():
        if all(marker in stderr for marker in markers):
            return signature
    return None


def _preflight_infrastructure_failures(scenario_root: Path, stage_timeout: float) -> list[dict[str, Any]]:
    progress_path = scenario_root / "progress.json"
    if not progress_path.is_file():
        return []
    progress = load_json(progress_path)
    evidence = progress.get("evidence")
    require(isinstance(evidence, dict) and _evidence_valid(scenario_root, evidence), "preflight scenario evidence changed")
    failures: list[dict[str, Any]] = []
    for relative in sorted(evidence):
        attempt_path = scenario_root / relative
        if attempt_path.name != "attempt.json":
            continue
        record = load_json(attempt_path)
        if (
            record.get("schema") != "ownward.semantic-attempt/v1"
            or record.get("status") != "rejected"
            or record.get("reason") != "no-successful-semantic-submit"
            or int(record.get("tool_calls", -1)) != 1
            or int(record.get("failed_tool_calls", -1)) != 0
        ):
            continue
        stage = attempt_path.parent
        events_path = stage / "events.jsonl"
        stderr_path = stage / "stderr.txt"
        if not events_path.is_file() or not stderr_path.is_file():
            continue
        trace = session_trace.load_exec_events(events_path.read_text(encoding="utf-8"))
        signature = _external_infrastructure_failure_signature(
            stage,
            trace,
            float(record.get("elapsed_seconds", 0)),
            stage_timeout,
        )
        if signature is None:
            continue
        recorded_signature = record.get("infrastructure_signature")
        require(recorded_signature in {None, signature}, "semantic infrastructure failure classification changed")
        failures.append({
            "attempt": stage.relative_to(scenario_root).as_posix(),
            "attempt_sha256": sha256(attempt_path),
            "events_sha256": sha256(events_path),
            "stderr_sha256": sha256(stderr_path),
            "elapsed_seconds": float(record["elapsed_seconds"]),
            "signature": signature,
        })
    return failures


def _preflight_archive_payload_sha256(root: Path) -> str:
    return json_sha256([item for item in _tree_manifest(root) if item["path"] != "archive.json"])


def _preflight_infrastructure_recovery_archives(
    evidence_root: Path,
    scenario_id: str,
    binding: dict[str, Any],
) -> list[dict[str, Any]]:
    audit = evidence_root / "_audit"
    records: list[dict[str, Any]] = []
    if not audit.exists():
        return records
    for archive_path in sorted(audit.glob(f"{scenario_id}-*/archive.json")):
        record = load_json(archive_path)
        if record.get("schema") != "ownward.product-preflight-infrastructure-recovery/v1":
            continue
        require(record.get("scenario_id") == scenario_id, "preflight infrastructure recovery scenario changed")
        require(
            record.get("evidence_sha256") == _preflight_archive_payload_sha256(archive_path.parent),
            "preflight infrastructure recovery evidence changed",
        )
        failures = record.get("failures")
        require(isinstance(failures, list) and failures, "preflight infrastructure recovery lacks failure evidence")
        if record.get("binding") == binding:
            records.append(record)
    return records


def _archive_preflight_infrastructure_failure(
    scenario_root: Path,
    evidence_root: Path,
    binding: dict[str, Any],
    failures: list[dict[str, Any]],
) -> Path:
    _scrub_ephemeral_runtime_roots(scenario_root)
    audit = evidence_root / "_audit"
    audit.mkdir(parents=True, exist_ok=True)
    destination = audit / f"{scenario_root.name}-{time.time_ns()}"
    write_json(scenario_root / "archive.json", {
        "schema": "ownward.product-preflight-infrastructure-recovery/v1",
        "reason": "bounded recovery of a selected external-intelligence infrastructure timeout before semantic submit",
        "scenario_id": scenario_root.name,
        "binding": binding,
        "failures": failures,
        "evidence_sha256": _preflight_archive_payload_sha256(scenario_root),
    })
    shutil.move(str(scenario_root), destination)
    return destination


def _recover_preflight_infrastructure_samples(
    args: argparse.Namespace,
    tasks: list[dict[str, Any]],
    binding: dict[str, Any],
    resource_sha: str,
) -> list[dict[str, Any]]:
    recovered: list[dict[str, Any]] = []
    for task in tasks:
        scenario_id = str(task["scenario_id"])
        scenario_root = args.evidence_dir / scenario_id
        expected_binding = _scenario_binding(args, task, binding, resource_sha)
        archives = _preflight_infrastructure_recovery_archives(args.evidence_dir, scenario_id, expected_binding)
        result_path = scenario_root / "result.json"
        if not result_path.is_file():
            continue
        sealed = load_json(result_path)
        if not _sealed_scenario_valid(sealed, scenario_root, expected_binding, bool(task["updates"])):
            continue
        failures = _preflight_infrastructure_failures(scenario_root, float(args.stage_timeout))
        if not failures:
            continue
        require(args.resume, "product preflight contains an external-intelligence infrastructure timeout; use --resume for bounded recovery")
        require(
            len(archives) < MAX_PREFLIGHT_INFRASTRUCTURE_RECOVERIES,
            f"product preflight infrastructure recovery exhausted for {scenario_id}; preserved evidence requires investigation",
        )
        destination = _archive_preflight_infrastructure_failure(
            scenario_root,
            args.evidence_dir,
            expected_binding,
            failures,
        )
        recovered.append({
            "scenario_id": scenario_id,
            "archive": destination.relative_to(args.evidence_dir).as_posix(),
            "failures": failures,
        })
    return recovered


def _complete_semantic_unit(
    args: argparse.Namespace,
    runtime: Any,
    scenario_root: Path,
    stage_root: Path,
    asset_id: str,
    revision: int,
    deadline: float,
) -> tuple[float, dict[str, Any], dict[str, str]]:
    attempts = sorted(item for item in stage_root.glob("attempt-*") if item.is_dir())
    evidence: dict[str, str] = {}
    total_elapsed = 0.0
    protocol_operations: list[str] = []
    for index, attempt in enumerate(attempts):
        attempt_path = attempt / "attempt.json"
        if attempt_path.is_file():
            record = load_json(attempt_path)
            total_elapsed += float(record.get("elapsed_seconds", 0))
            protocol_operations.extend(str(value) for value in record.get("protocol_operations", []))
            evidence.update(_relative_evidence(scenario_root, attempt))
            continue

        events_path = attempt / "events.jsonl"
        stderr_path = attempt / "stderr.txt"
        require(events_path.is_file() and stderr_path.is_file(), "interrupted semantic attempt lacks raw process evidence")
        trace = session_trace.load_exec_events(events_path.read_text(encoding="utf-8"))
        current_protocol = list(getattr(trace, "protocol_operations", ()))
        protocol_operations.extend(current_protocol)
        if (not trace.bypassed and not trace.calls) or _recoverable_semantic_rejection(trace):
            write_json(attempt_path, {
                "schema": "ownward.semantic-attempt/v1",
                "status": "rejected",
                "reason": (
                    "interrupted-no-ownward-product-tool-calls"
                    if not trace.calls
                    else "interrupted-no-successful-semantic-submit"
                ),
                "elapsed_seconds": 0.0,
                "elapsed_unavailable": True,
                "tool_calls": len(trace.calls),
                "failed_tool_calls": sum(1 for call in trace.calls if call.error),
                "protocol_operations": current_protocol,
            })
            evidence.update(_relative_evidence(scenario_root, attempt))
            continue

        require(
            not trace.bypassed,
            "interrupted semantic attempt bypassed Ownward: "
            + ", ".join(getattr(trace, "bypass_operations", ())),
        )
        require(index + 1 == len(attempts), "semantic attempts continued after an uncommitted successful submission")
        identity = _semantic_trace_identity(trace, asset_id, revision)
        status = runtime.client.call_tool("ownward_status", {"id": asset_id})
        terminal = status.get("organization", {}).get("status")
        require(terminal in {"ready", "uncertain"}, "interrupted semantic submit did not reach a terminal state")
        identity.update({
            "terminal_status": terminal,
            "agent_attempts": len(attempts),
            "protocol_operations": protocol_operations,
            "completion": "terminal-submit-recovered-after-suite-interruption",
            "elapsed_unavailable": True,
        })
        if not (attempt / "output.json").is_file():
            write_json(attempt / "terminal.json", {
                "schema": "ownward.semantic-terminal-recovery/v1",
                "reason": "suite-interruption-after-successful-terminal-submit",
                "asset_id": asset_id,
                "asset_revision": revision,
                "work_id": identity["work_id"],
                "submission_sha256": identity["submission_sha256"],
                "terminal_status": terminal,
                "elapsed_unavailable": True,
            })
        evidence.update(_relative_evidence(scenario_root, attempt))
        return total_elapsed, identity, evidence

    while len(attempts) < MAX_SEMANTIC_STAGE_ATTEMPTS:
        remaining = deadline - time.monotonic()
        require(remaining > 0, "product execution exceeded its total budget")
        stage = _next_attempt(stage_root)
        attempts.append(stage)
        recovered_timeout = False
        try:
            semantic, semantic_trace, elapsed = _run_external_intelligence(
                args,
                client=runtime.client,
                stage=stage,
                prompt=_semantic_prompt(asset_id, args),
                schema=SEMANTIC_SCHEMA,
                endpoint=runtime.binding.endpoint,
                bearer_token=runtime.binding.bearer_token,
                timeout_seconds=min(args.stage_timeout, remaining),
                enabled_tools=SEMANTIC_TOOLS,
            )
        except ExternalIntelligenceStageTimeout as error:
            semantic = None
            semantic_trace = error.trace
            elapsed = error.elapsed_seconds
            recovered_timeout = True
        total_elapsed += elapsed
        current_protocol = list(getattr(semantic_trace, "protocol_operations", ()))
        protocol_operations.extend(current_protocol)
        if semantic is not None:
            require(int(semantic.get("processed", -1)) == 1, "semantic capability did not process exactly one asset")
        if not semantic_trace.bypassed and not semantic_trace.calls:
            write_json(stage / "attempt.json", {
                "schema": "ownward.semantic-attempt/v1",
                "status": "rejected",
                "reason": "no-ownward-product-tool-calls",
                "elapsed_seconds": elapsed,
                "protocol_operations": current_protocol,
            })
            evidence.update(_relative_evidence(scenario_root, stage))
            if len(attempts) < MAX_SEMANTIC_STAGE_ATTEMPTS:
                continue
            raise RuntimeError(
                f"semantic capability made no Ownward product call in {MAX_SEMANTIC_STAGE_ATTEMPTS} bounded attempts"
            )
        require(
            not semantic_trace.bypassed,
            "semantic capability bypassed Ownward: "
            + ", ".join(getattr(semantic_trace, "bypass_operations", ())),
        )
        if _recoverable_semantic_rejection(semantic_trace):
            attempt_record = {
                "schema": "ownward.semantic-attempt/v1",
                "status": "rejected",
                "reason": "no-successful-semantic-submit",
                "elapsed_seconds": elapsed,
                "tool_calls": len(semantic_trace.calls),
                "failed_tool_calls": sum(1 for call in semantic_trace.calls if call.error),
                "protocol_operations": current_protocol,
            }
            if recovered_timeout:
                signature = _external_infrastructure_failure_signature(
                    stage,
                    semantic_trace,
                    elapsed,
                    float(args.stage_timeout),
                )
                if signature is not None:
                    attempt_record.update({
                        "failure_class": "external-intelligence-infrastructure",
                        "infrastructure_signature": signature,
                    })
            write_json(stage / "attempt.json", attempt_record)
            evidence.update(_relative_evidence(scenario_root, stage))
            if len(attempts) < MAX_SEMANTIC_STAGE_ATTEMPTS:
                continue
            raise RuntimeError(
                f"semantic capability ended without a successful submit in "
                f"{MAX_SEMANTIC_STAGE_ATTEMPTS} bounded attempts"
            )
        identity = _semantic_trace_identity(semantic_trace, asset_id, revision)
        status = runtime.client.call_tool("ownward_status", {"id": asset_id})
        terminal = status.get("organization", {}).get("status")
        require(terminal in {"ready", "uncertain"}, "semantic work did not reach a terminal state")
        identity["terminal_status"] = terminal
        identity["agent_attempts"] = len(attempts)
        identity["protocol_operations"] = protocol_operations
        if recovered_timeout:
            identity["completion"] = "terminal-submit-recovered-after-stage-timeout"
            write_json(stage / "terminal.json", {
                "schema": "ownward.semantic-terminal-recovery/v1",
                "reason": "stage-timeout-after-successful-terminal-submit",
                "asset_id": asset_id,
                "asset_revision": revision,
                "work_id": identity["work_id"],
                "submission_sha256": identity["submission_sha256"],
                "terminal_status": terminal,
                "elapsed_seconds": elapsed,
            })
        evidence.update(_relative_evidence(scenario_root, stage))
        return total_elapsed, identity, evidence

    raise RuntimeError(f"semantic capability exhausted {MAX_SEMANTIC_STAGE_ATTEMPTS} bounded attempts")


def _commit_progress(
    scenario_root: Path,
    progress: dict[str, Any],
    unit: str,
    entry: dict[str, Any],
    evidence: dict[str, str],
) -> None:
    progress["completed_units"][unit] = entry
    progress["evidence"].update(evidence)
    progress["data_tree_sha256"] = _tree_sha256(scenario_root / "data")
    write_json(scenario_root / "progress.json", progress)
    rollback_root, _ = _rollback_paths(scenario_root)
    _safe_reset(rollback_root, scenario_root)


def _run_scenario(
    args: argparse.Namespace,
    task: dict[str, Any],
    binding: dict[str, Any],
    peak_mib: float,
    resource_passed: bool,
    query_limit_ms: float,
    resource_sha: str,
    deadline: float,
    *,
    cleanup_data: bool = True,
    direct_barrier: Any | None = None,
    direct_lock: Any | None = None,
) -> dict[str, Any]:
    scenario_root = args.evidence_dir / str(task["scenario_id"])
    result_path = scenario_root / "result.json"
    agent_path = scenario_root / "agent-result.json"
    progress_path = scenario_root / "progress.json"
    expected_binding = _scenario_binding(args, task, binding, resource_sha)
    if result_path.is_file():
        sealed = load_json(result_path)
        if _sealed_scenario_valid(sealed, scenario_root, expected_binding, bool(task["updates"])):
            if cleanup_data:
                _safe_reset(scenario_root / "data", scenario_root)
                _safe_reset(scenario_root / "rollback", scenario_root)
            return dict(sealed["result"])
        require(args.resume, f"scenario {task['scenario_id']} evidence is stale; use --resume to archive it")
        _archive_incomplete(scenario_root, args.evidence_dir, "sealed scenario binding or evidence changed")

    progress: dict[str, Any] | None = None
    if scenario_root.exists():
        require(args.resume, f"scenario {task['scenario_id']} is incomplete; use --resume")
        if not progress_path.is_file():
            _archive_incomplete(scenario_root, args.evidence_dir, "legacy incomplete scenario has no transactional checkpoint")
        else:
            candidate_progress = load_json(progress_path)
            if candidate_progress.get("schema") != "ownward.product-scenario-progress/v1" or candidate_progress.get("binding") != expected_binding:
                _archive_incomplete(scenario_root, args.evidence_dir, "scenario progress belongs to another binding")
            else:
                progress = candidate_progress
                _recover_rollback(scenario_root, progress)
                require(_tree_sha256(scenario_root / "data") == progress.get("data_tree_sha256"), "scenario data changed after its last valid checkpoint")
                require(_progress_evidence_complete(progress), "scenario checkpoint omits a completed semantic attempt")
                require(_evidence_valid(scenario_root, progress.get("evidence", {})), "scenario checkpoint evidence changed")
                if agent_path.is_file():
                    agent = load_json(agent_path)
                    if _agent_checkpoint_valid(agent, scenario_root, expected_binding):
                        return dict(agent["result"])
                    _archive_incomplete(scenario_root, args.evidence_dir, "scenario agent checkpoint changed")
                    progress = None
    scenario_root.mkdir(parents=True, exist_ok=True)
    scenario_started = time.perf_counter()
    data_dir = scenario_root / "data"
    scenario_account_root = scenario_root / ".isolated-account"
    environment = _scenario_runtime_environment(args, scenario_account_root)
    binary = args.binary
    with support.OwnwardRuntime(binary, data_dir, environment) as runtime:
        require(runtime.client is not None and runtime.binding is not None and runtime.process is not None, "Ownward runtime did not start")
        with resource.TreeSampler(runtime.process.pid) as sampler:
            items = task["information"]
            if progress is None:
                created = runtime.client.call_tool("ownward_create_batch", {"items": [
                    {"content": item["content"], "source": {"actor": "acceptance-suite", "ref": item["node_id"]}}
                    for item in items
                ]})
                created_results = created.get("results") if isinstance(created, dict) else None
                require(isinstance(created_results, list) and len(created_results) == len(items), "create batch is incomplete")
                stable_by_node: dict[str, str] = {}
                revisions: dict[str, int] = {}
                for item, value in zip(items, created_results):
                    mutation = value.get("result") if isinstance(value, dict) else None
                    information = mutation.get("information") if isinstance(mutation, dict) else None
                    require(isinstance(information, dict), "create batch item failed")
                    stable_by_node[str(item["node_id"])] = str(information["id"])
                    revisions[str(item["node_id"])] = int(information["revision"])
                progress = {
                    "schema": "ownward.product-scenario-progress/v1",
                    "binding": expected_binding,
                    "stable_by_node": stable_by_node,
                    "revisions": revisions,
                    "completed_units": {},
                    "evidence": {},
                    "data_tree_sha256": _tree_sha256(data_dir),
                }
                write_json(progress_path, progress)
            stable_by_node = {str(key): str(value) for key, value in progress["stable_by_node"].items()}
            revisions = {str(key): int(value) for key, value in progress["revisions"].items()}
            completed_units = progress["completed_units"]

            for item in items:
                node_id = str(item["node_id"])
                unit = f"initial:{node_id}"
                if unit in completed_units:
                    continue
                rollback_seconds = _begin_rollback(scenario_root, progress, unit)
                elapsed, identity, evidence = _complete_semantic_unit(
                    args, runtime, scenario_root,
                    scenario_root / "semantic-initial" / json_sha256(unit)[:16],
                    stable_by_node[node_id], revisions[node_id], deadline,
                )
                _commit_progress(scenario_root, progress, unit, {
                    "asset_id": stable_by_node[node_id], "revision": revisions[node_id],
                    "elapsed_seconds": elapsed, "rollback_seconds": rollback_seconds, **identity,
                }, evidence)

            for index, update in enumerate(task["updates"]):
                node_id = str(update["node_id"])
                unit = f"update:{index}:{node_id}"
                if unit in completed_units:
                    continue
                rollback_seconds = _begin_rollback(scenario_root, progress, unit)
                changed = runtime.client.call_tool("ownward_update", {
                    "id": stable_by_node[node_id], "expected_revision": revisions[node_id], "content": update["content"],
                })
                mutation = changed.get("result") if isinstance(changed, dict) else None
                information = mutation.get("information") if isinstance(mutation, dict) else None
                require(isinstance(information, dict) and information.get("id") == stable_by_node[node_id], "update changed stable identity")
                revisions[node_id] = int(information["revision"])
                progress["revisions"][node_id] = revisions[node_id]
                elapsed, identity, evidence = _complete_semantic_unit(
                    args, runtime, scenario_root,
                    scenario_root / "semantic-update" / json_sha256(unit)[:16],
                    stable_by_node[node_id], revisions[node_id], deadline,
                )
                _commit_progress(scenario_root, progress, unit, {
                    "asset_id": stable_by_node[node_id], "revision": revisions[node_id],
                    "elapsed_seconds": elapsed, "rollback_seconds": rollback_seconds, **identity,
                }, evidence)

            semantic_seconds = sum(float(value.get("elapsed_seconds", 0)) for value in completed_units.values())
            reverse = {stable: node for node, stable in stable_by_node.items()}
            query_attempts: list[dict[str, Any]] = []
            query_evidence: dict[str, str] = {}
            query_traces: list[Any] = []
            agent_query_seconds = 0.0
            accepted: tuple[Any, list[str], list[str], bool] | None = None
            for attempt_index in range(MAX_QUERY_ATTEMPTS):
                remaining = deadline - time.monotonic()
                require(remaining > 0, "product execution exceeded its total budget")
                query_stage = _next_attempt(scenario_root / "query")
                answer, query_trace, elapsed = _run_external_intelligence(
                    args, client=runtime.client, stage=query_stage, prompt=_query_prompt(task["query"]["question"]),
                    schema=ANSWER_SCHEMA, endpoint=runtime.binding.endpoint, bearer_token=runtime.binding.bearer_token,
                    timeout_seconds=min(args.stage_timeout, remaining),
                    enabled_tools=QUERY_TOOLS,
                )
                agent_query_seconds += elapsed
                query_traces.append(query_trace)
                attempt = {
                    "path": query_stage.relative_to(scenario_root).as_posix(),
                    "elapsed_seconds": elapsed,
                    "tool_calls": len(query_trace.calls),
                    "failed_tool_calls": sum(1 for call in query_trace.calls if call.error),
                }
                try:
                    _query_trace_metrics(query_trace)
                    returned_stable, facts = _validated_answer(answer)
                    grounded = _grounded_query_answer(query_trace, returned_stable, facts)
                    query_require(grounded, "query agent answer was not grounded in successfully read evidence")
                    query_require(set(returned_stable) <= set(reverse), "query agent returned evidence outside the frozen scenario")
                except QueryAttemptRejected as error:
                    attempt.update({"status": "rejected", "reason": str(error)})
                    write_json(query_stage / "attempt.json", {"schema": "ownward.product-query-attempt/v1", **attempt})
                    query_evidence.update(_relative_evidence(scenario_root, query_stage))
                    query_attempts.append(attempt)
                    if attempt_index + 1 == MAX_QUERY_ATTEMPTS:
                        raise RuntimeError(f"query agent exhausted {MAX_QUERY_ATTEMPTS} bounded attempts: {error}") from error
                    continue
                attempt["status"] = "accepted"
                write_json(query_stage / "attempt.json", {"schema": "ownward.product-query-attempt/v1", **attempt})
                query_evidence.update(_relative_evidence(scenario_root, query_stage))
                query_attempts.append(attempt)
                accepted = (query_trace, returned_stable, facts, grounded)
                break
            assert accepted is not None
            query_trace, returned_stable, facts, grounded = accepted
            observed = _observed(query_trace)
        returned_ids = [reverse[value] for value in returned_stable]
        navigation_ids = [
            reverse[value]
            for value in _observed(query_trace, {"ownward_navigate"})
            if value in reverse
        ]
        sampled_peak = max((int(sample.get("rss_bytes", 0)) for sample in sampler.samples), default=0) / (1024 * 1024)
        end_to_end_ms = (time.perf_counter() - scenario_started) * 1000
        agent_result = {
            "scenario_id": task["scenario_id"],
            "returned_ids": list(dict.fromkeys(returned_ids)), "answer_facts": list(dict.fromkeys(facts)),
            "navigation_ids": list(dict.fromkeys(navigation_ids)),
            "grounded": grounded,
            "semantic_ms": semantic_seconds * 1000,
            "rollback_ms": sum(float(value.get("rollback_seconds", 0)) for value in completed_units.values()) * 1000,
            "agent_query_ms": agent_query_seconds * 1000,
            "end_to_end_ms": end_to_end_ms,
            "peak_mib": max(peak_mib, sampled_peak),
            "used_navigation": any(call.name == "ownward_navigate" and not call.error for call in query_trace.calls),
            "within_resource_budget": resource_passed,
            "agent_query_attempts": len(query_attempts),
            "agent_tool_calls": sum(len(trace.calls) for trace in query_traces),
            "agent_successful_tool_calls": sum(1 for trace in query_traces for call in trace.calls if not call.error),
            "agent_failed_tool_calls": sum(1 for trace in query_traces for call in trace.calls if call.error),
        }
        evidence = dict(progress["evidence"])
        evidence.update(query_evidence)
        write_json(agent_path, {
            "schema": "ownward.product-scenario-agent-checkpoint/v2",
            "binding": expected_binding,
            "progress_sha256": sha256(progress_path),
            "evidence": evidence,
            "query_attempts": query_attempts,
            "result": agent_result,
        })
        result = agent_result
        if direct_barrier is not None:
            require(direct_lock is not None, "live direct measurement requires a serialization lock")
            try:
                direct_barrier.wait(timeout=max(0.1, deadline - time.monotonic()))
            except threading.BrokenBarrierError as error:
                raise RuntimeError("parallel agent phase did not reach the live direct-measurement checkpoint") from error
            with direct_lock:
                result = _complete_direct_measurement(
                    args,
                    task,
                    binding,
                    agent_result,
                    query_limit_ms,
                    resource_sha,
                    deadline,
                    cleanup_data=False,
                    active_runtime=runtime,
                )
    for work in scenario_root.rglob("work"):
        if work.is_dir():
            _safe_reset(work, work.parent)
    return result


def _complete_direct_measurement(
    args: argparse.Namespace,
    task: dict[str, Any],
    binding: dict[str, Any],
    agent_result: dict[str, Any],
    query_limit_ms: float,
    resource_sha: str,
    deadline: float,
    *,
    cleanup_data: bool,
    active_runtime: Any | None = None,
) -> dict[str, Any]:
    scenario_root = args.evidence_dir / str(task["scenario_id"])
    result_path = scenario_root / "result.json"
    progress_path = scenario_root / "progress.json"
    agent_path = scenario_root / "agent-result.json"
    expected_binding = _scenario_binding(args, task, binding, resource_sha)
    if result_path.is_file():
        sealed = load_json(result_path)
        require(_sealed_scenario_valid(sealed, scenario_root, expected_binding, bool(task["updates"])), "sealed scenario changed before direct measurement")
        if cleanup_data:
            _safe_reset(scenario_root / "data", scenario_root)
            _safe_reset(scenario_root / "rollback", scenario_root)
            _safe_reset(scenario_root / ".isolated-account", scenario_root)
        return dict(sealed["result"])

    require(agent_path.is_file(), "scenario agent checkpoint is missing")
    agent = load_json(agent_path)
    require(_agent_checkpoint_valid(agent, scenario_root, expected_binding), "scenario agent checkpoint is invalid")
    require(agent.get("result") == agent_result, "scenario agent result changed before direct measurement")
    progress = load_json(progress_path)
    data_dir = scenario_root / "data"
    scenario_account_root = scenario_root / ".isolated-account"
    require(data_dir.is_dir() and _tree_sha256(data_dir) == progress.get("data_tree_sha256"), "scenario data changed before direct measurement")
    agent_sha = sha256(agent_path)

    measurement: dict[str, Any] | None = None
    measurement_path: Path | None = None
    direct_root = scenario_root / "direct"
    if direct_root.exists():
        for attempt in sorted((item for item in direct_root.iterdir() if item.is_dir() and item.name.startswith("attempt-")), reverse=True):
            candidate_path = attempt / "measurement.json"
            if not candidate_path.is_file():
                continue
            candidate = load_json(candidate_path)
            if _direct_measurement_valid(candidate, expected_binding, progress, agent_sha, scenario_root):
                measurement = candidate
                measurement_path = candidate_path
                break

    if measurement is None:
        remaining = deadline - time.monotonic()
        require(remaining > 0, "product execution exceeded its total budget before direct measurement")
        attempt = _next_attempt(direct_root)
        attempt.mkdir(parents=True)
        started = time.perf_counter()
        def measure(runtime: Any) -> tuple[list[float], dict[str, Any], float, float]:
            require(runtime.client is not None and runtime.process is not None, "Ownward runtime did not start for direct measurement")
            with resource.TreeSampler(runtime.process.pid) as sampler:
                warmup_samples = _establish_warm_query_readiness(
                    runtime.client,
                    query_limit_ms,
                    deadline,
                    "direct measurement",
                    len(task["query"]["question"]),
                )
                query_started = time.perf_counter()
                direct = runtime.client.call_tool("ownward_search", {"query": task["query"]["question"], "limit": 10})
                direct_ms = (time.perf_counter() - query_started) * 1000
            sampled_peak = max((int(sample.get("rss_bytes", 0)) for sample in sampler.samples), default=0) / (1024 * 1024)
            return warmup_samples, direct, direct_ms, sampled_peak

        try:
            if active_runtime is None:
                environment = _scenario_runtime_environment(args, scenario_account_root)
                with support.OwnwardRuntime(args.binary, data_dir, environment) as runtime:
                    warmup_samples, direct, direct_ms, sampled_peak = measure(runtime)
            else:
                warmup_samples, direct, direct_ms, sampled_peak = measure(active_runtime)
        except WarmReadinessError as error:
            write_json(attempt / "readiness.json", {
                "schema": "ownward.product-warm-readiness-failure/v1",
                "binding": expected_binding,
                "progress_sha256": json_sha256(progress),
                "agent_checkpoint_sha256": agent_sha,
                "data_tree_sha256": progress["data_tree_sha256"],
                "question_sha256": expected_binding["question_sha256"],
                "query_limit_ms": query_limit_ms,
                "warmup_probe_chars": expected_binding["question_chars"],
                "warmup_samples_ms": error.samples_ms,
                "passed": False,
            })
            raise
        require(_tree_sha256(data_dir) == progress.get("data_tree_sha256"), "direct measurement changed scenario data")
        values = direct.get("results") if isinstance(direct, dict) else None
        require(isinstance(values, list), "direct search returned invalid results")
        reverse = {str(stable): str(node) for node, stable in progress["stable_by_node"].items()}
        direct_ids = [reverse[str(item.get("id", ""))] for item in values if isinstance(item, dict) and str(item.get("id", "")) in reverse]
        relation_ids = [
            reverse[str(item.get("id", ""))]
            for item in values
            if isinstance(item, dict)
            and str(item.get("id", "")) in reverse
            and "relation" in item.get("signals", [])
        ]
        measurement = {
            "schema": "ownward.product-direct-measurement/v4",
            "binding": expected_binding,
            "progress_sha256": json_sha256(progress),
            "agent_checkpoint_sha256": agent_sha,
            "data_tree_sha256": progress["data_tree_sha256"],
            "question_sha256": expected_binding["question_sha256"],
            "query_limit_ms": query_limit_ms,
            "warmup_probe_chars": expected_binding["question_chars"],
            "prior_readiness_failures": _readiness_failure_evidence(direct_root, scenario_root),
            "warmup_samples_ms": warmup_samples,
            "warmup_ms": sum(warmup_samples),
            "latency_ms": direct_ms,
            "stage_ms": (time.perf_counter() - started) * 1000,
            "sampled_peak_mib": sampled_peak,
            "direct_result": direct,
            "direct_ids": list(dict.fromkeys(direct_ids)),
            "relation_ids": list(dict.fromkeys(relation_ids)),
            "within_latency_budget": direct_ms <= query_limit_ms,
        }
        measurement_path = attempt / "measurement.json"
        write_json(measurement_path, measurement)

    assert measurement_path is not None
    result = _merge_direct_result(agent_result, measurement)
    write_json(result_path, {
        "schema": "ownward.product-scenario-checkpoint/v3",
        "binding": expected_binding,
        "agent_checkpoint_sha256": agent_sha,
        "direct_evidence_path": measurement_path.relative_to(scenario_root).as_posix(),
        "direct_evidence_sha256": sha256(measurement_path),
        "result": result,
    })
    if cleanup_data:
        _safe_reset(data_dir, scenario_root)
        _safe_reset(scenario_root / "rollback", scenario_root)
        _safe_reset(scenario_account_root, scenario_root)
    return result


def _run_scenarios(
    args: argparse.Namespace,
    tasks: list[dict[str, Any]],
    binding: dict[str, Any],
    peak_mib: float,
    resource_passed: bool,
    query_limit_ms: float,
    resource_sha: str,
    deadline: float,
    *,
    workers: int = SCENARIO_WORKERS,
    cleanup_data: bool = True,
) -> list[dict[str, Any]]:
    require(tasks, "product execution requires scenarios")
    require(workers > 0, "product execution requires at least one scenario worker")
    worker_count = min(workers, len(tasks))
    results: list[dict[str, Any]] = []
    for start in range(0, len(tasks), worker_count):
        wave = tasks[start : start + worker_count]
        fresh = all(not (args.evidence_dir / str(task["scenario_id"])).exists() for task in wave)
        barrier = threading.Barrier(len(wave)) if fresh else None
        direct_lock = threading.Lock() if fresh else None

        def run(task: dict[str, Any]) -> dict[str, Any]:
            try:
                return _run_scenario(
                    args,
                    task,
                    binding,
                    peak_mib,
                    resource_passed,
                    query_limit_ms,
                    resource_sha,
                    deadline,
                    cleanup_data=cleanup_data,
                    direct_barrier=barrier,
                    direct_lock=direct_lock,
                )
            except BaseException:
                if barrier is not None:
                    barrier.abort()
                raise

        with ThreadPoolExecutor(max_workers=len(wave), thread_name_prefix="ownward-product") as executor:
            futures = [(task, executor.submit(run, task)) for task in wave]
            agent_results: list[dict[str, Any]] = []
            failures: list[tuple[str, BaseException]] = []
            for task, future in futures:
                try:
                    agent_results.append(future.result())
                except BaseException as error:
                    failures.append((str(task["scenario_id"]), error))
        if failures:
            barrier_message = "parallel agent phase did not reach the live direct-measurement checkpoint"
            causes = [
                (scenario_id, error)
                for scenario_id, error in failures
                if not isinstance(error, threading.BrokenBarrierError) and str(error) != barrier_message
            ] or failures
            details = "; ".join(
                f"{scenario_id}: {type(error).__name__}: {error}"
                for scenario_id, error in causes
            )
            raise RuntimeError(f"parallel scenario phase failed: {details}") from causes[0][1]
        results.extend(
            _complete_direct_measurement(
                args,
                task,
                binding,
                result,
                query_limit_ms,
                resource_sha,
                deadline,
                cleanup_data=cleanup_data,
            )
            for task, result in zip(wave, agent_results)
        )
    return results


def _preflight_tasks(tasks: dict[str, Any]) -> list[dict[str, Any]]:
    sources = tasks.get("tasks")
    require(isinstance(sources, list) and len(sources) >= SCENARIO_WORKERS, "product preflight requires four independent scenarios")
    selected_tasks: list[dict[str, Any]] = []
    for index, source in enumerate(sources[:SCENARIO_WORKERS]):
        information = source.get("information", [])
        require(len(information) >= 2, "product preflight needs two independent semantic items per scenario")
        selected_tasks.append({
            "scenario_id": f"nonformal-preflight-{index + 1:02d}-{source['scenario_id']}",
            "information": [information[0], information[-1]],
            "updates": [],
            "query": {"question": "Retrieve the two independently stored statements and cite both information items."},
        })
    return selected_tasks


def _run_clean_preflight_scenarios(
    args: argparse.Namespace,
    tasks: list[dict[str, Any]],
    binding: dict[str, Any],
    peak_mib: float,
    resource_passed: bool,
    query_limit_ms: float,
    resource_sha: str,
    deadline: float,
) -> tuple[list[dict[str, Any]], float]:
    while True:
        _recover_preflight_infrastructure_samples(args, tasks, binding, resource_sha)
        started = time.perf_counter()
        effective_workers = getattr(getattr(args, "host_budget", None), "local_workers", SCENARIO_WORKERS)
        results = _run_scenarios(
            args,
            tasks,
            binding,
            peak_mib,
            resource_passed,
            query_limit_ms,
            resource_sha,
            deadline,
            workers=effective_workers,
            cleanup_data=False,
        )
        batch_wall_seconds = time.perf_counter() - started
        if not _recover_preflight_infrastructure_samples(args, tasks, binding, resource_sha):
            return results, batch_wall_seconds


def _project_qualification_wall(
    formal_tasks: list[dict[str, Any]],
    preflight_tasks: list[dict[str, Any]],
    results: list[dict[str, Any]],
    workers: int,
    batch_wall_seconds: float,
) -> dict[str, float]:
    require(len(preflight_tasks) == len(results) and results, "product preflight result set is incomplete")
    semantic_rates: list[float] = []
    rollback_rates: list[float] = []
    query_times: list[float] = []
    direct_stage_times: list[float] = []
    overhead_times: list[float] = []
    for task, result in zip(preflight_tasks, results):
        semantic_units = len(task["information"]) + len(task["updates"])
        require(semantic_units > 0, "product preflight scenario has no semantic work")
        semantic_seconds = float(result["semantic_ms"]) / 1000.0
        rollback_seconds = float(result["rollback_ms"]) / 1000.0
        query_seconds = float(result["agent_query_ms"]) / 1000.0
        direct_stage_seconds = float(result["direct_stage_ms"]) / 1000.0
        end_to_end_seconds = float(result["end_to_end_ms"]) / 1000.0
        semantic_rates.append(semantic_seconds / semantic_units)
        rollback_rates.append(rollback_seconds / semantic_units)
        query_times.append(query_seconds)
        direct_stage_times.append(direct_stage_seconds)
        overhead_times.append(max(0.0, end_to_end_seconds - semantic_seconds - rollback_seconds - query_seconds - direct_stage_seconds))

    ordered_semantic_rates = sorted(semantic_rates, reverse=True)
    per_semantic = ordered_semantic_rates[1] if len(ordered_semantic_rates) > 1 else ordered_semantic_rates[0]
    per_semantic_outlier = max(
        semantic_seconds - semantic_units * per_semantic
        for task, result in zip(preflight_tasks, results)
        for semantic_units, semantic_seconds in [(
            len(task["information"]) + len(task["updates"]),
            float(result["semantic_ms"]) / 1000.0,
        )]
    )
    per_semantic_outlier = max(0.0, per_semantic_outlier)
    per_rollback = max(rollback_rates)
    per_query = max(query_times)
    per_direct_stage = max(direct_stage_times)
    per_scenario_overhead = max(overhead_times)
    predicted_scenarios = [
        (len(task["information"]) + len(task["updates"])) * (per_semantic + per_rollback)
        + per_semantic_outlier
        + per_query
        + per_scenario_overhead
        for task in formal_tasks
    ]
    worker_loads = [0.0] * min(workers, len(predicted_scenarios))
    for predicted in predicted_scenarios:
        next_worker = min(range(len(worker_loads)), key=lambda index: (worker_loads[index], index))
        worker_loads[next_worker] += predicted
    observed_parallel_wall = max(
        (float(result["end_to_end_ms"]) - float(result["direct_stage_ms"])) / 1000.0
        for result in results
    )
    observed_direct_wall = sum(direct_stage_times)
    batch_overhead = max(0.0, batch_wall_seconds - observed_parallel_wall - observed_direct_wall)
    waves = (len(predicted_scenarios) + len(worker_loads) - 1) // len(worker_loads)
    complete_direct_waves, remaining_direct_scenarios = divmod(len(formal_tasks), len(direct_stage_times))
    projected_direct_wall = complete_direct_waves * observed_direct_wall + sum(
        sorted(direct_stage_times, reverse=True)[:remaining_direct_scenarios]
    )
    scheduled_wall = max(worker_loads) + projected_direct_wall + waves * batch_overhead
    return {
        "per_semantic_seconds": per_semantic,
        "per_semantic_outlier_seconds": per_semantic_outlier,
        "per_rollback_seconds": per_rollback,
        "per_query_seconds": per_query,
        "per_direct_stage_seconds": per_direct_stage,
        "projected_direct_stage_seconds": projected_direct_wall,
        "per_scenario_overhead_seconds": per_scenario_overhead,
        "independent_work_seconds": sum(predicted_scenarios) + projected_direct_wall,
        "scheduled_wall_seconds": scheduled_wall,
        "wall_seconds": PREFLIGHT_SAFETY_FACTOR * scheduled_wall,
    }


def _run_full_information_query_preflight(
    args: argparse.Namespace,
    source: dict[str, Any],
    binding: dict[str, Any],
    query_limit_ms: float,
    resource_sha: str,
    root: Path,
) -> tuple[dict[str, Any], Path]:
    report_path = root / "report.json"
    identity = {
        "binding": binding,
        "task_sha256": json_sha256(source),
        "resource_report_sha256": resource_sha,
        "query_limit_ms": query_limit_ms,
    }
    if report_path.is_file():
        report = load_json(report_path)
        readiness_failures = report.get("readiness_failures")
        if report.get("identity") == identity:
            require(
                report.get("passed") is True
                and isinstance(readiness_failures, dict)
                and _evidence_valid(root, readiness_failures),
                "full-information bound query already produced terminal failed or damaged evidence; selective rerun is prohibited",
            )
            return report, report_path
        require(args.resume, "full-information query preflight changed; use --resume to preserve and replace it")
        archive = root / "_audit" / f"{json_sha256(report)}.json"
        if archive.is_file():
            require(load_json(archive) == report, "full-information query preflight archive changed")
        else:
            write_json(archive, report)

    workspace = root / "workspace"
    if workspace.exists():
        require(args.resume, "full-information query preflight is incomplete; use --resume")
        _safe_reset(workspace, root)
    data_dir = workspace / "data"
    data_dir.mkdir(parents=True)
    preflight_account_root = workspace / ".isolated-account"
    preflight_env = _scenario_runtime_environment(args, preflight_account_root)
    started = time.perf_counter()
    try:
        with support.OwnwardRuntime(args.binary, data_dir, preflight_env) as runtime:
            require(runtime.client is not None, "Ownward runtime did not start for full-information query preflight")
            created = runtime.client.call_tool("ownward_create_batch", {"items": [
                {"content": item["content"], "source": {"actor": "acceptance-preflight", "ref": item["node_id"]}}
                for item in source["information"]
            ]})
            created_values = created.get("results") if isinstance(created, dict) else None
            require(isinstance(created_values, list) and len(created_values) == len(source["information"]), "full-information query preflight did not persist all information")
            initial_data_sha256 = _tree_sha256(data_dir)
            try:
                warmup_samples = _establish_warm_query_readiness(
                    runtime.client,
                    query_limit_ms,
                    time.monotonic() + min(60.0, args.max_wall_seconds),
                    "full-information query preflight",
                    len(source["query"]["question"]),
                )
            except WarmReadinessError as error:
                failure = _next_attempt(root / "readiness-failures")
                failure.mkdir(parents=True)
                write_json(failure / "readiness.json", {
                    "schema": "ownward.product-full-information-readiness-failure/v1",
                    "identity": identity,
                    "data_tree_sha256": initial_data_sha256,
                    "query_limit_ms": query_limit_ms,
                    "warmup_probe_chars": len(source["query"]["question"]),
                    "warmup_samples_ms": error.samples_ms,
                    "passed": False,
                })
                raise
            # A query may finish an already accepted, rebuildable derived generation.
            # Treat that bounded readiness transition as setup, then require the bound
            # measurement itself to be byte-for-byte read-only.
            data_before = _tree_sha256(data_dir)
            query_started = time.perf_counter()
            direct = runtime.client.call_tool("ownward_search", {"query": source["query"]["question"], "limit": 10})
            latency_ms = (time.perf_counter() - query_started) * 1000
            require(isinstance(direct, dict) and isinstance(direct.get("results"), list), "full-information query preflight returned invalid results")
    finally:
        _safe_reset(preflight_account_root, workspace)
    data_after = _tree_sha256(data_dir)
    require(data_before == data_after, "full-information query preflight changed state while reading")
    report = {
        "schema": "ownward.product-full-information-query-preflight/v3",
        "formal_evidence": False,
        "identity": identity,
        "information_count": len(source["information"]),
        "warmup_probe_chars": len(source["query"]["question"]),
        "warmup_samples_ms": warmup_samples,
        "warmup_ms": sum(warmup_samples),
        "latency_ms": latency_ms,
        "wall_seconds": time.perf_counter() - started,
        "data_tree_sha256": data_after,
        "direct_result": direct,
        "readiness_failures": _readiness_failure_evidence(root / "readiness-failures", root),
        "passed": len(source["information"]) == 5 and latency_ms <= query_limit_ms,
    }
    write_json(report_path, report)
    _safe_reset(workspace, root)
    return report, report_path


def _run_product_preflight(
    args: argparse.Namespace,
    tasks: dict[str, Any],
    binding: dict[str, Any],
    peak_mib: float,
    resource_passed: bool,
    query_limit_ms: float,
    resource_sha: str,
) -> dict[str, Any]:
    formal_tasks = tasks.get("tasks")
    require(isinstance(formal_tasks, list) and formal_tasks, "product preflight requires frozen tasks")
    selected_tasks = _preflight_tasks(tasks)
    preflight_root = args.evidence_dir / "_preflight"
    preflight_root.mkdir(parents=True, exist_ok=True)
    preflight_args = copy.copy(args)
    preflight_args.evidence_dir = preflight_root
    started = time.perf_counter()
    results, batch_wall_seconds = _run_clean_preflight_scenarios(
        preflight_args,
        selected_tasks,
        binding,
        peak_mib,
        resource_passed,
        query_limit_ms,
        resource_sha,
        time.monotonic() + min(420, args.max_wall_seconds),
    )
    for task, result in zip(selected_tasks, results):
        selected_ids = {str(item["node_id"]) for item in task["information"]}
        require(
            result["grounded"] and set(result["returned_ids"]) == selected_ids,
            "product preflight query did not retrieve and ground both independent items",
        )
        require(result["within_latency_budget"], "product preflight direct query exceeded the frozen warm-query threshold")
    full_query, full_query_path = _run_full_information_query_preflight(
        preflight_args,
        formal_tasks[1],
        binding,
        query_limit_ms,
        resource_sha,
        preflight_root / "full-information-query",
    )
    require(full_query["passed"], "full-information query preflight exceeded the frozen warm-query threshold")
    scenario_root = preflight_root / str(selected_tasks[0]["scenario_id"])
    progress = load_json(scenario_root / "progress.json")
    rollback_started = time.perf_counter()
    _begin_rollback(scenario_root, progress, "preflight-restore-cost")
    (scenario_root / "data" / ".preflight-fault").write_text("fault", encoding="utf-8")
    _recover_rollback(scenario_root, progress)
    restore_seconds = time.perf_counter() - rollback_started
    require(_tree_sha256(scenario_root / "data") == progress["data_tree_sha256"], "preflight rollback round trip changed scenario data")
    effective_workers = getattr(getattr(args, "host_budget", None), "local_workers", SCENARIO_WORKERS)
    projection = _project_qualification_wall(
        formal_tasks, selected_tasks, results, effective_workers, batch_wall_seconds,
    )
    semantic_units = sum(len(item["information"]) + len(item["updates"]) for item in formal_tasks)
    query_units = len(formal_tasks)
    estimated = projection["wall_seconds"]
    report = {
        "schema": "ownward.product-execution-preflight/v3",
        "formal_evidence": False,
        "qualification_binding": binding,
        "bindings": [_scenario_binding(preflight_args, task, binding, resource_sha) for task in selected_tasks],
        "task_set_sha256": json_sha256(tasks),
        "resource_report_sha256": resource_sha,
        "observed": {
            "scenarios": len(selected_tasks), "workers": effective_workers,
            "semantic_items": sum(len(task["information"]) for task in selected_tasks),
            "semantic_seconds": sum(float(result["semantic_ms"]) for result in results) / 1000.0,
            "agent_query_seconds": sum(float(result["agent_query_ms"]) for result in results) / 1000.0,
            "rollback_round_trip_seconds": restore_seconds,
            "full_information_query_latency_ms": full_query["latency_ms"],
            "full_information_query_wall_seconds": full_query["wall_seconds"],
            "concurrent_batch_wall_seconds": batch_wall_seconds,
            "wall_seconds": time.perf_counter() - started,
        },
        "projected": {
            "scenarios": query_units, "workers": effective_workers,
            "semantic_items": semantic_units, "queries": query_units,
            **projection,
        },
        "maximum_wall_seconds": PREFLIGHT_MAXIMUM_WALL_SECONDS,
        "required_margin_seconds": PREFLIGHT_REQUIRED_MARGIN_SECONDS,
        "full_information_query": {"path": str(full_query_path), "sha256": sha256(full_query_path)},
        "passed": full_query["passed"] and estimated <= PREFLIGHT_MAXIMUM_WALL_SECONDS - PREFLIGHT_REQUIRED_MARGIN_SECONDS,
    }
    return report


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--external-intelligence-driver", required=True)
    parser.add_argument("--external-intelligence-binary", type=Path, required=True)
    parser.add_argument("--external-intelligence-credential-file", type=Path, required=True)
    parser.add_argument("--external-intelligence-roles-json", required=True)
    parser.add_argument("--tasks", type=Path, required=True)
    parser.add_argument("--binding", type=Path, required=True)
    parser.add_argument("--resource-report", type=Path, required=True)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--stage-timeout", type=float, default=240)
    parser.add_argument("--max-wall-seconds", type=float, required=True)
    parser.add_argument("--preflight-only", action="store_true")
    parser.add_argument("--preflight-output", type=Path)
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    for name in ("binary", "external_intelligence_binary", "external_intelligence_credential_file", "tasks", "binding", "resource_report", "evidence_dir", "output"):
        setattr(args, name, getattr(args, name).resolve())
    for path, label in ((args.binary, "binary"), (args.external_intelligence_binary, "external intelligence"), (args.external_intelligence_credential_file, "external-intelligence credential locator")):
        require(path.is_file(), f"{label} file does not exist: {path}")
    roles = json.loads(args.external_intelligence_roles_json)
    require(isinstance(roles, dict) and {"semantic", "reader"} <= set(roles), "external-intelligence role profile is incomplete")
    args.external_roles = roles
    implementation = external_intelligence_runtime.selected_implementation(args.external_intelligence_driver)
    args.external_provider = implementation["provider"]
    args.evidence_dir.mkdir(parents=True, exist_ok=True)
    _scrub_ephemeral_runtime_roots(args.evidence_dir)
    external_intelligence_runtime.clean_stale_runtime_roots(args.evidence_dir.parent)
    configuration = external_intelligence_runtime.RuntimeConfiguration(
        args.external_intelligence_driver,
        args.external_intelligence_binary,
        args.external_intelligence_credential_file,
    )
    external_intelligence_runtime.validate_configuration(configuration)
    in_process_driver = external_intelligence_runtime.driver_is_in_process(configuration.driver)
    host_budget = external_intelligence.plan_host_execution_budget(
        requested_local_workers=SCENARIO_WORKERS,
        requested_external_max_active=(16 if in_process_driver else SCENARIO_WORKERS),
        in_process_external=in_process_driver,
    )
    args.host_budget = host_budget
    with external_intelligence_runtime.open_external_intelligence_runtime(
        driver=configuration.driver, binary=configuration.binary,
        credential_file=configuration.credential_file,
        max_active=host_budget.external_max_active,
        worker_processes=(1 if in_process_driver else host_budget.external_max_active),
        runtime_parent=args.evidence_dir.parent / ".external-intelligence-runtime",
    ) as transport:
        args.external_transport = transport
        args.external_intelligence_identity = transport.identity
        _execute(args)


def _execute(args: argparse.Namespace) -> None:
    tasks = load_json(args.tasks)
    binding = load_json(args.binding)
    require(tasks.get("schema") == "ownward.product-tasks/v1", "product tasks schema is invalid")
    require(binding.get("candidate") and sha256(args.binary) == binding.get("binary_sha256"), "candidate binary binding is invalid")
    version = subprocess.run([str(args.binary), "version"], check=True, capture_output=True, text=True, encoding="utf-8", timeout=30).stdout.strip()
    require(version == binding["candidate"], "candidate binary version changed")
    resource_report = load_json(args.resource_report)
    peak_mib, resource_passed, query_limit_ms = _resource_values(resource_report, binding["candidate"], binding["binary_sha256"])
    resource_sha = sha256(args.resource_report)
    deadline = time.monotonic() + args.max_wall_seconds
    if args.preflight_only:
        require(args.preflight_output is not None, "product preflight requires --preflight-output")
        report = _run_product_preflight(args, tasks, binding, peak_mib, resource_passed, query_limit_ms, resource_sha)
        write_json(args.preflight_output.resolve(), report)
        print(json.dumps(report, ensure_ascii=False))
        return
    effective_workers = getattr(getattr(args, "host_budget", None), "local_workers", SCENARIO_WORKERS)
    results = _run_scenarios(
        args, tasks["tasks"], binding, peak_mib, resource_passed, query_limit_ms, resource_sha, deadline,
        workers=effective_workers,
    )
    envelope = {
        "schema": "ownward.product-results/v1", "dataset_version": tasks["dataset_version"],
        "mode": tasks["mode"], "results": results,
        "evidence": {"resource_report": {"path": str(args.resource_report), "sha256": resource_sha}},
    }
    write_json(args.output, envelope)
    print(json.dumps({"completed": len(results), "output": str(args.output)}, ensure_ascii=False))


if __name__ == "__main__":
    main()
