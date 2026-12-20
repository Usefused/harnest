"""Conformance and unit tests for the stdlib-only Python unit SDK."""

from __future__ import annotations

import json
import os
from pathlib import Path
import subprocess
import sys
import tomllib
from typing import Any
import pytest

ROOT = Path(__file__).resolve().parents[2]
CASES = json.loads((ROOT / "sdk" / "protocol" / "conformance" / "cases.json").read_text(encoding="utf-8"))["cases"]

CONFORMANCE_UNITS_SOURCE = '''"""Conformance suite units declared using the stdlib-only Python unit SDK."""
from __future__ import annotations
from typing import Any
from unit import HostError, UnitContext, cron, retryable, task, tool

@tool(
    name="calls_host",
    description="Call another tool through Fused.",
    input={
        "type": "object",
        "properties": {"tool": {"type": "string"}, "text": {"type": "string"}},
        "required": ["tool", "text"],
    },
)
async def calls_host(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Invoke a host tool and surface structured HostError payloads."""
    try:
        reply = await ctx.tools.call(input_data["tool"], {"text": input_data["text"]})
        return {"result": reply}
    except HostError as exc:
        return {"error": exc.message, "kind": exc.kind}

@tool(
    name="echo",
    description="Echo the text back.",
    input={"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]},
)
def echo(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Echo input text back to caller."""
    return {"echo": input_data["text"]}

def _needs_approval_resume(ctx: UnitContext, decision: dict[str, Any]) -> dict[str, Any]:
    """Handle approval resume decisions."""
    if not decision["approved"]:
        return {"status": "declined"}
    return {"status": "approved", "amount": decision["state"]["amount"]}

@tool(
    name="needs_approval",
    description="Approve large amounts.",
    input={"type": "object", "properties": {"amount": {"type": "integer"}}, "required": ["amount"]},
    on_resume=_needs_approval_resume,
)
def needs_approval(ctx: UnitContext, input_data: dict[str, Any]) -> Any:
    """Suspend for approval when amount exceeds 100."""
    amount = input_data["amount"]
    if amount > 100:
        return ctx.request_approval(f"Approve {amount}?", {"amount": amount})
    return {"status": "ok", "amount": amount}

@tool(
    name="fails",
    description="Fail on purpose.",
    input={"type": "object", "properties": {"retryable": {"type": "boolean"}}, "required": ["retryable"]},
)
def fails(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Raise a retryable or terminal failure on demand."""
    err = RuntimeError("requested failure")
    raise retryable(err) if input_data["retryable"] else err

@tool(name="panics", description="Crash on purpose.")
def panics(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Raise an unhandled exception to verify crash capture."""
    return 1 / 0  # type: ignore[operator,return-value]

@task(
    name="queue_receipt",
    description="Queue a receipt.",
    queue="billing",
    max_retries=2,
    input={"type": "object", "properties": {"order_id": {"type": "string"}}, "required": ["order_id"]},
)
def queue_receipt(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Defer a send_receipt task effect."""
    ctx.defer_task("send_receipt", {"order_id": input_data["order_id"]})
    return {"queued": True}

@cron(name="nightly", description="Run nightly.", schedule="0 2 * * *")
def nightly(ctx: UnitContext, input_data: dict[str, Any]) -> dict[str, Any]:
    """Execute scheduled nightly job."""
    return {"ran": True}
'''


def _matches(got: Any, want: Any) -> bool:
    """Apply the matching rules from sdk/protocol/conformance/README.md."""
    if isinstance(want, dict):
        return _matches_object(got, want)
    if isinstance(want, list):
        return isinstance(got, list) and len(got) == len(want) and all(
            _matches(item, expected) for item, expected in zip(got, want)
        )
    return got == want


def _matches_object(got: Any, want: dict[str, Any]) -> bool:
    """Match an expected dict while honoring $contains and $present predicates."""
    if "$contains" in want:
        return isinstance(got, str) and want["$contains"] in got
    if "$present" in want:
        return got is not None
    return isinstance(got, dict) and all(key in got and _matches(got[key], val) for key, val in want.items())


def _launch_env(mode: str, *, use_pythonpath: bool) -> dict[str, str]:
    """Build subprocess environment for package or PYTHONPATH invocation."""
    env = {
        k: v
        for k, v in os.environ.items()
        if k in {"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "TZ"}
    }
    env["HARNEST_UNIT_MODE"] = mode
    # Configure PYTHONPATH only when testing `python -m unit` directly.
    if use_pythonpath:
        env["PYTHONPATH"] = str(ROOT / "sdk" / "python")
    return env


def _worker_cmd(target: Path, *, use_pythonpath: bool) -> list[str]:
    """Build the Python worker command for either package or PYTHONPATH invocation."""
    module_name = "unit" if use_pythonpath else "sdk.python.unit"
    return [sys.executable, "-m", module_name, str(target)]


def _run_case_exec(cmd: list[str], env: dict[str, str], case: dict[str, Any]) -> dict[str, Any]:
    """Run one conformance case in exec mode, answering any reverse host calls."""
    proc = subprocess.Popen(
        cmd,
        cwd=str(ROOT),
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdin is not None and proc.stdout is not None
    try:
        proc.stdin.write(json.dumps(case["request"]) + "\n")
        proc.stdin.flush()
        response = _converse_single(proc.stdin, proc.stdout, case)
        proc.stdin.close()
        exit_code = proc.wait(timeout=10)
        assert exit_code == 0, f"worker exited {exit_code}: {proc.stderr.read() if proc.stderr else ''}"
        return response
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=5)


def _converse_single(stdin: Any, stdout: Any, case: dict[str, Any]) -> dict[str, Any]:
    """Read frames for one request, answering scripted host steps until final response."""
    steps = list(case.get("host") or ())
    while True:
        raw_line = stdout.readline()
        assert raw_line, f"{case['name']}: worker exited before sending final response"
        msg = json.loads(raw_line)
        assert msg.get("v") == 1, f"invalid protocol version: {msg}"
        if "call" not in msg:
            assert not steps, f"{case['name']}: unconsumed host steps {steps}"
            return msg
        _answer_host_step(stdin, msg, steps, case["name"])


def _answer_host_step(stdin: Any, msg: dict[str, Any], steps: list[dict[str, Any]], case_name: str) -> None:
    """Validate an incoming reverse call against the next scripted step and write reply."""
    assert steps, f"{case_name}: unexpected host call {msg}"
    step = steps.pop(0)
    call_obj = msg["call"]
    assert isinstance(call_obj.get("seq"), int) and call_obj["seq"] > 0
    assert _matches(call_obj, step["call"]), f"{case_name}: call mismatch {call_obj} != {step['call']}"
    reply = {"seq": call_obj["seq"], **step["reply"]}
    stdin.write(json.dumps({"v": 1, "id": msg["id"], "reply": reply}) + "\n")
    stdin.flush()


def _run_all_serve(cmd: list[str], env: dict[str, str]) -> list[dict[str, Any]]:
    """Run all 17 conformance cases over a single persistent serve worker process."""
    proc = subprocess.Popen(
        cmd,
        cwd=str(ROOT),
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdin is not None and proc.stdout is not None
    try:
        steps_by_id = {str(c["request"]["id"]): list(c.get("host") or ()) for c in CASES}
        for case in CASES:
            proc.stdin.write(json.dumps(case["request"]) + "\n")
        proc.stdin.flush()

        responses = _collect_serve_responses(proc.stdin, proc.stdout, steps_by_id, len(CASES))
        proc.stdin.close()
        exit_code = proc.wait(timeout=10)
        assert exit_code == 0, f"serve worker exited {exit_code}: {proc.stderr.read() if proc.stderr else ''}"
        return [responses[str(c["request"]["id"])] for c in CASES]
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=5)


def _collect_serve_responses(
    stdin: Any,
    stdout: Any,
    steps_by_id: dict[str, list[dict[str, Any]]],
    expected_count: int,
) -> dict[str, dict[str, Any]]:
    """Collect serve-mode responses matched by id while servicing interleaved reverse calls."""
    responses: dict[str, dict[str, Any]] = {}
    while len(responses) < expected_count:
        raw_line = stdout.readline()
        assert raw_line, f"serve worker exited early with {len(responses)}/{expected_count} responses"
        msg = json.loads(raw_line)
        assert msg.get("v") == 1
        req_id = str(msg.get("id", ""))
        if "call" in msg:
            _answer_host_step(stdin, msg, steps_by_id[req_id], req_id)
            continue
        responses[req_id] = msg
    return responses


@pytest.fixture()
def conformance_file(tmp_path: Path) -> Path:
    """Write the conformance unit module to a temporary path."""
    target = tmp_path / "conformance_units.py"
    target.write_text(CONFORMANCE_UNITS_SOURCE, encoding="utf-8")
    return target


@pytest.mark.parametrize("use_pythonpath", [False, True])
def test_conformance_exec_mode(conformance_file: Path, use_pythonpath: bool) -> None:
    """All 17 conformance cases pass in exec mode via both module invocation forms."""
    env = _launch_env("exec", use_pythonpath=use_pythonpath)
    cmd = _worker_cmd(conformance_file, use_pythonpath=use_pythonpath)
    for case in CASES:
        response = _run_case_exec(cmd, env, case)
        assert _matches(response, case["expect"]), f"{case['name']}: got {response}"


@pytest.mark.parametrize("use_pythonpath", [False, True])
def test_conformance_serve_mode(conformance_file: Path, use_pythonpath: bool) -> None:
    """All 17 conformance cases pass concurrently in persistent serve mode."""
    env = _launch_env("serve", use_pythonpath=use_pythonpath)
    cmd = _worker_cmd(conformance_file, use_pythonpath=use_pythonpath)
    responses = _run_all_serve(cmd, env)
    for case, response in zip(CASES, responses):
        assert _matches(response, case["expect"]), f"{case['name']}: got {response}"


def test_describe_without_trailing_newline(conformance_file: Path) -> None:
    """Describe succeeds when stdin ends at EOF without a trailing newline."""
    completed = subprocess.run(
        _worker_cmd(conformance_file, use_pythonpath=False),
        cwd=str(ROOT),
        env=_launch_env("exec", use_pythonpath=False),
        input=json.dumps(CASES[0]["request"]),
        capture_output=True,
        text=True,
        check=True,
    )
    msg = json.loads(completed.stdout.strip())
    assert _matches(msg, CASES[0]["expect"])


def test_stdlib_only_and_no_harnest_import(tmp_path: Path) -> None:
    """sdk/python/unit declares zero dependencies and never imports harnest, fastapi, or pydantic."""
    pyproject = tomllib.loads((ROOT / "sdk" / "python" / "unit" / "pyproject.toml").read_text(encoding="utf-8"))
    assert pyproject["project"]["dependencies"] == []

    probe_tool = tmp_path / "probe_tool.py"
    probe_tool.write_text(
        "import sys\n"
        "from sdk.python.unit import UnitContext, tool\n"
        "@tool(description='Report loaded forbidden packages.')\n"
        "def check_imports(ctx: UnitContext, input_data: dict) -> dict:\n"
        "    forbidden = [m for m in sys.modules if m == 'harnest' or m.startswith(('harnest.', 'fastapi', 'pydantic'))]\n"
        "    return {'forbidden': forbidden, 'has_harnest': 'harnest' in sys.modules}\n",
        encoding="utf-8",
    )
    req = {"v": 1, "id": "imp-1", "op": "invoke", "unit": "check_imports", "input": {}, "ctx": {}}
    res = _run_case_exec(
        _worker_cmd(probe_tool, use_pythonpath=False),
        _launch_env("exec", use_pythonpath=False),
        {"name": "import_check", "request": req},
    )
    assert res["done"] == {"forbidden": [], "has_harnest": False}


def test_module_symbol_sync_async_coercion_and_stdout_isolation(tmp_path: Path) -> None:
    """Loader handles module:symbol, sync/async functions, kwargs coercion, and stdout print isolation."""
    mod_file = tmp_path / "user_tools.py"
    mod_file.write_text(
        "from __future__ import annotations\n"
        "def sync_add(a: int, scale: float, tags: tuple[str, ...]) -> dict:\n"
        "    '''Multiply int by coerced float and return tuple length.'''\n"
        "    print('noisy debug line that must stay off stdout')\n"
        "    return {'sum': a * scale, 'tag_count': len(tags)}\n"
        "async def async_greet(name: str = 'world') -> dict:\n"
        "    return {'greeting': f'hello {name}'}\n",
        encoding="utf-8",
    )
    env = _launch_env("serve", use_pythonpath=True)
    env["PYTHONPATH"] = f"{tmp_path}{os.pathsep}{env['PYTHONPATH']}"

    sync_res = _run_case_exec(
        [sys.executable, "-m", "unit", "--module", "user_tools", "--symbol", "sync_add"],
        env,
        {
            "name": "sync_add",
            "request": {
                "v": 1,
                "id": "m-1",
                "op": "invoke",
                "unit": "sync_add",
                "input": {"a": 3, "scale": 2, "tags": ["a", "b"]},
                "ctx": {},
            },
        },
    )
    assert sync_res["done"] == {"sum": 6.0, "tag_count": 2}

    async_res = _run_case_exec(
        [sys.executable, "-m", "unit", "user_tools:async_greet"],
        env,
        {
            "name": "async_greet",
            "request": {"v": 1, "id": "m-2", "op": "invoke", "unit": "async_greet", "input": {}, "ctx": {}},
        },
    )
    assert async_res["done"] == {"greeting": "hello world"}


def test_tools_directory_and_reverse_call_deadline_pause(tmp_path: Path) -> None:
    """Loader discovers tools/*.py and deadline pauses while waiting on sandbox/storage reverse calls."""
    tools_dir = tmp_path / "tools"
    tools_dir.mkdir()
    (tools_dir / "_helper.py").write_text("VALUE = 1\n", encoding="utf-8")
    (tools_dir / "reverse_worker.py").write_text(
        "from __future__ import annotations\n"
        "from unit import UnitContext, tool\n"
        "@tool(description='Call sandbox and storage under short deadline.')\n"
        "async def run(ctx: UnitContext, input_data: dict) -> dict:\n"
        "    sb = await ctx.sandboxes['py'].run('print(1)')\n"
        "    val = await ctx.storage('kv').get(key='k')\n"
        "    return {'sb': sb, 'val': val}\n",
        encoding="utf-8",
    )
    proc = subprocess.Popen(
        [sys.executable, "-m", "unit", str(tools_dir)],
        cwd=str(ROOT),
        env=_launch_env("exec", use_pythonpath=True),
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdin is not None and proc.stdout is not None
    try:
        req = {
            "v": 1,
            "id": "dl-1",
            "op": "invoke",
            "unit": "reverse_worker",
            "input": {},
            "ctx": {"invocation_id": "i1", "call_id": "c1", "deadline_ms": 60},
        }
        proc.stdin.write(json.dumps(req) + "\n")
        proc.stdin.flush()

        # Answer sandbox.run after 90ms (> 60ms deadline) to prove deadline pauses during reverse calls.
        first_call = json.loads(proc.stdout.readline())
        assert first_call["call"]["op"] == "sandbox.run"
        assert first_call["call"]["seq"] == 1
        import time

        time.sleep(0.09)
        proc.stdin.write(json.dumps({"v": 1, "id": "dl-1", "reply": {"seq": 1, "ok": {"status": "succeeded"}}}) + "\n")
        proc.stdin.flush()

        second_call = json.loads(proc.stdout.readline())
        assert second_call["call"]["op"] == "storage.call"
        assert second_call["call"]["seq"] == 2
        proc.stdin.write(json.dumps({"v": 1, "id": "dl-1", "reply": {"seq": 2, "ok": {"found": True}}}) + "\n")
        proc.stdin.flush()

        final = json.loads(proc.stdout.readline())
        assert final["done"] == {"sb": {"status": "succeeded"}, "val": {"found": True}}
        proc.stdin.close()
        assert proc.wait(timeout=5) == 0
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=5)


def test_import_time_and_native_fd1_stdout_isolation(tmp_path: Path) -> None:
    """Import-time prints and native os.write(1, ...) stay on stderr, keeping stdout pure NDJSON."""
    mod_file = tmp_path / "noisy_import.py"
    mod_file.write_text(
        "import os\n"
        "print('import time noise')\n"
        "os.write(1, b'native import noise\\n')\n"
        "def speak(text: str) -> dict:\n"
        "    os.write(1, b'native runtime noise\\n')\n"
        "    return {'echo': text}\n",
        encoding="utf-8",
    )
    env = _launch_env("serve", use_pythonpath=True)
    env["PYTHONPATH"] = f"{tmp_path}{os.pathsep}{env['PYTHONPATH']}"
    req = {"v": 1, "id": "iso-1", "op": "invoke", "unit": "speak", "input": {"text": "clean"}, "ctx": {}}
    completed = subprocess.run(
        [sys.executable, "-m", "unit", "noisy_import:speak"],
        cwd=str(ROOT),
        env=env,
        input=json.dumps(req) + "\n",
        capture_output=True,
        text=True,
        check=True,
    )
    msg = json.loads(completed.stdout.strip())
    assert msg["done"] == {"echo": "clean"}
    assert "import time noise" in completed.stderr
    assert "native import noise" in completed.stderr
    assert "native runtime noise" in completed.stderr


def test_approval_wrapped_callable_unwrapped(tmp_path: Path) -> None:
    """Approval-wrapped callables are unwrapped so Go-enforced tools run inside pyunit."""
    mod_file = tmp_path / "approved_mod.py"
    mod_file.write_text(
        "import functools\n"
        "def _orig(amount: int) -> dict:\n"
        "    return {'approved_amount': amount}\n"
        "@functools.wraps(_orig)\n"
        "async def gated(*args, **kwargs):\n"
        "    raise RuntimeError('should not execute Python approval gate')\n"
        "gated.__harnest_approval_wrapped__ = True\n",
        encoding="utf-8",
    )
    env = _launch_env("exec", use_pythonpath=True)
    env["PYTHONPATH"] = f"{tmp_path}{os.pathsep}{env['PYTHONPATH']}"
    req = {"v": 1, "id": "app-1", "op": "invoke", "unit": "gated", "input": {"amount": 7}, "ctx": {}}
    res = _run_case_exec([sys.executable, "-m", "unit", "approved_mod:gated"], env, {"name": "gated", "request": req})
    assert res["done"] == {"approved_amount": 7}


def test_typed_data_param_and_positional_only_binding(tmp_path: Path) -> None:
    """Typed `(ctx, data: str)` avoids raw-dict mode and positional-only params bind via args."""
    mod_file = tmp_path / "sig_mod.py"
    mod_file.write_text(
        "from __future__ import annotations\n"
        "from unit import UnitContext\n"
        "def typed_data(ctx: UnitContext, data: str) -> dict:\n"
        "    return {'data': data}\n"
        "def pos_only(a: int, b: int = 10, c: int = 20, /) -> dict:\n"
        "    return {'sum': a + b + c, 'vals': [a, b, c]}\n",
        encoding="utf-8",
    )
    env = _launch_env("exec", use_pythonpath=True)
    env["PYTHONPATH"] = f"{tmp_path}{os.pathsep}{env['PYTHONPATH']}"
    desc = _run_case_exec(
        [sys.executable, "-m", "unit", "sig_mod:typed_data"],
        env,
        {"name": "typed_data_desc", "request": {"v": 1, "id": "d-1", "op": "describe"}},
    )
    assert desc["describe"]["units"][0]["input_schema"]["properties"]["data"] == {"type": "string"}
    typed_res = _run_case_exec(
        [sys.executable, "-m", "unit", "sig_mod:typed_data"],
        env,
        {"name": "typed_data", "request": {"v": 1, "id": "d-2", "op": "invoke", "unit": "typed_data", "input": {"data": "hi"}, "ctx": {}}},
    )
    assert typed_res["done"] == {"data": "hi"}

    pos_res = _run_case_exec(
        [sys.executable, "-m", "unit", "sig_mod:pos_only"],
        env,
        {"name": "pos_only", "request": {"v": 1, "id": "p-1", "op": "invoke", "unit": "pos_only", "input": {"a": 1, "c": 5}, "ctx": {}}},
    )
    assert pos_res["done"] == {"sum": 16, "vals": [1, 10, 5]}


def test_schema_additional_properties_and_strict_bool() -> None:
    """additionalProperties works alongside properties and const/enum keep bool distinct from int."""
    sys.path.insert(0, str(ROOT / "sdk" / "python"))
    from unit.protocol import validate_input

    strict_obj = {
        "type": "object",
        "properties": {"ok": {"type": "boolean"}},
        "additionalProperties": False,
    }
    assert validate_input(strict_obj, {"ok": True, "extra": 1}) == ["input.extra is not allowed"]

    typed_extra = {
        "type": "object",
        "properties": {"ok": {"type": "boolean"}},
        "additionalProperties": {"type": "string"},
    }
    assert validate_input(typed_extra, {"ok": True, "extra": 42}) == ["input.extra must be string"]
    assert validate_input(typed_extra, {"ok": True, "extra": "ok"}) == []

    assert validate_input({"const": 1}, True) != []
    assert validate_input({"const": True}, 1) != []
    assert validate_input({"enum": [0, 1]}, False) != []
    assert validate_input({"enum": [True]}, 1) != []
    assert validate_input({"enum": [True]}, True) == []


def test_suspension_validation_and_closed_loop_reader() -> None:
    """Suspension frames enforce JSON-serialisability/size cap and stdin reader guards closed loops."""
    import asyncio
    import io

    sys.path.insert(0, str(ROOT / "sdk" / "python"))
    from unit import Suspension, UnitContext
    from unit.protocol import MAX_RESPONSE_BYTES, _map_outcome, _start_stdin_reader

    ctx = UnitContext(unit="u", request_id="r1")
    bad_state = _map_outcome("r1", ctx, Suspension(message="approve", state={"unserializable": object()}))
    assert "failed" in bad_state and "not JSON-serialisable" in bad_state["failed"]["message"]

    huge_state = _map_outcome("r2", ctx, Suspension(message="approve", state="x" * (MAX_RESPONSE_BYTES + 10)))
    assert "failed" in huge_state and "4 MiB" in huge_state["failed"]["message"]

    loop = asyncio.new_event_loop()
    queue: asyncio.Queue[str | None] = asyncio.Queue()
    loop.close()
    thread = _start_stdin_reader(io.BytesIO(b'{"v":1}\n'), loop, queue)
    thread.join(timeout=2)
    assert not thread.is_alive()


def test_extended_host_proxies_effects_and_resume_reason(tmp_path: Path) -> None:
    """UnitContext supports assets, credentials, tasks.defer, ui.emit, live approval, emit_ui, and resume reason."""
    mod_file = tmp_path / "ext_units.py"
    mod_file.write_text(
        "from __future__ import annotations\n"
        "from unit import UnitContext, tool\n"
        "@tool(name='use_all', description='Exercise extended proxies.')\n"
        "async def use_all(ctx: UnitContext, data: dict) -> dict:\n"
        "    asset = await ctx.assets.get('a-1')\n"
        "    uploaded = await ctx.assets.put(b'hi', mime_type='text/plain', filename='hi.txt')\n"
        "    cred = await ctx.credentials.get('API_KEY')\n"
        "    task = await ctx.tasks.defer('send_mail', {'to': 'a@b.com'}, queue='mail', delay_ms=50)\n"
        "    await ctx.ui.emit({'type': 'ping'})\n"
        "    approval = await ctx.request_approval_live('Proceed?', input={'x': 1})\n"
        "    ctx.defer_task('follow_up', {'id': 1}, queue='q1', delay_ms=25)\n"
        "    ctx.emit_ui({'type': 'banner', 'text': 'done'})\n"
        "    return {'asset': asset, 'uploaded': uploaded, 'cred': cred, 'task': task, 'approval': approval}\n"
        "def _resume(ctx: UnitContext, d: dict) -> dict:\n"
        "    return {'approved': d['approved'], 'reason': d.get('reason', ''), 'state': d['state']}\n"
        "@tool(name='resumable', description='Resumable tool.', on_resume=_resume)\n"
        "def resumable(ctx: UnitContext, data: dict) -> dict:\n"
        "    return ctx.request_approval('Need ok', {'k': 1})\n",
        encoding="utf-8",
    )
    scripted = [
        {"call": {"op": "asset.get", "args": {"asset_id": "a-1"}}, "reply": {"ok": {"id": "a-1"}}},
        {"call": {"op": "asset.put", "args": {"mime_type": "text/plain", "filename": "hi.txt", "data_base64": "aGk="}}, "reply": {"ok": {"id": "a-2"}}},
        {"call": {"op": "credential.get", "args": {"name": "API_KEY"}}, "reply": {"ok": {"value": "sec"}}},
        {"call": {"op": "task.defer", "args": {"task": "send_mail", "queue": "mail", "delay_ms": 50}}, "reply": {"ok": {"task_id": "t-1"}}},
        {"call": {"op": "ui.emit", "args": {"event": {"type": "ping"}}}, "reply": {"ok": {"emitted": True}}},
        {"call": {"op": "approval.request", "args": {"message": "Proceed?", "input": {"x": 1}}}, "reply": {"ok": {"approved": True}}},
    ]
    res = _run_case_exec(
        _worker_cmd(mod_file, use_pythonpath=True),
        _launch_env("exec", use_pythonpath=True),
        {
            "name": "use_all",
            "request": {"v": 1, "id": "ext-1", "op": "invoke", "unit": "use_all", "input": {}, "ctx": {}},
            "host": scripted,
        },
    )
    assert res["done"]["cred"] == {"value": "sec"}
    assert res["effects"] == [
        {"defer_task": {"task": "follow_up", "input": {"id": 1}, "queue": "q1", "delay_ms": 25}},
        {"ui_event": {"type": "banner", "text": "done"}},
    ]

    resume_res = _run_case_exec(
        _worker_cmd(mod_file, use_pythonpath=True),
        _launch_env("exec", use_pythonpath=True),
        {
            "name": "resumable",
            "request": {
                "v": 1,
                "id": "res-1",
                "op": "resume",
                "unit": "resumable",
                "decision": {"approved": False, "reason": "policy"},
                "state": {"k": 1},
                "ctx": {},
            },
        },
    )
    assert resume_res["done"] == {"approved": False, "reason": "policy", "state": {"k": 1}}


def test_describe_cli_mode_ast_inspection(tmp_path: Path) -> None:
    """`python -m unit describe <dir>` inspects tools, tasks, cron, and hooks via AST without importing them."""
    for folder, name, source in (
        ("tools", "lookup.py", "from unit import tool\n@tool(description='Look up item.')\ndef run(ctx, query: str, limit: int = 5):\n    return {}\n"),
        ("tasks", "email.py", "from unit import task\n@task(queue='mail', max_retries=4)\ndef send_email(ctx, to: str):\n    '''Send an email message.'''\n    return {}\n"),
        ("cron", "cleanup.py", "from unit import cron\n@cron(schedule='0 3 * * *')\ndef run(ctx):\n    '''Clean temp files.'''\n    return {}\n"),
        ("hooks", "guard.py", "from unit import hook\n@hook(timeout_seconds=10)\ndef before_tool(ctx, tool_name: str):\n    '''Validate tool call.'''\n    return {}\n"),
    ):
        subdir = tmp_path / folder
        subdir.mkdir(exist_ok=True)
        (subdir / name).write_text(source, encoding="utf-8")

    completed = subprocess.run(
        [sys.executable, "-m", "unit", "describe", str(tmp_path)],
        cwd=str(ROOT),
        env=_launch_env("exec", use_pythonpath=True),
        capture_output=True,
        text=True,
        check=True,
    )
    data = json.loads(completed.stdout)
    assert data["v"] == 1
    by_name = {u["name"]: u for u in data["describe"]["units"]}
    assert set(by_name.keys()) == {"lookup", "send_email", "cleanup", "before_tool"}
    _check_described_units(by_name)


def _check_described_units(by_name: dict[str, Any]) -> None:
    """Check discovered schemas and decorator options without importing the unit modules."""
    assert by_name["lookup"]["kind"] == "tool"
    assert by_name["lookup"]["input_schema"]["properties"] == {"query": {"type": "string"}, "limit": {"type": "integer"}}
    assert by_name["lookup"]["decorators"] == ["tool"]
    assert by_name["send_email"]["options"] == {"queue": "mail", "max_retries": 4}
    assert by_name["cleanup"]["kind"] == "cron"
    assert by_name["cleanup"]["options"] == {"schedule": "0 3 * * *"}
    assert by_name["before_tool"]["kind"] == "hook"
    assert by_name["before_tool"]["options"] == {"timeout_seconds": 10}


def test_describe_app_unit_only_and_negotiation() -> None:
    """Unit-only Python workers return app: null on describe.app and stable failure kinds on bad ops/versions."""
    import asyncio
    import sys as _sys

    sdk_path = str(ROOT / "sdk" / "python")
    # Ensure unit SDK package is importable without mutating permanent sys.path.
    if sdk_path not in _sys.path:
        _sys.path.insert(0, sdk_path)
    from unit import tool
    from unit.protocol import Dispatcher, KIND_UNSUPPORTED_OP, KIND_UNSUPPORTED_VERSION

    @tool(name="echo", description="Echo text.")
    def _echo(ctx: Any, data: dict[str, Any]) -> dict[str, Any]:
        return data

    dispatcher = Dispatcher({"echo": _echo})
    app_resp = asyncio.run(dispatcher.handle_line(json.dumps({"v": 1, "id": "a-1", "op": "describe.app"}), None))
    assert app_resp["v"] == 1
    assert app_resp["describe"]["app"] is None
    assert [u["name"] for u in app_resp["describe"]["units"]] == ["echo"]

    plain_resp = asyncio.run(dispatcher.handle_line(json.dumps({"v": 1, "id": "d-1", "op": "describe"}), None))
    assert "app" not in plain_resp["describe"]

    bad_op = asyncio.run(dispatcher.handle_line(json.dumps({"v": 1, "id": "a-2", "op": "frobnicate"}), None))
    assert bad_op["failed"]["kind"] == KIND_UNSUPPORTED_OP
    assert bad_op["failed"]["retryable"] is False

    bad_ver = asyncio.run(dispatcher.handle_line(json.dumps({"v": 2, "id": "a-3", "op": "describe.app"}), None))
    assert bad_ver["failed"]["kind"] == KIND_UNSUPPORTED_VERSION
    assert bad_ver["failed"]["retryable"] is False


def test_describe_app_provider_sync_async_and_failures() -> None:
    """Python describe.app supports sync and async providers and reports errors with app_description_failed."""
    import asyncio
    import sys as _sys

    sdk_path = str(ROOT / "sdk" / "python")
    # Ensure unit SDK package is importable during isolated test execution.
    if sdk_path not in _sys.path:
        _sys.path.insert(0, sdk_path)
    from unit.protocol import Dispatcher, KIND_APP_DESCRIPTION

    sample_app = {
        "apiVersion": "harnest.dev/ir/v1",
        "metadata": {"name": "py_app"},
        "entrypoint": {"kind": "agent", "id": "root"},
        "capabilities": {"phases": []},
    }
    sync_disp = Dispatcher({}, app_description=lambda: sample_app)
    sync_resp = asyncio.run(sync_disp.handle_line(json.dumps({"v": 1, "id": "s-1", "op": "describe.app"}), None))
    assert sync_resp["describe"]["app"] == sample_app

    async def _async_provider() -> dict[str, Any]:
        return sample_app

    async_disp = Dispatcher({}, app_description=_async_provider)
    async_resp = asyncio.run(async_disp.handle_line(json.dumps({"v": 1, "id": "s-2", "op": "describe.app"}), None))
    assert async_resp["describe"]["app"] == sample_app

    def _boom() -> dict[str, Any]:
        raise RuntimeError("provider exploded")

    err_disp = Dispatcher({}, app_description=_boom)
    err_resp = asyncio.run(err_disp.handle_line(json.dumps({"v": 1, "id": "s-3", "op": "describe.app"}), None))
    assert err_resp["failed"]["kind"] == KIND_APP_DESCRIPTION
    assert err_resp["failed"]["retryable"] is False

    bad_json_disp = Dispatcher({}, app_description=lambda: {"bad": object()})
    bad_json_resp = asyncio.run(bad_json_disp.handle_line(json.dumps({"v": 1, "id": "s-4", "op": "describe.app"}), None))
    assert bad_json_resp["failed"]["kind"] == KIND_APP_DESCRIPTION
    assert bad_json_resp["failed"]["retryable"] is False

