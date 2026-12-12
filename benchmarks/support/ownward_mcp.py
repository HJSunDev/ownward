from __future__ import annotations

from dataclasses import dataclass
import http.client
import json
import os
from pathlib import Path
import queue
import secrets
import shutil
import signal
import socket
import subprocess
import tempfile
import threading
import time
from typing import Any, Mapping
from urllib.parse import urlsplit


class MCPError(RuntimeError):
    pass


ISOLATED_ACCOUNT_ENV_VAR = "OWNWARD_ISOLATED_ACCOUNT_ROOT"
_ISOLATED_ACCOUNT_KEYS = (
    "USERPROFILE",
    "HOME",
    "APPDATA",
    "LOCALAPPDATA",
    "XDG_CONFIG_HOME",
    "OWNWARD_CONFIG_DIR",
    "TMP",
    "TEMP",
)


def _isolated_process_settings(base: Mapping[str, str]) -> dict[str, str]:
    # The harness owns organization work. Host settings must not start a second executor.
    return {key: value for key, value in base.items()
            if key.upper() != "OWNWARD_DATA_DIR" and not key.upper().startswith("OWNWARD_ORGANIZATION_")}


def isolated_account_environment(base_environment: Mapping[str, str], account_root: Path) -> dict[str, str]:
    resolved_root = account_root.resolve()
    resolved_root.mkdir(parents=True, exist_ok=True)
    env = _isolated_process_settings(base_environment)
    for key in _ISOLATED_ACCOUNT_KEYS:
        subdir = resolved_root / key
        subdir.mkdir(parents=True, exist_ok=True)
        env[key] = str(subdir)
    env[ISOLATED_ACCOUNT_ENV_VAR] = str(resolved_root)
    return env


def _isolated_account_roots(environment: Mapping[str, str]) -> list[Path]:
    roots: list[Path] = []
    for key in _ISOLATED_ACCOUNT_KEYS:
        raw = str(environment.get(key, "")).strip()
        if raw:
            roots.append(Path(raw))
    return roots


def _has_explicit_isolated_account_root(environment: Mapping[str, str]) -> bool:
    raw = str(environment.get(ISOLATED_ACCOUNT_ENV_VAR, "")).strip()
    if not raw:
        return False
    try:
        isolated_root = Path(raw).resolve()
    except OSError:
        return False
    roots = _isolated_account_roots(environment)
    return len(roots) == len(_ISOLATED_ACCOUNT_KEYS) and all(
        candidate.resolve().is_relative_to(isolated_root) for candidate in roots
    )


def _control_json_request(
    host: str,
    port: int,
    method: str,
    path: str,
    bearer_token: str,
    timeout_seconds: float,
    *,
    body: dict[str, Any] | None = None,
) -> tuple[int, dict[str, Any] | None]:
    headers = {"Accept": "application/json"}
    if bearer_token:
        headers["Authorization"] = "Bearer " + bearer_token
    payload: bytes | None = None
    if body is not None:
        payload = json.dumps(body, separators=(",", ":")).encode("utf-8")
        headers["Content-Type"] = "application/json"
    conn = http.client.HTTPConnection(host, port, timeout=timeout_seconds)
    try:
        conn.request(method, path, body=payload, headers=headers)
        resp = conn.getresponse()
        raw = resp.read()
        if resp.status < 200 or resp.status >= 300:
            return resp.status, None
        decoded = json.loads(raw.decode("utf-8")) if raw else {}
        return resp.status, decoded if isinstance(decoded, dict) else None
    finally:
        conn.close()


def _loopback_endpoint(endpoint: str):
    parsed = urlsplit(endpoint)
    try:
        valid = (parsed.scheme == "http" and parsed.hostname in {"127.0.0.1", "localhost"}
                 and parsed.username is None and parsed.password is None and bool(parsed.port)
                 and not parsed.fragment)
    except ValueError:
        valid = False
    if not valid:
        raise MCPError("Ownward MCP endpoint must be an explicit loopback HTTP endpoint")
    return parsed


def _fetch_operation_generation(
    endpoint: str,
    bearer_token: str,
    timeout_seconds: float,
) -> int:
    parsed = _loopback_endpoint(endpoint)
    gen_status, gen_body = _control_json_request(
        parsed.hostname,
        parsed.port,
        "GET",
        "/__ownward/control/generation",
        bearer_token,
        timeout_seconds,
    )
    if gen_status == 200 and gen_body is not None:
        return int(gen_body.get("generation", 0) or 0)
    return 0


def product_instructions(client: Any) -> str:
    """Read the connected product's rules, without a test-owned policy copy."""
    instructions = getattr(client, "instructions", "")
    if instructions is None or instructions == "":
        result = client.call_tool("ownward_rules", {})
        instructions = result.get("rules") if isinstance(result, dict) else None
    if not isinstance(instructions, str) or not instructions.strip():
        raise MCPError("Ownward did not provide valid collaboration rules")
    return instructions


_ASSET_MUTATION_TOOLS = frozenset({"ownward_create", "ownward_create_batch", "ownward_update", "ownward_curate", "ownward_purge"})


class StreamableHTTPClient:
    def __init__(
        self,
        endpoint: str,
        timeout_seconds: float,
        bearer_token: str = "",
        operation_generation: int = 0,
    ) -> None:
        self.endpoint = endpoint
        self.timeout_seconds = timeout_seconds
        self.bearer_token = bearer_token
        self.operation_generation = operation_generation
        parsed = _loopback_endpoint(endpoint)
        self._host = parsed.hostname
        self._port = parsed.port
        self._path = parsed.path or "/"
        if parsed.query:
            self._path += "?" + parsed.query
        self._connection: http.client.HTTPConnection | None = None
        self._connection_lock = threading.Lock()
        self._session_id = ""
        self._next_id = 1
        initialized = self._request(
            "initialize",
            {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "ownward-acceptance-suite", "version": "1"},
            },
        )
        if not isinstance(initialized, dict) or not isinstance(initialized.get("serverInfo"), dict):
            raise MCPError("Ownward MCP initialization returned invalid metadata")
        self.instructions = initialized.get("instructions", "")
        self._notification("notifications/initialized", {})

    def _headers(self, extra_headers: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        }
        if self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        if self.bearer_token:
            headers["Authorization"] = "Bearer " + self.bearer_token
        if extra_headers:
            headers.update(extra_headers)
        return headers

    def _post(
        self,
        payload: dict[str, Any],
        *,
        expect_result: bool,
        extra_headers: Mapping[str, str] | None = None,
    ) -> dict[str, Any] | None:
        encoded = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        with self._connection_lock:
            connection = self._connection
            if connection is None:
                connection = http.client.HTTPConnection(self._host, self._port, timeout=self.timeout_seconds)
                connection.connect()
                assert connection.sock is not None
                connection.sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
                self._connection = connection
            connection.timeout = self.timeout_seconds
            if connection.sock is not None:
                connection.sock.settimeout(self.timeout_seconds)
            try:
                connection.request("POST", self._path, body=encoded, headers=self._headers(extra_headers))
                response = connection.getresponse()
                content = response.read()
            except (OSError, http.client.HTTPException) as error:
                connection.close()
                self._connection = None
                raise MCPError(f"Ownward MCP transport failed: {error}") from error
            session = response.getheader("Mcp-Session-Id", "").strip()
            if session:
                self._session_id = session
            if response.status < 200 or response.status >= 300:
                raise MCPError(f"Ownward MCP HTTP status {response.status}: {content[:4096]!r}")
            if response.will_close:
                connection.close()
                self._connection = None
        if not expect_result:
            return None
        if not content:
            raise MCPError("Ownward MCP returned an empty response")
        try:
            decoded = json.loads(content)
        except json.JSONDecodeError as error:
            raise MCPError("Ownward MCP returned invalid JSON") from error
        if not isinstance(decoded, dict):
            raise MCPError("Ownward MCP response is not an object")
        if decoded.get("error") is not None:
            raise MCPError(f"Ownward MCP error: {decoded['error']}")
        result = decoded.get("result")
        if not isinstance(result, dict):
            raise MCPError("Ownward MCP response has no result")
        return result

    def _request(
        self,
        method: str,
        params: dict[str, Any],
        *,
        extra_headers: Mapping[str, str] | None = None,
    ) -> dict[str, Any]:
        message_id = self._next_id
        self._next_id += 1
        result = self._post(
            {"jsonrpc": "2.0", "id": message_id, "method": method, "params": params},
            expect_result=True,
            extra_headers=extra_headers,
        )
        assert result is not None
        return result

    def _notification(self, method: str, params: dict[str, Any]) -> None:
        self._post({"jsonrpc": "2.0", "method": method, "params": params}, expect_result=False)

    def call_tool(self, name: str, arguments: dict[str, Any]) -> Any:
        extra: dict[str, str] | None = None
        if name in _ASSET_MUTATION_TOOLS and self.operation_generation > 0 and not (name == "ownward_purge" and arguments.get("action") == "status"):
            extra = {
                "X-Ownward-Operation": arguments.get("client_operation_id") or secrets.token_hex(24),
                "X-Ownward-Generation": str(self.operation_generation),
            }
        result = self._request("tools/call", {"name": name, "arguments": arguments}, extra_headers=extra)
        if result.get("isError") is True:
            raise MCPError(f"Ownward tool {name} failed: {result}")
        structured = result.get("structuredContent")
        if structured is None:
            structured = result.get("structured_content")
        if structured is not None:
            return structured
        for item in result.get("content", []):
            if not isinstance(item, dict) or item.get("type") != "text":
                continue
            try:
                return json.loads(str(item.get("text", "")))
            except json.JSONDecodeError:
                continue
        raise MCPError(f"Ownward tool {name} returned no structured result")

    def close(self) -> None:
        with self._connection_lock:
            connection = self._connection
            try:
                if self._session_id:
                    if connection is None:
                        connection = http.client.HTTPConnection(self._host, self._port, timeout=min(self.timeout_seconds, 5))
                    connection.request("DELETE", self._path, headers=self._headers())
                    response = connection.getresponse()
                    response.read()
            except (OSError, http.client.HTTPException):
                pass
            finally:
                if connection is not None:
                    connection.close()
                self._connection = None
                self._session_id = ""


@dataclass(frozen=True)
class RuntimeBinding:
    endpoint: str
    bearer_token: str
    binary: str
    data_directory: str
    semantic_endpoint: str


class OwnwardRuntime:
    def __init__(
        self,
        binary: Path,
        data_directory: Path,
        environment: dict[str, str],
        *,
        startup_seconds: float = 45,
        operation_seconds: float = 45,
    ) -> None:
        self.binary = binary.resolve()
        self.data_directory = data_directory.resolve()
        self.environment = dict(environment)
        self.startup_seconds = startup_seconds
        self.operation_seconds = operation_seconds
        self.process: subprocess.Popen[str] | None = None
        self.client: StreamableHTTPClient | None = None
        self.semantic_client: StreamableHTTPClient | None = None
        self.semantic_leases: dict[str, str] = {}
        self.binding: RuntimeBinding | None = None
        self._stderr: list[str] = []
        self._stderr_thread: threading.Thread | None = None
        self._bearer_token = secrets.token_urlsafe(32)
        self._owned_account_root: Path | None = None
        self._runtime_environment: dict[str, str] | None = None

    @property
    def runtime_environment(self) -> dict[str, str]:
        return dict(self._runtime_environment if self._runtime_environment is not None else self.environment)

    def _prepare_runtime_environment(self) -> dict[str, str]:
        if _has_explicit_isolated_account_root(self.environment):
            self._runtime_environment = _isolated_process_settings(self.environment)
            return self._runtime_environment
        self.data_directory.parent.mkdir(parents=True, exist_ok=True)
        self._owned_account_root = Path(
            tempfile.mkdtemp(prefix=".ownward-runtime-account-", dir=str(self.data_directory.parent))
        )
        self._runtime_environment = isolated_account_environment(self.environment, self._owned_account_root)
        return self._runtime_environment

    def __enter__(self) -> OwnwardRuntime:
        flags = (
            getattr(subprocess, "CREATE_NO_WINDOW", 0) | subprocess.CREATE_NEW_PROCESS_GROUP
            if os.name == "nt" else 0
        )
        try:
            effective_env = self._prepare_runtime_environment()
            self.process = subprocess.Popen(
                [
                    str(self.binary),
                    "mcp-http",
                    "--data-dir",
                    str(self.data_directory),
                    "--listen",
                    "127.0.0.1:0",
                    "--token",
                    self._bearer_token,
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                encoding="utf-8",
                env=effective_env,
                creationflags=flags,
                start_new_session=os.name != "nt",
            )
        except BaseException:
            self.close()
            raise
        assert self.process.stdout is not None and self.process.stderr is not None
        messages: queue.Queue[str | None] = queue.Queue()

        def read_stdout() -> None:
            assert self.process is not None and self.process.stdout is not None
            try:
                for line in self.process.stdout:
                    messages.put(line)
            finally:
                messages.put(None)

        def read_stderr() -> None:
            assert self.process is not None and self.process.stderr is not None
            for line in self.process.stderr:
                self._stderr.append(line)
                if len(self._stderr) > 200:
                    del self._stderr[:-200]

        threading.Thread(target=read_stdout, daemon=True).start()
        self._stderr_thread = threading.Thread(target=read_stderr, daemon=True)
        self._stderr_thread.start()
        deadline = time.monotonic() + self.startup_seconds
        output = ""
        endpoint = ""
        semantic_endpoint = ""
        try:
            while time.monotonic() < deadline:
                if self.process.poll() is not None:
                    raise MCPError(f"Ownward MCP exited during startup: {''.join(self._stderr)[-2000:]}")
                try:
                    line = messages.get(timeout=min(0.25, max(0.01, deadline - time.monotonic())))
                except queue.Empty:
                    continue
                if line is None:
                    break
                output += line
                try:
                    metadata = json.loads(output)
                except json.JSONDecodeError:
                    continue
                if isinstance(metadata, dict):
                    endpoint = str(metadata.get("endpoint", "")).strip()
                    semantic_endpoint = str(metadata.get("semantic_endpoint", "")).strip()
                break
            if not endpoint.startswith("http://127.0.0.1:"):
                raise MCPError("Ownward MCP did not publish a loopback endpoint")
            parsed = _loopback_endpoint(endpoint)
            if parsed.path != "/mcp" or parsed.query or semantic_endpoint != endpoint + "/semantic":
                raise MCPError("Ownward did not publish matching product and semantic routes")
            operation_generation = _fetch_operation_generation(
                endpoint,
                self._bearer_token,
                self.startup_seconds,
            )
            self.client = StreamableHTTPClient(
                endpoint,
                self.operation_seconds,
                self._bearer_token,
                operation_generation=operation_generation,
            )
            self.semantic_client = StreamableHTTPClient(
                semantic_endpoint, self.operation_seconds, self._bearer_token, operation_generation=operation_generation
            )
        except BaseException:
            self.close()
            raise
        self.binding = RuntimeBinding(endpoint, self._bearer_token, str(self.binary), str(self.data_directory), semantic_endpoint)
        return self

    def close(self) -> None:
        if self.semantic_client is not None:
            for asset, token in self.semantic_leases.items():
                try:
                    self.semantic_client.call_tool("ownward_semantic_jobs", {
                        "action": "release", "asset_id": asset, "lease": token,
                    })
                except (MCPError, OSError):
                    # The isolated process is stopped below. A lost grant also expires in storage.
                    pass
            self.semantic_leases.clear()
            self.semantic_client.close()
            self.semantic_client = None
        if self.client is not None:
            self.client.close()
            self.client = None
        process = self.process
        self.process = None
        try:
            if process is not None:
                if process.poll() is None and self.binding is not None:
                    # Stop the private service through its control route so the model
                    # child releases its mapped files before the fixture is removed.
                    try:
                        subprocess.run(
                            [str(self.binary), "stop", "--data-dir", str(self.data_directory)],
                            env=self.runtime_environment, timeout=15, check=False,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
                        )
                    except (OSError, subprocess.TimeoutExpired):
                        pass
                if process.poll() is None:
                    if os.name == "nt":
                        subprocess.run(
                            ["taskkill", "/PID", str(process.pid), "/T", "/F"],
                            check=False,
                            stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL,
                        )
                        if process.poll() is None:
                            process.kill()
                    else:
                        try:
                            os.killpg(process.pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                    try:
                        process.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait(timeout=10)
                for stream in (process.stdout, process.stderr):
                    if stream is not None:
                        stream.close()
                if self._stderr_thread is not None:
                    self._stderr_thread.join(timeout=1)
                    self._stderr_thread = None
        finally:
            owned_root = self._owned_account_root
            self._owned_account_root = None
            if owned_root is not None:
                shutil.rmtree(owned_root, ignore_errors=True)

    def __exit__(self, _type: object, _value: object, _traceback: object) -> None:
        self.close()
