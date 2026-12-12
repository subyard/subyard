"""Small adapter for Orca's authenticated local runtime RPC.

The token is read afresh for each connection and never included in diagnostics.
A lost write response requires catalog recovery.
"""

import json
import os
from pathlib import Path
import socket
import stat
import time
import uuid


TERMINAL_LIVENESS_UNAVAILABLE = "terminal_liveness_unavailable"
SAFE_ERROR_CODES = ("forbidden", "invalid_argument", "method_not_found", "runtime_error",
                    TERMINAL_LIVENESS_UNAVAILABLE)


class RpcError(Exception):
    """unknown: a write may have applied. rejected: the request was sent and Orca answered it
    with a definitive refusal (an ok:false frame). Any other error happened before sending, or
    concerns a read, and says nothing about the request's effect."""
    def __init__(self, message, unknown=False, timed_out=False, rejected=False, retryable=False):
        super().__init__(message)
        self.unknown = unknown
        self.timed_out = timed_out
        self.rejected = rejected
        self.retryable = retryable


def _rejection(method, error):
    code = error.get("code")
    uncoded = code in (None, "")
    # Only emit fixed protocol strings. Orca reports liveness under its generic runtime_error code.
    liveness = code == TERMINAL_LIVENESS_UNAVAILABLE or (
        (uncoded or code == "runtime_error") and error.get("message") == TERMINAL_LIVENESS_UNAVAILABLE)
    details = [code] if code in SAFE_ERROR_CODES else []
    if liveness and code != TERMINAL_LIVENESS_UNAVAILABLE:
        details.append(TERMINAL_LIVENESS_UNAVAILABLE)
    message = "Orca runtime rejected " + method
    if details:
        message += " (" + ": ".join(details) + ")"
    return RpcError(message, rejected=True, retryable=liveness or uncoded)


class RuntimeRPC:
    def __init__(self, metadata_path, timeout=5.0, deadline=None):
        self.metadata_path = Path(metadata_path)
        self.timeout = timeout
        self.deadline = deadline
        self.runtime_id = None

    def call(self, method, params=None, before_send=None, on_runtime_mismatch=None):
        """Send a request, retrying transient refusals of fresh terminal liveness reads.

        before_send(runtime_id) runs on the connected socket before the request is sent.
        on_runtime_mismatch(runtime_id) runs when the answer of a sent request names another
        runtime, before the call fails, so a caller can record where a write may have applied.
        """
        started = time.monotonic()
        deadline = min(started + self.timeout, self.deadline or float("inf"))
        fresh_terminal_list = (method == "terminal.list" and isinstance(params, dict)
                               and params.get("requireFreshPtyLiveness") is True)
        expected_runtime = None
        for attempt in range(8):
            try:
                return self._call(method, params, before_send, on_runtime_mismatch, started, deadline, expected_runtime)
            except RpcError as error:
                if (not fresh_terminal_list or not error.rejected or not error.retryable
                        or attempt == 7 or time.monotonic() + 0.25 >= deadline):
                    raise
                expected_runtime = self.runtime_id
                time.sleep(0.25)
                if time.monotonic() >= deadline:
                    raise

    def _call(self, method, params, before_send, on_runtime_mismatch, started, deadline, expected_runtime):
        write = method not in ("repo.list", "terminal.list", "projectGroup.list", "folderWorkspace.list",
                               "settings.get", "session.tabs.listAll")
        sent = False
        try:
            fd = os.open(self.metadata_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(fd, "rb") as source:
                if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
                    raise ValueError()
                raw = source.read(65537)
            if len(raw) > 65536:
                raise ValueError()
            metadata = json.loads(raw)
            transports = metadata.get("transports", [metadata.get("transport")])
            endpoint = next(t["endpoint"] for t in transports
                            if isinstance(t, dict) and t.get("kind") == "unix")
            token = metadata["authToken"]
            runtime_id = metadata["runtimeId"]
            if not all(isinstance(value, str) and value for value in (endpoint, token, runtime_id)):
                raise ValueError()
        except (OSError, ValueError, TypeError, KeyError, StopIteration, AttributeError, RecursionError):
            raise RpcError("Orca runtime metadata is unavailable or invalid") from None
        self.runtime_id = runtime_id
        if expected_runtime is not None and runtime_id != expected_runtime:
            raise RpcError("Orca cleanup runtime changed; retry sync")
        request_id = str(uuid.uuid4())
        request = {"id": request_id, "authToken": token, "method": method}
        if params is not None:
            request["params"] = params
        budget_limited = self.deadline is not None and deadline == self.deadline
        try:
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise RpcError("Orca registration time budget exhausted")
                connection.settimeout(remaining)
                connection.connect(endpoint)
                if before_send is not None:
                    try:
                        before_send(runtime_id)
                    except RpcError as error:
                        # A nested call's answer is not this request's: nothing was sent, so it
                        # was not rejected. A deliberate unknown (an earlier send may still apply)
                        # is the caller's statement and is kept.
                        error.rejected = False
                        raise
                    # Pre-send identity checks consume the same budget; never send late.
                    if deadline - time.monotonic() <= 0:
                        raise RpcError("Orca registration time budget exhausted" if budget_limited
                                       else f"Orca runtime request timed out: {method}", timed_out=True)
                # sendall may write part or all of the frame before raising.
                sent = True
                connection.sendall(json.dumps(request).encode("utf-8") + b"\n")
                buffer = b""
                while True:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise TimeoutError()
                    connection.settimeout(remaining)
                    chunk = connection.recv(65536)
                    if not chunk:
                        raise RpcError("Orca runtime disconnected before responding", unknown=write)
                    buffer += chunk
                    if len(buffer) > 8 * 1024 * 1024:
                        raise RpcError("Orca runtime response exceeds size limit", unknown=write)
                    while b"\n" in buffer:
                        line, buffer = buffer.split(b"\n", 1)
                        if not line.strip():
                            continue
                        try:
                            frame = json.loads(line)
                        except (ValueError, RecursionError):
                            raise RpcError("Orca runtime returned invalid JSON", unknown=write) from None
                        if frame == {"_keepalive": True}:
                            continue
                        if not isinstance(frame, dict) or frame.get("id") != request_id:
                            raise RpcError("Orca runtime response id mismatch", unknown=write)
                        meta = frame.get("_meta")
                        if not isinstance(meta, dict) or meta.get("runtimeId") != runtime_id:
                            answered = meta.get("runtimeId") if isinstance(meta, dict) else None
                            if on_runtime_mismatch is not None and isinstance(answered, str) and answered:
                                on_runtime_mismatch(answered)
                            raise RpcError("Orca runtime response runtime mismatch", unknown=write)
                        if frame.get("ok") is False and isinstance(frame.get("error"), dict):
                            raise _rejection(method, frame["error"])
                        if frame.get("ok") is not True or not isinstance(frame.get("result"), dict):
                            raise RpcError("Orca runtime returned invalid envelope", unknown=write)
                        return frame["result"]
        except (TimeoutError, socket.timeout):
            message = ("Orca registration time budget exhausted" if budget_limited else
                       f"Orca runtime request timed out: {method} ({time.monotonic() - started:.1f}s)")
            raise RpcError(message,
                           unknown=write and sent, timed_out=True) from None
        except OSError:
            raise RpcError("Orca runtime connection failed", unknown=write and sent) from None
