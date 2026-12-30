#!/usr/bin/env python3
"""Exercise an installed Orca desktop through its loopback DevTools endpoint."""

from __future__ import annotations

import argparse
import http.client
import json
import os
import re
import stat
import sys
import time
import urllib.request
from pathlib import Path
from typing import Any

MAX_PROTECTED_FILE_BYTES = 1024 * 1024
DEVTOOLS_PATTERN = re.compile(r"DevTools listening on ws://127\.0\.0\.1:(\d+)/")


class StageFailure(Exception):
    def __init__(self, stage: str, summary: str = "") -> None:
        super().__init__(stage)
        self.stage = stage
        self.summary = summary


def describe_error(error: Exception, secrets: tuple[str, ...] = ()) -> str:
    # websocket-client appends HTTP headers and bodies after this delimiter.
    # Neither those nor renderer/CDP payloads belong in public diagnostics.
    message = str(error).split(" -+-+- ", 1)[0]
    for secret in secrets:
        if secret:
            message = message.replace(secret, "<redacted>")
    return f"exception={type(error).__name__} message={json.dumps(message[:500])}"


class CDP:
    def __init__(self, url: str, deadline: float) -> None:
        import websocket

        self.deadline = deadline
        self.next_id = 1
        self.awaited = "WebSocket-handshake"
        self.last_discarded = ""
        self.inspector_event = ""
        self.timeout_exception = websocket.WebSocketTimeoutException
        self.socket = websocket.create_connection(url, timeout=self._remaining(), suppress_origin=True)

    @property
    def context(self) -> str:
        fields = [f"awaited={self.awaited}"]
        if self.last_discarded:
            fields.append(f"last_discarded={self.last_discarded}")
        if self.inspector_event:
            fields.append(f"inspector_event={self.inspector_event}")
        return " ".join(fields)

    def _remaining(self) -> float:
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("DevTools deadline expired")
        return remaining

    def call(self, method: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
        request_id = self.next_id
        self.next_id += 1
        payload: dict[str, Any] = {"id": request_id, "method": method}
        if params is not None:
            payload["params"] = params
        self.awaited = f"{method}-response"
        self.socket.settimeout(self._remaining())
        self.socket.send(json.dumps(payload, separators=(",", ":")))
        while True:
            self.socket.settimeout(self._remaining())
            try:
                frame = self.socket.recv()
            except self.timeout_exception as error:
                raise TimeoutError(f"{type(error).__name__}: {error}") from error
            if not frame:
                raise ConnectionError("DevTools WebSocket closed before command response")
            response = json.loads(frame)
            if response.get("id") != request_id:
                # Only protocol method names are safe; event params can contain secrets.
                event = response.get("method")
                if isinstance(event, str) and re.fullmatch(r"[A-Za-z][A-Za-z0-9]*\.[A-Za-z][A-Za-z0-9]*", event):
                    self.last_discarded = event
                    if event in ("Inspector.targetCrashed", "Inspector.detached"):
                        self.inspector_event = event
                else:
                    self.last_discarded = "command-response" if "id" in response else "unknown"
                continue
            if "error" in response:
                # Error messages can contain evaluated values; keep only the code.
                code = response["error"].get("code")
                code = code if isinstance(code, int) else "invalid"
                raise StageFailure("devtools-command", f"method={method} code={code}")
            result = response.get("result")
            if not isinstance(result, dict):
                raise StageFailure("devtools-response", f"method={method} expected=result-object")
            return result

    def close(self) -> None:
        self.socket.close()


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--log", required=True, type=Path)
    parser.add_argument("--pairing-file", required=True, type=Path)
    parser.add_argument("--expected-repo-label", required=True)
    parser.add_argument("--expected-repo-path", required=True)
    parser.add_argument("--timeout", type=float, default=45.0)
    return parser.parse_args()


def read_protected(path: Path, limit: int) -> str:
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or stat.S_ISLNK(info.st_mode):
        raise StageFailure("protected-input")
    if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600:
        raise StageFailure("protected-input")
    if info.st_size <= 0 or info.st_size > limit:
        raise StageFailure("protected-input")
    return path.read_text(encoding="utf-8")


def discover_page(log_path: Path, deadline: float) -> str:
    port: int | None = None
    state = "awaited=DevTools-listening-announcement"
    while time.monotonic() < deadline:
        try:
            text = read_protected(log_path, MAX_PROTECTED_FILE_BYTES)
        except (FileNotFoundError, StageFailure) as error:
            state = f"awaited=protected-desktop-log {describe_error(error)}"
            time.sleep(0.1)
            continue
        match = DEVTOOLS_PATTERN.search(text)
        if match:
            port = int(match.group(1))
            break
        state = "awaited=DevTools-listening-announcement"
        time.sleep(0.1)
    if port is None:
        raise StageFailure("devtools-discovery", state)

    endpoint = f"http://127.0.0.1:{port}/json/list"
    state = "awaited=page-target-with-loopback-WebSocket"
    while True:
        remaining = max(0.0, deadline - time.monotonic())
        if remaining == 0:
            break
        try:
            with urllib.request.urlopen(endpoint, timeout=min(2, remaining)) as response:
                targets = json.load(response)
            if not isinstance(targets, list) or not all(isinstance(target, dict) for target in targets):
                raise ValueError("DevTools target list must be an array of objects")
            state = "awaited=page-target-with-loopback-WebSocket"
            for target in targets:
                url = target.get("webSocketDebuggerUrl")
                if target.get("type") == "page" and isinstance(url, str):
                    if re.fullmatch(rf"ws://127\.0\.0\.1:{port}/devtools/page/[A-Za-z0-9-]+", url):
                        return url
        except (OSError, ValueError, TypeError, http.client.HTTPException) as error:
            state = f"awaited=target-list-response {describe_error(error)}"
        time.sleep(0.1)
    raise StageFailure("page-discovery", f"endpoint={endpoint} {state}")


def wait_for_api(cdp: CDP, deadline: float, require_reloaded: bool = False) -> str:
    state = "awaited=globalThis.api-object"
    while time.monotonic() < deadline:
        try:
            result = cdp.call(
                "Runtime.evaluate",
                {
                    "expression": "globalThis",
                    "returnByValue": False,
                },
            )
            remote = result.get("result", {})
            object_id = remote.get("objectId")
            if not isinstance(object_id, str):
                state = "awaited=globalThis-objectId"
                time.sleep(0.1)
                continue
            ready = cdp.call(
                "Runtime.callFunctionOn",
                {
                    "objectId": object_id,
                    "functionDeclaration": (
                        "function(){return typeof this.api === 'object' && "
                        "this.__subyardDesktopBeforeReload !== true}"
                        if require_reloaded else
                        "function(){return typeof this.api === 'object'}"
                    ),
                    "returnByValue": True,
                },
            )
            if ready.get("result", {}).get("value") is True:
                return object_id
            state = "awaited=globalThis.api-object"
            if require_reloaded:
                state += "-in-new-renderer"
        except StageFailure as error:
            state = f"awaited=globalThis.api-object last={error.stage} {error.summary}"
        except TimeoutError as error:
            raise StageFailure("renderer-ready", f"{state} {describe_error(error)}") from error
        time.sleep(0.1)
    raise StageFailure("renderer-ready", state)


def call_function(
    cdp: CDP,
    object_id: str,
    declaration: str,
    arguments: list[Any],
) -> Any:
    result = cdp.call(
        "Runtime.callFunctionOn",
        {
            "objectId": object_id,
            "functionDeclaration": declaration,
            "arguments": [{"value": value} for value in arguments],
            "awaitPromise": True,
            "returnByValue": True,
        },
    )
    if "exceptionDetails" in result:
        raise StageFailure("renderer-call")
    return result.get("result", {}).get("value")


def pair_and_verify(
    cdp: CDP,
    object_id: str,
    pairing_code: str,
    expected_repo_path: str,
) -> None:
    value = call_function(
        cdp,
        object_id,
        """async function(pairingCode, expectedRepoPath) {
          await this.api.onboarding.update({
            flowVersion: 4,
            closedAt: 1,
            outcome: 'completed',
            lastCompletedStep: 5
          });
          const added = await this.api.runtimeEnvironments.addFromPairingCode({
            name: 'subyard-vm',
            pairingCode
          });
          const environmentId = added?.environment?.id;
          const status = environmentId
            ? await this.api.runtimeEnvironments.getStatus({selector: environmentId, timeoutMs: 10000})
            : null;
          const repos = environmentId
            ? await this.api.runtimeEnvironments.call({
                selector: environmentId,
                method: 'repo.list',
                timeoutMs: 10000
              })
            : null;
          const repoRows = Array.isArray(repos?.result?.repos) ? repos.result.repos : [];
          if (environmentId) {
            await this.api.settings.setActiveRuntimeEnvironmentPreference({environmentId});
          }
          const settings = await this.api.settings.get();
          return {
            added: typeof environmentId === 'string' && environmentId.length > 0,
            statusOk: status?.ok === true,
            reposOk: repos?.ok === true,
            repoPresent: repoRows.filter((repo) => repo?.path === expectedRepoPath).length === 1,
            activePersisted: settings?.activeRuntimeEnvironmentId === environmentId
          };
        }""",
        [pairing_code, expected_repo_path],
    )
    keys = ("added", "statusOk", "reposOk", "repoPresent", "activePersisted")
    if not isinstance(value, dict) or not all(value.get(key) is True for key in keys):
        summary = " ".join(f"{key}={isinstance(value, dict) and value.get(key) is True}" for key in keys)
        raise StageFailure("pairing", summary)


def reload_and_verify_sidebar(
    cdp: CDP,
    previous_object_id: str,
    expected_repo_label: str,
    deadline: float,
) -> str:
    # Remote object handles can change without a navigation. Mark the old
    # global object so only a newly loaded renderer can satisfy the assertion.
    call_function(cdp, previous_object_id,
                  "function(){this.__subyardDesktopBeforeReload = true; return true}", [])
    cdp.call("Page.enable")
    cdp.call("Page.reload", {"ignoreCache": True})
    object_id = wait_for_api(cdp, deadline, require_reloaded=True)
    value: Any = None
    while time.monotonic() < deadline:
        try:
            value = call_function(
                cdp,
                object_id,
                """function(expectedRepoLabel) {
                  // New profiles start in Threads. The tour covers the real list with examples.
                  const picker = document.querySelector('[data-contextual-tour-panel="unified-sidebar"]');
                  const sidebar = document.querySelector('[data-worktree-sidebar]');
                  if (picker) {
                    const workspaces = picker.querySelector('[role="radio"][value="workspaces"]');
                    if (workspaces?.getAttribute('aria-checked') === 'false') {
                      workspaces.click();
                    } else if (sidebar && workspaces?.getAttribute('aria-checked') === 'true') {
                      picker.querySelector('[data-contextual-tour-dismiss]')?.click();
                    }
                  }
                  return {
                    pickerOpen: Boolean(picker),
                    sidebarVisible: Boolean(!picker && sidebar?.getClientRects().length &&
                      getComputedStyle(sidebar).visibility !== 'hidden'),
                    repoRendered: Boolean(sidebar?.textContent?.includes(expectedRepoLabel))
                  };
                }""",
                [expected_repo_label],
            )
        except StageFailure:
            object_id = wait_for_api(cdp, deadline, require_reloaded=True)
            continue
        if isinstance(value, dict) and value.get("sidebarVisible") is True and value.get("repoRendered") is True:
            return object_id
        time.sleep(0.1)
    summary = "sidebarVisible=false repoRendered=false"
    if isinstance(value, dict):
        summary = (
            f"sidebarVisible={value.get('sidebarVisible') is True} "
            f"repoRendered={value.get('repoRendered') is True} "
            f"pickerOpen={value.get('pickerOpen') is True}"
        )
    raise StageFailure("sidebar", summary)


def request_close(cdp: CDP, object_id: str) -> None:
    value = call_function(
        cdp,
        object_id,
        "function(){setTimeout(() => this.api.ui.requestClose(), 100); return true}",
        [],
    )
    if value is not True:
        raise StageFailure("close-request")


def main() -> int:
    args = parse_args()
    deadline = time.monotonic() + args.timeout
    stage = "startup"
    endpoint = ""
    pairing_code = ""
    cdp: CDP | None = None
    try:
        pairing_code = read_protected(args.pairing_file, 16 * 1024).strip()
        if not pairing_code.startswith("orca://pair?code="):
            raise StageFailure("protected-input")
        stage = "devtools-discovery"
        endpoint = discover_page(args.log, deadline)
        stage = "devtools-websocket"
        cdp = CDP(endpoint, deadline)
        stage = "devtools-inspector"
        cdp.call("Inspector.enable")
        stage = "renderer-ready"
        object_id = wait_for_api(cdp, deadline)
        stage = "pairing"
        pair_and_verify(
            cdp,
            object_id,
            pairing_code,
            args.expected_repo_path,
        )
        stage = "sidebar"
        object_id = reload_and_verify_sidebar(
            cdp,
            object_id,
            args.expected_repo_label,
            deadline,
        )
        stage = "close-request"
        request_close(cdp, object_id)
        return 0
    except StageFailure as error:
        context = f" endpoint={endpoint}" if endpoint else ""
        if cdp is not None:
            context += f" {cdp.context}"
        summary = f" {error.summary}" if error.summary else ""
        print(f"orca-desktop: {error.stage} failed{context}{summary}", file=sys.stderr)
        return 1
    except Exception as error:
        context = f" endpoint={endpoint}" if endpoint else ""
        if cdp is not None:
            context += f" {cdp.context}"
        elif stage == "devtools-websocket":
            context += " awaited=WebSocket-handshake"
        secrets = (pairing_code, pairing_code.removeprefix("orca://pair?code="))
        print(f"orca-desktop: {stage} failed{context} {describe_error(error, secrets)}", file=sys.stderr)
        return 1
    finally:
        if cdp is not None:
            try:
                cdp.close()
            except Exception:
                pass


if __name__ == "__main__":
    raise SystemExit(main())
