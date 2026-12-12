#!/usr/bin/env python3
from __future__ import annotations

import argparse
import ctypes
from ctypes import wintypes
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import sqlite3
import statistics
import subprocess
import sys
import threading
import time
from typing import Any


REPOSITORY = Path(__file__).resolve().parents[5]
if str(REPOSITORY) not in sys.path:
    sys.path.insert(0, str(REPOSITORY))
SUITE = Path(__file__).resolve().parents[2]
if str(SUITE) not in sys.path:
    sys.path.insert(0, str(SUITE))

from benchmarks.support.ownward_mcp import OwnwardRuntime, isolated_account_environment  # noqa: E402
import resource_environment  # noqa: E402


REPORT_SCHEMA = "ownward.delivery-resource-report/v1"
THRESHOLDS_SCHEMA = "ownward.delivery-resource-thresholds/v1"
RELEASE_SCHEMA = "ownward.release-bundle/v2"
EMBEDDING_SCHEMA = "ownward.embedding-bundle/v3"

PRODUCTION_STORAGE_GENERATOR_VERSION = "ownward.production-storage-generator/v1"
REALISTIC_20K_RAW_ASSET_BYTES = 216_940_560
REALISTIC_20K_VECTOR_BYTES = 40_960_000
REALISTIC_20K_LOGICAL_SHA256 = "8a3a8fb57ed6d29d2aa3f9a7c621b5fc67df44c7162109c3b70d0c01541bd2d8"
REALISTIC_20K_IMPORT_SHA256_BY_SPACE = {
    "emb_3ea351940b656cd8366a5581c2758852": "32fbc5a914015caaded91c4205717d3ed2fb3c3b8dc881938255cb3aaa1a9cfb",
}
CALIBRATED_DERIVED_STORAGE_RATIO_MAX = 0.80
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")


def require(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


def load(path: Path) -> dict[str, Any]:
    value = json.loads(path.read_text(encoding="utf-8"))
    require(isinstance(value, dict), f"JSON document must contain an object: {path}")
    return value


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def canonical_json_sha256(path: Path) -> str:
    value = json.loads(path.read_text(encoding="utf-8"))
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    temporary.replace(path)


def percentile(values: list[float], quantile: float) -> float:
    require(values, "cannot calculate a percentile without samples")
    ordered = sorted(values)
    rank = max(0, math.ceil(quantile * len(ordered)) - 1)
    return ordered[rank]


def file_manifest(root: Path, *, exclude: set[str] | None = None) -> dict[str, dict[str, Any]]:
    excluded = exclude or set()
    result: dict[str, dict[str, Any]] = {}
    for path in sorted(root.rglob("*")):
        if path.is_symlink():
            raise RuntimeError(f"release package contains a symbolic link: {path}")
        if not path.is_file():
            continue
        relative = path.relative_to(root).as_posix()
        if relative in excluded:
            continue
        result[relative] = {"bytes": path.stat().st_size, "sha256": sha256(path)}
    return result


def validate_release(package: Path, candidate: str) -> tuple[Path, dict[str, Any], dict[str, dict[str, Any]]]:
    release = load(package / "manifest.json")
    require(release.get("schema") == RELEASE_SCHEMA and release.get("candidate") == candidate, "release manifest belongs to another candidate")
    files = release.get("files")
    require(isinstance(files, dict), "release manifest has no file inventory")
    actual = file_manifest(package, exclude={"manifest.json"})
    require(set(files) == set(actual), "release file inventory is incomplete")
    for relative, digest in files.items():
        require(isinstance(digest, str) and actual[relative]["sha256"] == digest, f"release file changed: {relative}")
    required = {"bin/ownward.exe", "bin/embedding/manifest.json", "LICENSE", "README.md"}
    require(required <= set(actual), "release package is missing a required product file")
    binary = package / "bin" / "ownward.exe"
    completed = subprocess.run([str(binary), "version"], capture_output=True, text=True, encoding="utf-8", timeout=30)
    require(completed.returncode == 0 and completed.stdout.strip() == candidate, "release binary version differs from candidate")
    embedding = load(package / "bin" / "embedding" / "manifest.json")
    require(embedding.get("schema") == EMBEDDING_SCHEMA, "release embedding manifest has an unexpected schema")
    require(release.get("embedding_space") == embedding.get("space", {}).get("id"), "release vector space binding changed")
    require(release.get("embedding_legal_materials") == embedding.get("legal", {}).get("legal_materials_id"), "release legal-material binding changed")
    require(embedding.get("model", {}).get("sha256") == "6fa0c02a9c302be6f977521d399b4de3a46310a4f2621ee0063747881b673f67", "release contains another embedding model")
    require(embedding.get("runtime", {}).get("source_archive_sha256") == "2e3b3f6493af16a1c5eba8408fb678ad246c8585d88b1dbaa9d245ee1c2e53e8", "release contains another embedding runtime")
    embedding_root = package / "bin" / "embedding"
    bound_files = {
        str(embedding["model"]["path"]): str(embedding["model"]["sha256"]),
        **{str(path): str(digest) for path, digest in embedding["runtime"]["files"].items()},
        **{str(path): str(digest) for path, digest in embedding["legal"]["files"].items()},
    }
    for relative, expected in bound_files.items():
        path = (embedding_root / Path(relative)).resolve()
        require(path.is_relative_to(embedding_root.resolve()) and path.is_file(), f"embedding artifact is missing: {relative}")
        require(sha256(path) == expected, f"embedding artifact changed: {relative}")
    legal_binding = {
        "model_sha256": str(embedding["model"]["sha256"]),
        "files": dict(sorted(embedding["legal"]["files"].items())),
    }
    encoded = json.dumps(legal_binding, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    expected_legal_materials = "legal_" + hashlib.sha256(encoded).hexdigest()[:32]
    require(embedding["legal"]["legal_materials_id"] == expected_legal_materials, "embedding legal-material identity is invalid")
    return binary, embedding, actual


if os.name == "nt":
    TH32CS_SNAPPROCESS = 0x00000002
    PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
    PROCESS_VM_READ = 0x0010
    INVALID_HANDLE_VALUE = ctypes.c_void_p(-1).value

    class PROCESSENTRY32W(ctypes.Structure):
        _fields_ = [
            ("dwSize", wintypes.DWORD), ("cntUsage", wintypes.DWORD), ("th32ProcessID", wintypes.DWORD),
            ("th32DefaultHeapID", ctypes.POINTER(ctypes.c_ulong)), ("th32ModuleID", wintypes.DWORD),
            ("cntThreads", wintypes.DWORD), ("th32ParentProcessID", wintypes.DWORD),
            ("pcPriClassBase", wintypes.LONG), ("dwFlags", wintypes.DWORD), ("szExeFile", wintypes.WCHAR * 260),
        ]

    class PROCESS_MEMORY_COUNTERS_EX(ctypes.Structure):
        _fields_ = [
            ("cb", wintypes.DWORD), ("PageFaultCount", wintypes.DWORD),
            ("PeakWorkingSetSize", ctypes.c_size_t), ("WorkingSetSize", ctypes.c_size_t),
            ("QuotaPeakPagedPoolUsage", ctypes.c_size_t), ("QuotaPagedPoolUsage", ctypes.c_size_t),
            ("QuotaPeakNonPagedPoolUsage", ctypes.c_size_t), ("QuotaNonPagedPoolUsage", ctypes.c_size_t),
            ("PagefileUsage", ctypes.c_size_t), ("PeakPagefileUsage", ctypes.c_size_t),
            ("PrivateUsage", ctypes.c_size_t),
        ]

    kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    psapi = ctypes.WinDLL("psapi", use_last_error=True)
    kernel32.CreateToolhelp32Snapshot.argtypes = [wintypes.DWORD, wintypes.DWORD]
    kernel32.CreateToolhelp32Snapshot.restype = wintypes.HANDLE
    kernel32.Process32FirstW.argtypes = [wintypes.HANDLE, ctypes.POINTER(PROCESSENTRY32W)]
    kernel32.Process32FirstW.restype = wintypes.BOOL
    kernel32.Process32NextW.argtypes = [wintypes.HANDLE, ctypes.POINTER(PROCESSENTRY32W)]
    kernel32.Process32NextW.restype = wintypes.BOOL
    kernel32.OpenProcess.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
    kernel32.OpenProcess.restype = wintypes.HANDLE
    kernel32.GetProcessTimes.argtypes = [wintypes.HANDLE, ctypes.POINTER(wintypes.FILETIME), ctypes.POINTER(wintypes.FILETIME), ctypes.POINTER(wintypes.FILETIME), ctypes.POINTER(wintypes.FILETIME)]
    kernel32.GetProcessTimes.restype = wintypes.BOOL
    kernel32.CloseHandle.argtypes = [wintypes.HANDLE]
    kernel32.CloseHandle.restype = wintypes.BOOL
    psapi.GetProcessMemoryInfo.argtypes = [wintypes.HANDLE, ctypes.POINTER(PROCESS_MEMORY_COUNTERS_EX), wintypes.DWORD]
    psapi.GetProcessMemoryInfo.restype = wintypes.BOOL


def _filetime(value: wintypes.FILETIME) -> int:
    return (value.dwHighDateTime << 32) | value.dwLowDateTime


def _process_snapshot() -> dict[int, tuple[int, str]]:
    require(os.name == "nt", "complete delivery resources currently require the pinned Windows runtime")
    handle = kernel32.CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0)
    require(handle != INVALID_HANDLE_VALUE, "could not enumerate the Windows process tree")
    result: dict[int, tuple[int, str]] = {}
    try:
        entry = PROCESSENTRY32W()
        entry.dwSize = ctypes.sizeof(PROCESSENTRY32W)
        if kernel32.Process32FirstW(handle, ctypes.byref(entry)):
            while True:
                result[int(entry.th32ProcessID)] = (int(entry.th32ParentProcessID), str(entry.szExeFile))
                if not kernel32.Process32NextW(handle, ctypes.byref(entry)):
                    break
    finally:
        kernel32.CloseHandle(handle)
    return result


def _descendants(root_pid: int, snapshot: dict[int, tuple[int, str]]) -> set[int]:
    selected = {root_pid}
    changed = True
    while changed:
        changed = False
        for pid, (parent, _) in snapshot.items():
            if parent in selected and pid not in selected:
                selected.add(pid)
                changed = True
    return selected


def _process_metrics(pid: int) -> tuple[int, int] | None:
    handle = kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION | PROCESS_VM_READ, False, pid)
    if not handle:
        return None
    try:
        memory = PROCESS_MEMORY_COUNTERS_EX()
        memory.cb = ctypes.sizeof(PROCESS_MEMORY_COUNTERS_EX)
        if not psapi.GetProcessMemoryInfo(handle, ctypes.byref(memory), memory.cb):
            return None
        creation, exit_time, kernel, user = wintypes.FILETIME(), wintypes.FILETIME(), wintypes.FILETIME(), wintypes.FILETIME()
        if not kernel32.GetProcessTimes(handle, ctypes.byref(creation), ctypes.byref(exit_time), ctypes.byref(kernel), ctypes.byref(user)):
            return None
        return int(memory.WorkingSetSize), _filetime(kernel) + _filetime(user)
    finally:
        kernel32.CloseHandle(handle)


def sample_tree(root_pid: int) -> dict[str, Any]:
    snapshot = _process_snapshot()
    pids = _descendants(root_pid, snapshot)
    processes = []
    total_rss = 0
    total_cpu = 0
    for pid in sorted(pids):
        metrics = _process_metrics(pid)
        if metrics is None:
            continue
        rss, cpu = metrics
        total_rss += rss
        total_cpu += cpu
        processes.append({"pid": pid, "parent_pid": snapshot.get(pid, (0, ""))[0], "name": snapshot.get(pid, (0, ""))[1], "rss_bytes": rss})
    require(any(item["pid"] == root_pid for item in processes), "Ownward process disappeared during resource sampling")
    return {"captured_at": time.time(), "rss_bytes": total_rss, "cpu_100ns": total_cpu, "processes": processes}


class TreeSampler:
    def __init__(self, root_pid: int) -> None:
        self.root_pid = root_pid
        self.samples: list[dict[str, Any]] = []
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)

    def __enter__(self) -> "TreeSampler":
        self._thread.start()
        return self

    def __exit__(self, *_: Any) -> None:
        self._stop.set()
        self._thread.join(timeout=2)

    def _run(self) -> None:
        while not self._stop.is_set():
            try:
                self.samples.append(sample_tree(self.root_pid))
            except RuntimeError:
                pass
            self._stop.wait(0.05)


def tree_cpu_percent(before: dict[str, Any], after: dict[str, Any]) -> float:
    elapsed = float(after["captured_at"]) - float(before["captured_at"])
    require(elapsed > 0, "invalid process sampling interval")
    used = max(0, int(after["cpu_100ns"]) - int(before["cpu_100ns"])) / 10_000_000
    return used / elapsed / max(1, os.cpu_count() or 1) * 100


def call(client: Any, name: str, arguments: dict[str, Any]) -> Any:
    started = time.perf_counter()
    result = client.call_tool(name, arguments)
    return result, (time.perf_counter() - started) * 1000


def _run_cli_json(binary: Path, args: list[str], environment: dict[str, str], *, timeout: float = 60.0) -> dict[str, Any]:
    flags = getattr(subprocess, "CREATE_NO_WINDOW", 0) if os.name == "nt" else 0
    completed = subprocess.run(
        [str(binary), *args],
        capture_output=True,
        text=True,
        encoding="utf-8",
        env=environment,
        timeout=timeout,
        creationflags=flags,
    )
    require(
        completed.returncode == 0,
        f"Ownward CLI {args[0] if args else ''} failed ({completed.returncode}): {completed.stderr.strip()}",
    )
    value = json.loads(completed.stdout)
    require(isinstance(value, dict), f"Ownward CLI {args[0] if args else ''} did not emit a JSON object")
    return value


def _has_exact_semantic_signal(item: Any) -> bool:
    if not isinstance(item, dict):
        return False
    signals = item.get("signals")
    return isinstance(signals, list) and any(isinstance(sig, str) and sig == "semantic" for sig in signals)


def _require_hybrid_search_result(result: Any, label: str) -> None:
    require(isinstance(result, dict), f"{label} did not return a JSON object")
    require(
        result.get("vector_degraded") is False,
        f"{label} degraded instead of executing hybrid vector search (vector_degraded={result.get('vector_degraded')!r})",
    )
    hits = result.get("results")
    require(
        isinstance(hits, list) and any(_has_exact_semantic_signal(item) for item in hits),
        f"{label} returned no hit carrying the exact 'semantic' vector signal",
    )


def _verify_persisted_batch_vectors(workload_dir: Path, expected_items: list[tuple[str, int]]) -> int:
    require(bool(expected_items), "document embedding batch is empty")
    distinct_ids = {aid for aid, _ in expected_items}
    require(len(distinct_ids) == len(expected_items), "document embedding batch returned duplicate asset IDs")
    ptr_file = workload_dir / "storage.json"
    require(ptr_file.is_file(), "workload storage.json is missing")
    ptr = json.loads(ptr_file.read_text(encoding="utf-8"))
    store_id = str(ptr.get("id", "")).strip()
    require(bool(store_id), "workload storage.json is missing active store id")
    db_path = workload_dir / "stores" / store_id / "ownward.sqlite"
    require(db_path.is_file(), "workload ownward.sqlite is missing")
    uri = f"file:{db_path.as_posix()}?mode=ro"
    conn = sqlite3.connect(uri, uri=True, timeout=5.0, isolation_level=None)
    try:
        conn.execute("BEGIN DEFERRED")
        gen_row = conn.execute(
            "SELECT g.seq FROM derived_state d JOIN generations g ON g.id = d.generation WHERE d.singleton = 1"
        ).fetchone()
        require(gen_row is not None, "workload SQLite is missing active generation")
        gen_seq = int(gen_row[0])
        verified = 0
        for asset_id, asset_rev in expected_items:
            row = conn.execute(
                """SELECT EXISTS(
                    SELECT 1 FROM live_assets a
                    JOIN organizations o ON o.asset = a.id AND o.revision = a.revision AND o.gen_id = ? AND o.state = 'active'
                    JOIN vectors v ON v.organization = o.id
                    WHERE a.id = ? AND a.revision = ? AND length(v.data) > 0
                )""",
                (gen_seq, asset_id, asset_rev),
            ).fetchone()
            require(
                row is not None and int(row[0]) == 1,
                f"batch item ({asset_id!r}, rev={asset_rev}) is missing an active generation vector row",
            )
            verified += 1
        conn.execute("ROLLBACK")
        return verified
    finally:
        conn.close()


def run_cold_samples(binary: Path, workspace: Path, environment: dict[str, str], count: int) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    durations: list[dict[str, Any]] = []
    samples: list[dict[str, Any]] = []
    seed_dir = workspace / "cold-seed"
    seed_dir.mkdir(parents=True, exist_ok=True)
    with OwnwardRuntime(binary, seed_dir, environment, startup_seconds=15, operation_seconds=30) as runtime:
        seed, _ = call(runtime.client, "ownward_create", {
            "content": "旅行准备经验：出发前备妥护照复印件、离线导航地图与随身常用应急药品清单。",
        })
        require(bool(seed.get("id")), "cold seed was not stored")
        seeded_counts = _run_cli_json(binary, ["maintain", "--data-dir", str(seed_dir)], runtime.runtime_environment)
        require(seeded_counts.get("local_vector_ready") == 1, "cold-seed maintenance did not retain the short vector")
        _run_cli_json(binary, ["stop", "--data-dir", str(seed_dir)], runtime.runtime_environment)
    require(
        not (seed_dir / "runtime" / "mcp-service.json").exists()
        and not (seed_dir / "runtime" / "mcp-control.json").exists(),
        "cold-seed pre-seed left an active daemon descriptor before cold measurement",
    )
    for index in range(count):
        data_dir = workspace / f"cold-{index + 1}"
        shutil.copytree(seed_dir, data_dir)
        require(
            not (data_dir / "runtime" / "mcp-service.json").exists()
            and not (data_dir / "runtime" / "mcp-control.json").exists(),
            f"cold-{index + 1} pre-seed left an active daemon descriptor before cold measurement",
        )
        time.sleep(1.5)
        started = time.perf_counter()
        runtime = OwnwardRuntime(binary, data_dir, environment, startup_seconds=15, operation_seconds=15)
        runtime.__enter__()
        try:
            require(runtime.client is not None and runtime.process is not None, "Ownward runtime did not start")
            server_ms = (time.perf_counter() - started) * 1000
            with TreeSampler(runtime.process.pid) as sampler:
                search_result, query_ms = call(
                    runtime.client,
                    "ownward_search",
                    {"query": "如何恢复我此前记录的旅行准备经验？", "limit": 10},
                )
                total_ms = (time.perf_counter() - started) * 1000
                sampler.samples.append(sample_tree(runtime.process.pid))
                time.sleep(0.1)
            _require_hybrid_search_result(search_result, f"cold-{index + 1} first hybrid search")
            cold_process_names = {
                str(proc["name"]).lower()
                for sample in sampler.samples
                for proc in sample.get("processes", [])
            }
            observed_model = "llama-server.exe" in cold_process_names
            require(observed_model, f"cold-{index + 1} process tree did not contain llama-server.exe")
            durations.append({
                "server_start_ms": server_ms,
                "first_query_ms": query_ms,
                "total_ms": total_ms,
                "vector_degraded": False,
                "semantic_signal": True,
                "observed_model_runtime": observed_model,
            })
            samples.extend(sampler.samples)
        finally:
            runtime.close()
    return durations, samples


def run_warm_workload(binary: Path, workspace: Path, environment: dict[str, str], query_count: int, document_count: int, idle_seconds: int) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    workload_dir = workspace / "workload"
    runtime = OwnwardRuntime(binary, workload_dir, environment, startup_seconds=15, operation_seconds=30)
    runtime.__enter__()
    try:
        require(runtime.client is not None and runtime.process is not None, "Ownward runtime did not start")
        warmup_created, _ = call(
            runtime.client,
            "ownward_create",
            {
                "content": "预热本地向量能力：核心记忆引擎默认使用随包本地模型计算短文本向量。",
                "source": {"actor": "delivery-resource", "ref": "warmup-0"},
            },
        )
        require(
            isinstance(warmup_created, dict)
            and isinstance(warmup_created.get("id"), str) and warmup_created.get("revision") == 1,
            "warmup create failed",
        )
        warmup_counts = _run_cli_json(
            binary,
            ["maintain", "--data-dir", str(workload_dir)],
            runtime.runtime_environment,
            timeout=60,
        )
        require(warmup_counts.get("local_vector_ready") == 1, "warmup maintain did not persist short vector")
        warmup_search, _ = call(runtime.client, "ownward_search", {"query": "预热本地向量能力与短文本向量计算", "limit": 10})
        _require_hybrid_search_result(warmup_search, "warmup hybrid search")

        query_latencies: list[float] = []
        documents = [
            {"content": f"长期信息样本 {index + 1}：用户在不同阶段总结的可复用方法与适用场景。", "source": {"actor": "delivery-resource", "ref": f"doc-{index + 1}"}}
            for index in range(document_count)
        ]
        with TreeSampler(runtime.process.pid) as working_sampler:
            embed_started = time.perf_counter()
            created, _ = call(runtime.client, "ownward_create_batch", {"items": documents})
            require(isinstance(created, dict) and len(created.get("results", [])) == document_count, "document embedding workload did not persist every item")
            expected_batch: list[tuple[str, int]] = []
            for entry in created.get("results", []):
                info = entry.get("result") if isinstance(entry, dict) else None
                require(
                    isinstance(info, dict)
                    and isinstance(info.get("id"), str)
                    and bool(info["id"].strip())
                    and isinstance(info.get("revision"), int)
                    and info["revision"] > 0,
                    f"document embedding batch returned invalid item metadata: {entry!r}",
                )
                expected_batch.append((info["id"].strip(), int(info["revision"])))
            batch_counts = _run_cli_json(
                binary,
                ["maintain", "--data-dir", str(workload_dir)],
                runtime.runtime_environment,
                timeout=60,
            )
            document_ms = (time.perf_counter() - embed_started) * 1000
            require(
                batch_counts.get("local_vector_ready") == 1 + document_count,
                f"document embedding maintain did not persist vectors for all {document_count} items (counts={batch_counts})",
            )
            verified_embedded = _verify_persisted_batch_vectors(workload_dir, expected_batch)
            require(
                verified_embedded == document_count,
                f"verified embedded vector count {verified_embedded} != expected {document_count}",
            )
            working_sampler.samples.append(sample_tree(runtime.process.pid))
            for index in range(query_count):
                warm_search, latency = call(runtime.client, "ownward_search", {"query": f"第 {index + 1} 次查找可复用方法和适用场景", "limit": 10})
                _require_hybrid_search_result(warm_search, f"warm query {index + 1}")
                query_latencies.append(latency)
        # Working allocations may finish reclamation immediately after the last
        # query. Stable idle starts only after this fixed settling interval.
        time.sleep(2)
        before = sample_tree(runtime.process.pid)
        time.sleep(idle_seconds)
        after = sample_tree(runtime.process.pid)
        all_samples = working_sampler.samples + [before, after]
        process_names = {str(item["name"]).lower() for sample in all_samples for item in sample["processes"]}
        result = {
            "query_samples_ms": query_latencies,
            "query_p95_ms": percentile(query_latencies, 0.95),
            "document_batch_ms": document_ms,
            "document_ms_per_item": document_ms / document_count,
            "embedded_document_count": verified_embedded,
            "working_peak_rss_bytes": max(sample["rss_bytes"] for sample in working_sampler.samples),
            "idle_rss_bytes": after["rss_bytes"],
            "idle_cpu_percent": tree_cpu_percent(before, after),
            "observed_process_names": sorted(process_names),
            "observed_model_runtime": any(name == "llama-server.exe" for name in process_names),
        }
        return result, all_samples
    finally:
        runtime.close()


def check(name: str, passed: bool, **values: Any) -> dict[str, Any]:
    return {"name": name, "passed": bool(passed), **values}


def expected_composition_identities() -> tuple[str, str]:
    comp = load(REPOSITORY / "manifests" / "compositions" / "v1" / "current-collaborative.json")
    comp_id = str(comp.get("identity", "")).strip()
    kernel_id = ""
    for item in comp.get("components", []):
        if isinstance(item, dict) and item.get("role") == "kernel":
            kernel_id = str(item.get("identity", "")).strip()
            break
    require(HEX64_RE.fullmatch(comp_id) is not None and HEX64_RE.fullmatch(kernel_id) is not None, "sealed composition or kernel identity is invalid")
    return comp_id, kernel_id


def validate_production_storage_report(
    performance: dict[str, Any],
    *,
    candidate: str,
    binary_digest: str,
    thresholds_path: Path,
    thresholds: dict[str, Any],
    expected_thresholds_path: Path | None = None,
    expected_embedding_space: str | None = None,
    expected_composition: str | None = None,
    expected_kernel_generation: str | None = None,
) -> None:
    if expected_thresholds_path is not None:
        require(
            thresholds_path.resolve() == expected_thresholds_path.resolve(),
            "delivery resource thresholds must use the pinned product_resource thresholds.json",
        )
    limit_ratio_max = thresholds.get("limits", {}).get("derived_storage_over_raw_plus_vectors_ratio_max")
    require(
        isinstance(limit_ratio_max, (int, float))
        and math.isclose(float(limit_ratio_max), CALIBRATED_DERIVED_STORAGE_RATIO_MAX, rel_tol=0.0, abs_tol=1e-9),
        "delivery derived-storage ratio limit diverged from calibrated 20k realistic baseline (0.80)",
    )
    require(
        performance.get("schema") == "ownward.production-storage-report/v1",
        "production storage report has an unexpected schema",
    )
    require(
        performance.get("candidate") == candidate
        and performance.get("release_binary_version") == candidate
        and performance.get("release_binary_sha256") == binary_digest,
        "production performance report belongs to another candidate or binary",
    )
    require(
        performance.get("thresholds_sha256") == sha256(thresholds_path),
        "production storage report was not measured against the pinned thresholds.json",
    )
    workload = thresholds["workload"]
    expected_profile = workload.get("production_workload_profile", "realistic")
    require(
        performance.get("mode") == "gate"
        and expected_profile == "realistic"
        and performance.get("workload_profile") == expected_profile,
        "production storage report must be generated in formal gate mode with the realistic workload",
    )
    require(
        performance.get("generator_version") == PRODUCTION_STORAGE_GENERATOR_VERSION,
        "production storage report is missing or mismatched on generator_version",
    )
    require(
        performance.get("sqlite_format") == 1
        and performance.get("derived_layout") == 1
        and performance.get("derived_schema") == "ownward.derived/v5",
        "production storage report did not measure SQLite format 1 / derived layout 1 / derived_schema v5",
    )
    active_comp = performance.get("active_composition")
    active_kern = performance.get("active_kernel_generation")
    require(
        isinstance(active_comp, str) and HEX64_RE.fullmatch(active_comp) is not None
        and isinstance(active_kern, str) and HEX64_RE.fullmatch(active_kern) is not None,
        "production storage report is missing active composition or kernel generation from SQLite authority_header",
    )
    if expected_composition is not None:
        require(
            active_comp == expected_composition,
            "production storage report active_composition does not match sealed composition manifest",
        )
    if expected_kernel_generation is not None:
        require(
            active_kern == expected_kernel_generation,
            "production storage report active_kernel_generation does not match sealed kernel generation",
        )

    report_space = performance.get("embedding_space")
    require(
        isinstance(report_space, str) and len(report_space.strip()) > 0,
        "production storage report is missing active embedding_space",
    )
    if expected_embedding_space is not None:
        require(
            report_space == expected_embedding_space,
            "production storage report embedding_space does not match candidate release bundle",
        )

    scale = workload["production_scale"]
    dimensions = workload["production_dimensions"]
    require(
        scale == 20000 and dimensions == 512
        and performance.get("scale") == scale and performance.get("dimensions") == dimensions,
        "production storage workload does not use the frozen 20k scale and 512 vector dimensions",
    )
    require(
        performance.get("logical_input_sha256") == REALISTIC_20K_LOGICAL_SHA256,
        "production storage report logical_input_sha256 does not match the frozen 20k realistic corpus",
    )
    import_sha = performance.get("import_fixture_sha256")
    require(
        isinstance(import_sha, str)
        and HEX64_RE.fullmatch(import_sha) is not None
        and import_sha != REALISTIC_20K_LOGICAL_SHA256,
        "production storage report import_fixture_sha256 is missing or invalid",
    )
    if report_space in REALISTIC_20K_IMPORT_SHA256_BY_SPACE:
        require(
            import_sha == REALISTIC_20K_IMPORT_SHA256_BY_SPACE[report_space],
            "production storage report import_fixture_sha256 does not match expected space-bound fixture digest",
        )

    breakdown = performance.get("breakdown")
    require(isinstance(breakdown, dict), "production storage report is missing measured breakdown")
    expected_full_blocks = scale // 992
    expected_tail_members = scale % 992
    expected_blocks = expected_full_blocks + (1 if expected_tail_members > 0 else 0)
    expected_per_level_pages = expected_full_blocks * 16 + (expected_tail_members + 61) // 62
    expected_filter_pages = 2 * expected_per_level_pages
    require(
        breakdown.get("live_asset_count") == scale
        and breakdown.get("active_organization_count") == scale
        and breakdown.get("vector_count") == scale
        and breakdown.get("packed_member_count") == scale
        and breakdown.get("vector_delta_count") == 0
        and breakdown.get("vector_block_count") == expected_blocks
        and breakdown.get("full_vector_block_count") == expected_full_blocks
        and breakdown.get("tail_vector_block_members") == expected_tail_members
        and breakdown.get("level0_filter_page_count") == expected_per_level_pages
        and breakdown.get("level1_filter_page_count") == expected_per_level_pages
        and breakdown.get("vector_filter_page_count") == expected_filter_pages
        and isinstance(breakdown.get("vectors_btree_depth"), int)
        and breakdown["vectors_btree_depth"] >= 3,
        "production storage report breakdown record/vector/block/filter-page/btree-depth steady-state structure is incomplete or inconsistent",
    )
    raw_bytes = breakdown.get("raw_asset_bytes")
    vec_bytes = breakdown.get("vector_bytes")
    require(
        raw_bytes == REALISTIC_20K_RAW_ASSET_BYTES and vec_bytes == REALISTIC_20K_VECTOR_BYTES,
        "production storage report breakdown raw_asset_bytes or vector_bytes diverged from frozen 20k realistic workload",
    )
    page_size = breakdown.get("page_size")
    page_count = breakdown.get("compacted_page_count")
    compacted_bytes = breakdown.get("compacted_full_sqlite_bytes")
    authority_bytes = breakdown.get("authority_backup_sqlite_bytes")
    derived_bytes = breakdown.get("derived_storage_bytes")
    aux_bytes = breakdown.get("auxiliary_non_sqlite_bytes")
    require(
        page_size == 16384
        and isinstance(page_count, int) and page_count > 0
        and compacted_bytes == page_size * page_count
        and isinstance(authority_bytes, int) and 0 < authority_bytes < compacted_bytes
        and derived_bytes == compacted_bytes - authority_bytes
        and isinstance(aux_bytes, int) and aux_bytes >= 0,
        "production storage report SQLite page/compaction/backup byte accounting is inconsistent",
    )
    require(breakdown.get("dbstat_available") is True, "production storage report must include SQLite dbstat accounting")
    derived_objs = breakdown.get("derived_object_bytes")
    require(
        isinstance(derived_objs, dict)
        and len(derived_objs) > 0
        and all(isinstance(v, int) and v >= 0 for v in derived_objs.values())
        and 0 < sum(derived_objs.values()) <= compacted_bytes,
        "production storage report derived_object_bytes is missing or out of bounds",
    )
    overflow_objs = breakdown.get("overflow_pages_by_object") or {}
    require(
        isinstance(overflow_objs, dict)
        and overflow_objs.get("vector_blocks", 0) == 0
        and overflow_objs.get("vector_filter_pages", 0) == 0,
        "production storage report detected overflow pages on fixed-width vector tables",
    )

    mib = 1024 * 1024
    recomputed_ratio = derived_bytes / (raw_bytes + vec_bytes)
    recomputed_storage_mib = (compacted_bytes + aux_bytes) / mib
    recomputed_raw_mib = raw_bytes / mib
    recomputed_vec_mib = vec_bytes / mib
    recomputed_derived_mib = derived_bytes / mib
    for field, expected in (
        ("derived_storage_over_raw_plus_vectors_ratio", recomputed_ratio),
        ("storage_mib_at_scale", recomputed_storage_mib),
        ("raw_asset_mib", recomputed_raw_mib),
        ("vector_mib", recomputed_vec_mib),
        ("derived_storage_mib", recomputed_derived_mib),
    ):
        actual_val = performance.get(field)
        require(
            isinstance(actual_val, (int, float)) and math.isclose(float(actual_val), expected, rel_tol=0.0, abs_tol=1e-9),
            f"production storage report {field} disagrees with breakdown recomputation ({actual_val} != {expected})",
        )
    require(
        performance.get("passed") is True and recomputed_ratio <= limit_ratio_max,
        f"production storage report failed its gate checks (derived_ratio={recomputed_ratio:.6f}, limit={limit_ratio_max})",
    )


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--package", type=Path, required=True)
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--production-storage-report", type=Path, required=True)
    parser.add_argument("--thresholds", type=Path, default=Path(__file__).with_name("thresholds.json"))
    parser.add_argument("--workspace", type=Path, required=True)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    require(os.name == "nt", "first-version complete delivery resource acceptance requires Windows")
    candidate = args.candidate.strip()
    require(re.fullmatch(r"(?:[0-9a-f]{40}|[0-9a-f]{64})", candidate) is not None, "candidate must be a sealed lowercase identity")
    package = args.package.resolve()
    thresholds_path = args.thresholds.resolve()
    performance_path = args.production_storage_report.resolve()
    workspace = args.workspace.resolve()
    evidence_dir = args.evidence_dir.resolve()
    require(package.is_dir() and thresholds_path.is_file() and performance_path.is_file(), "required delivery resource input is missing")
    require(not workspace.exists() or not any(workspace.iterdir()), "delivery resource workspace must be empty")
    workspace.mkdir(parents=True, exist_ok=True)
    evidence_dir.mkdir(parents=True, exist_ok=True)

    thresholds = load(thresholds_path)
    require(thresholds.get("schema") == THRESHOLDS_SCHEMA, "delivery resource thresholds have an unexpected schema")
    basis_path = REPOSITORY / str(thresholds["basis"]["embedding_resource_report"])
    require(
        basis_path.is_file() and canonical_json_sha256(basis_path) == thresholds["basis"]["embedding_resource_report_sha256"],
        "delivery threshold basis changed: embedding_resource_report",
    )
    limits = thresholds["limits"]
    workload = thresholds["workload"]

    binary, embedding, package_files = validate_release(package, candidate)
    binary_digest = sha256(binary)
    expected_comp, expected_kern = expected_composition_identities()
    installed_bytes = sum(int(item["bytes"]) for item in package_files.values()) + (package / "manifest.json").stat().st_size
    performance = load(performance_path)
    validate_production_storage_report(
        performance,
        candidate=candidate,
        binary_digest=binary_digest,
        thresholds_path=thresholds_path,
        thresholds=thresholds,
        expected_thresholds_path=Path(__file__).with_name("thresholds.json").resolve(),
        expected_embedding_space=str(embedding["space"]["id"]),
        expected_composition=expected_comp,
        expected_kernel_generation=expected_kern,
    )

    account_env_root = evidence_dir / ".isolated-account"
    environment = isolated_account_environment(os.environ, account_env_root)
    environment["OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION"] = str(
        (REPOSITORY / "benchmarks" / "support" / "fixtures" / "external-intelligence-runtime.json").resolve()
    )
    try:
        cold_ms, cold_samples = run_cold_samples(binary, workspace, environment, int(workload["cold_start_samples"]))
        warm, warm_samples = run_warm_workload(
            binary, workspace, environment,
            int(workload["warm_query_samples"]), int(workload["document_samples"]), int(workload["idle_observation_seconds"]),
        )
    finally:
        shutil.rmtree(account_env_root, ignore_errors=True)

    package_evidence = {
        "schema": "ownward.release-package-evidence/v2",
        "candidate": candidate,
        "package": str(package),
        "files": package_files,
        "installed_bytes": installed_bytes,
        "release_manifest_sha256": sha256(package / "manifest.json"),
        "embedding_space": embedding["space"]["id"],
        "embedding_legal_materials": embedding["legal"]["legal_materials_id"],
        "runtime_confirmation_files": sorted(str(path.relative_to(workspace)) for path in workspace.rglob("embedding-terms-acceptance.json")),
    }
    process_evidence = {
        "schema": "ownward.process-tree-evidence/v1",
        "candidate": candidate,
        "cold_samples": cold_samples,
        "warm_samples": warm_samples,
    }
    workload_evidence = {
        "schema": "ownward.delivery-workload-evidence/v1",
        "candidate": candidate,
        "cold_start_samples": cold_ms,
        "cold_start_p95_ms": percentile([item["total_ms"] for item in cold_ms], 0.95),
        "warm": warm,
        "production_storage_report": str(performance_path),
        "production_storage_report_sha256": sha256(performance_path),
        "production_scale": performance["scale"],
        "production_dimensions": performance["dimensions"],
        "production_storage_mib": performance["storage_mib_at_scale"],
        "derived_storage_ratio": performance["derived_storage_over_raw_plus_vectors_ratio"],
    }
    package_evidence_path = evidence_dir / "package-manifest.json"
    process_evidence_path = evidence_dir / "process-samples.json"
    workload_evidence_path = evidence_dir / "workload-results.json"
    write_json(package_evidence_path, package_evidence)
    write_json(process_evidence_path, process_evidence)
    write_json(workload_evidence_path, workload_evidence)

    require(not package_evidence["runtime_confirmation_files"], "blank product state created a model-terms confirmation file")

    mib = 1024 * 1024
    cold_all_hybrid = all(
        item.get("observed_model_runtime") is True
        and item.get("semantic_signal") is True
        and item.get("vector_degraded") is False
        for item in cold_ms
    )
    checks = [
        check("release-package-completeness", True, file_count=len(package_files), embedding_space=embedding["space"]["id"]),
        check("installed-footprint", installed_bytes / mib <= limits["installed_footprint_mib_max"], actual_mib=installed_bytes / mib, maximum_mib=limits["installed_footprint_mib_max"]),
        check("complete-process-tree", warm["observed_model_runtime"] is True and cold_all_hybrid, process_names=warm["observed_process_names"], cold_hybrid_verified=cold_all_hybrid),
        check("cold-start", workload_evidence["cold_start_p95_ms"] <= limits["cold_start_p95_ms_max"] and cold_all_hybrid, actual_p95_ms=workload_evidence["cold_start_p95_ms"], maximum_p95_ms=limits["cold_start_p95_ms_max"], hybrid_samples_passed=cold_all_hybrid),
        check("idle-resources", warm["idle_rss_bytes"] / mib <= limits["idle_process_tree_rss_mib_max"] and warm["idle_cpu_percent"] <= limits["idle_cpu_percent_max"], rss_mib=warm["idle_rss_bytes"] / mib, rss_maximum_mib=limits["idle_process_tree_rss_mib_max"], cpu_percent=warm["idle_cpu_percent"], cpu_maximum_percent=limits["idle_cpu_percent_max"]),
        check("working-resources", warm["working_peak_rss_bytes"] / mib <= limits["working_process_tree_rss_mib_max"], actual_peak_rss_mib=warm["working_peak_rss_bytes"] / mib, maximum_peak_rss_mib=limits["working_process_tree_rss_mib_max"]),
        check("embedding-throughput", warm["query_p95_ms"] <= limits["warm_query_p95_ms_max"] and warm["document_ms_per_item"] <= limits["document_embedding_ms_per_item_max"], query_p95_ms=warm["query_p95_ms"], query_maximum_ms=limits["warm_query_p95_ms_max"], document_ms_per_item=warm["document_ms_per_item"], document_maximum_ms_per_item=limits["document_embedding_ms_per_item_max"]),
        check("production-scale-storage", performance["derived_storage_over_raw_plus_vectors_ratio"] <= limits["derived_storage_over_raw_plus_vectors_ratio_max"], scale=performance["scale"], dimensions=performance["dimensions"], storage_mib=performance["storage_mib_at_scale"], derived_ratio=performance["derived_storage_over_raw_plus_vectors_ratio"], maximum_derived_ratio=limits["derived_storage_over_raw_plus_vectors_ratio_max"]),
    ]
    report = {
        "schema": REPORT_SCHEMA,
        "candidate": candidate,
        "release_binary_version": candidate,
        "release_binary_sha256": binary_digest,
        "measured_at": datetime.now(timezone.utc).isoformat(),
        "environment": resource_environment.machine_identity(),
        "thresholds_sha256": sha256(thresholds_path),
        "production_storage_report_sha256": sha256(performance_path),
        "evidence": {
            "package_manifest": {"path": str(package_evidence_path), "sha256": sha256(package_evidence_path)},
            "process_samples": {"path": str(process_evidence_path), "sha256": sha256(process_evidence_path)},
            "workload_results": {"path": str(workload_evidence_path), "sha256": sha256(workload_evidence_path)},
        },
        "checks": checks,
        "passed": all(item["passed"] for item in checks),
    }
    write_json(args.output.resolve(), report)
    print(json.dumps(report, ensure_ascii=False, indent=2))
    if not report["passed"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
