"""Read immutable audit inputs without pinning the working runner to old code.

This module only reads text; it never imports or executes historical code.
Live execution still validates its own artifacts and protocol.
"""
from functools import lru_cache
import hashlib
import json
from pathlib import Path
import subprocess


def verify_files(repository: Path, items: list[dict]) -> None:
    for item in items:
        source = read_text(repository, item["path"], item["sha256"])
        if "identity" in item and json.loads(source).get("identity") != item["identity"]:
            raise ValueError(f"Frozen input identity mismatch: {item['path']}")


def _matches(data: bytes, digest: str) -> bool:
    lf = data.replace(b"\r\n", b"\n")
    return digest in (
        hashlib.sha256(data).hexdigest(),
        hashlib.sha256(lf).hexdigest(),
        hashlib.sha256(lf.replace(b"\n", b"\r\n")).hexdigest(),
    )


_RUN_PREFIX = ".tmp/kernel-v2-major-iteration/"
_ARCHIVE = Path("benchmarks/acceptance/suite/fixtures/kernel_iteration_v2/receipts")


def input_path(repository: Path, relative: str, digest: str) -> Path:
    """Resolve frozen V2 run receipts inside the fixture, before touching any run directory."""
    root = repository.resolve()
    name = Path(relative)
    if not relative or name.is_absolute() or ".." in name.parts:
        raise ValueError("Invalid frozen input reference")
    if tuple(part.casefold() for part in name.parts[:2]) == (".tmp", "kernel-v2-major-iteration"):
        archive = (root / _ARCHIVE).resolve()
        index = (archive / "sources.json").resolve()
        if not archive.is_relative_to(root) or index.parent != archive:
            raise ValueError("Invalid frozen receipt archive")
        sources = json.loads(index.read_text(encoding="utf-8"))
        if relative not in sources or sources[relative] != digest:
            raise ValueError(f"Unregistered frozen receipt or digest mismatch: {relative}")
        root = archive
        name = Path(*name.parts[2:])
    path = (root / name).resolve()
    if not path.is_relative_to(root):
        raise ValueError("Invalid frozen input reference")
    return path


def read_text(repository: Path, relative: str, digest: str) -> str:
    if len(digest) != 64:
        raise ValueError("Invalid frozen input digest")
    path = input_path(repository, relative, digest)
    if relative.startswith(_RUN_PREFIX) and path.is_relative_to(repository.resolve() / _ARCHIVE):
        data = path.read_bytes()
        if hashlib.sha256(data).hexdigest() != digest:
            raise ValueError(f"Frozen receipt digest mismatch: {relative}")
        return data.decode("utf-8")
    if path.is_file():
        data = path.read_bytes()
        if _matches(data, digest):
            return data.decode("utf-8")
    return _historical_text(str(repository.resolve()), relative, digest)


@lru_cache(maxsize=128)
def _historical_text(repository: str, relative: str, digest: str) -> str:
    revisions = subprocess.run(
        ["git", "log", "--format=%H", "--", relative], cwd=repository,
        capture_output=True, text=True, check=True, timeout=30,
    ).stdout.splitlines()
    for revision in revisions:
        result = subprocess.run(
            ["git", "show", f"{revision}:{relative}"], cwd=repository,
            capture_output=True, timeout=30,
        )
        if result.returncode == 0 and _matches(result.stdout, digest):
            return result.stdout.decode("utf-8")
    raise ValueError(f"Frozen input unavailable or digest mismatch: {relative} ({digest})")
