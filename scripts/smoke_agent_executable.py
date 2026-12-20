"""Build and launch portable agents on each native CI host, without a model provider."""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import zipfile


AGENT = '''from pathlib import Path
import os
import subprocess
import colorama
from google.adk.models import BaseLlm, LlmResponse
from google.genai import types
from harnest.agent import Agent

class LocalModel(BaseLlm):
    async def generate_content_async(self, request, stream=False):
        """Exercise packaged resources and a real Python console entrypoint offline."""
        assert colorama.__version__ == "0.4.6"
        tool = subprocess.check_output(["uvicorn", "--version"], text=True)
        assert "uvicorn" in tool.lower(), tool
        resource = Path(__file__).with_name("instructions.md").read_text()
        text = "portable:" + os.environ["PACK_LABEL"] + ":" + resource
        yield LlmResponse(content=types.Content(role="model", parts=[types.Part(text=text)]))

root_agent = Agent(name="{name}", model=LocalModel(model="local-test"), instruction="Run the local test.")
'''


def invoke(arguments, *, cwd: Path, environment: dict, expected: str = "") -> str:
    """Capture diagnostics while requiring the expected successful runtime behavior."""
    result = subprocess.run(list(map(str, arguments)), cwd=cwd, env=environment,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=900)
    if result.returncode or expected not in result.stdout:
        raise AssertionError(f"Command failed ({result.returncode}): {arguments}\n{result.stdout}")
    return result.stdout


def create_agent(root: Path, name: str, dependency: str) -> Path:
    """Give equivalent dependency closures distinct declared-input identities."""
    directory = root / name
    directory.mkdir()
    create_storage(directory)
    (directory / "agent-card.yaml").write_text(f"""name: {name}
description: Offline packaging test.
version: 1.0.0
supportedInterfaces:
  - url: http://localhost:1907/a2a
    protocolBinding: JSONRPC
    protocolVersion: '1.0'
capabilities:
  streaming: true
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: echo
    name: Echo
    description: Offline response.
    tags: [test]
""", encoding="utf-8")
    (directory / "agent.py").write_text(AGENT.format(name=name), encoding="utf-8")
    (directory / "instructions.md").write_text("bundled-resource", encoding="utf-8")
    (directory / "team-guide.md").write_text("Only for teammates.", encoding="utf-8")
    (directory / "pyproject.toml").write_text(
        f'[project]\nname="{name}"\nversion="0.1.0"\n'
        f'requires-python=">=3.14,<3.15"\ndependencies=["{dependency}"]\n', encoding="utf-8")
    with (directory / "pyproject.toml").open("a", encoding="utf-8") as project:
        project.write('[project.optional-dependencies]\nportable=["colorama==0.4.6"]\nunused=["harnest-never-install-unused==1"]\n')
    (directory / "harnest-compile.yaml").write_text("version: 1\nextras: [portable]\n", encoding="utf-8")
    (directory / "config.yaml").write_text(f'''apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: {name}
spec:
  entrypoint: agent:root_agent
  environment:
    PACK_LABEL: {name}
  framework:
    name: adk
    mode: managed
  interfaces:
    cli: true
  runtime:
    dependencyFile: pyproject.toml
    version: '3.14'
''', encoding="utf-8")
    return directory


def create_storage(directory: Path) -> None:
    """Provide explicit ephemeral session and checkpoint stores for the fixture."""
    lifecycle = directory / "lifecycle"
    lifecycle.mkdir()
    (lifecycle / "storage.py").write_text('''from harnest import lifecycle
from harnest.store import MemoryStore

store = MemoryStore()

@lifecycle.storage.sessions
def session_store():
    """Keep this smoke agent independent of external databases."""
    return store

@lifecycle.storage.durability
def checkpointer():
    """Use the same authority for committed sessions and private checkpoints."""
    return store
''', encoding="utf-8")


def build_artifacts(cli: Path, root: Path, wheel: Path | None) -> Path:
    """Compile attached and embedded executables with shared build-time objects."""
    environment = dict(os.environ, HARNEST_AGENT_CACHE=str(root / "build cache"))
    sales = create_agent(root, "sales", "packaging>=24")
    support = create_agent(root, "support", "packaging>=24,<100")
    dist = root / "dist"
    dist.mkdir()
    extra = ["--wheel", wheel] if wheel else []
    for name, owners in [("shared", [sales, support]), ("alternate", [sales])]:
        arguments = [cli, "runtime", "build", "--output", dist / name]
        for owner in owners:
            arguments.extend(["--agent", owner])
        invoke(arguments + extra, cwd=root, environment=environment)
    for name, source, pack, embed in [
        ("sales", sales, "shared", False), ("support", support, "shared", False),
        ("embedded", sales, "shared", True), ("alternate", sales, "alternate", False),
    ]:
        args = [cli, "compile", source, "--runtime", dist / pack, "--output", dist / f"{name}.exe"]
        invoke(args + (["--embed-runtime"] if embed else []), cwd=root, environment=environment)
    check_build_reports(dist)
    shutil.rmtree(root / "build cache")
    # No execution may depend on the authored source or the CLI working directory.
    shutil.rmtree(sales)
    shutil.rmtree(support)
    moved = root / "moved deployment café"
    dist.rename(moved)
    return moved


def check_build_reports(dist: Path) -> None:
    """Verify selected dependencies and runtime files survive without teammate documentation."""
    report = json.loads((dist / "sales.exe.build-report.json").read_text(encoding="utf-8"))
    packages = {item["name"].lower(): item for item in report["runtime"]["packages"]}
    assert packages["colorama"]["version"] == "0.4.6", packages
    assert "harnest-never-install-unused" not in packages, packages
    check_adapter_inventory(packages, "adk", "google-adk", "langgraph", "langgraph")
    assert report["agent"]["selection"]["extras"] == ["portable"]
    paths = {item["path"] for item in report["agent"]["files"]}
    assert "source/team-guide.md" not in paths
    assert "source/instructions.md" in paths
    assert report["runtime"]["uniqueObjectBytes"] <= report["runtime"]["logicalBytes"]


def check_adapter_inventory(packages: dict, selected: str, provider: str, unused: str, excluded: str) -> None:
    """Only the selected adapter and its provider belong in a single-framework runtime."""
    assert packages[f"harnest-{selected}"]["version"] == packages["harnest"]["version"]
    assert provider in packages
    assert {f"harnest-{unused}", excluded}.isdisjoint(packages)


def manifest(pack: Path) -> dict:
    """Read the published inventory used to verify physical file sharing."""
    return json.loads((pack / "runtime-manifest.json").read_text())


def check_deduplication(dist: Path, cache: Path) -> None:
    """Prove hardlink identity across packs and materialized trees, not byte equality."""
    first, second = manifest(dist / "shared"), manifest(dist / "alternate")
    assert first["digest"] != second["digest"], "fixture did not create independent runtime identities"
    objects = {item["object"] for item in first["files"] if item.get("object")}
    common = objects & {item["object"] for item in second["files"] if item.get("object")}
    assert len(common) > 100, "fixture did not exercise a real dependency closure"
    for identity in common:
        source = dist / "shared" / "objects" / identity
        assert source.samefile(dist / "alternate" / "objects" / identity), identity
        assert source.samefile(cache / "objects" / identity), identity
    check_tree_links(first, cache)
    print(f"Verified {len(common)} physically shared objects across runtime packs and cache.")


def check_tree_links(inventory: dict, cache: Path) -> None:
    """Require materialized dependencies to reuse the deployment object store."""
    for item in inventory["files"]:
        if item.get("object"):
            path = cache / "runtimes" / inventory["digest"] / item["path"]
            assert path.samefile(cache / "objects" / item["object"]), item["path"]


def deployment_environment(root: Path) -> dict:
    """Remove host interpreters and Python overrides without losing Windows system variables."""
    environment = {key: value for key, value in os.environ.items()
                   if not key.upper().startswith("PYTHON") and key.upper() not in {"PATH", "VIRTUAL_ENV"}}
    empty = root / "empty path"
    empty.mkdir()
    environment.update(PATH=str(empty), HARNEST_AGENT_CACHE=str(root / "launch cache"))
    return environment


def check_failures(dist: Path, root: Path, environment: dict) -> None:
    """Require missing and mismatched attachments to fail before importing the agent."""
    for arguments, expected in [
        (["run", "hello"], "attach runtime"),
        (["--runtime", dist / "alternate", "run", "hello"], "does not match required"),
    ]:
        result = subprocess.run([str(dist / "sales.exe"), *map(str, arguments)], cwd=root,
                                env=environment, capture_output=True, text=True, timeout=60)
        assert result.returncode != 0 and expected in result.stderr, result
    with zipfile.ZipFile(dist / "sales.exe") as archive:
        assert not any(name.startswith("runtime/") for name in archive.namelist())


def ensure_windows_console() -> None:
    """Give headless Windows runners a console for a targeted Ctrl+Break test."""
    if os.name == "nt":
        import ctypes
        kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        # ERROR_ACCESS_DENIED means this process already has a console.
        if not kernel.AllocConsole() and ctypes.get_last_error() != 5:
            raise ctypes.WinError(ctypes.get_last_error())


def ready(process, port: int, log: Path) -> None:
    """Wait for a real HTTP response and surface early process failures."""
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline and process.poll() is None:
        try:
            with opener.open(f"http://127.0.0.1:{port}/agent", timeout=1) as response:
                assert response.status == 200
                return
        except (OSError, urllib.error.URLError):
            time.sleep(.2)
    raise AssertionError("Agent server did not start:\n" + log.read_text(errors="replace"))


def check_server(dist: Path, root: Path, environment: dict) -> None:
    """Exercise HTTP startup, console termination and cleanup on the native host."""
    ensure_windows_console()
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    log = root / "server.log"
    flags = {"creationflags": subprocess.CREATE_NEW_PROCESS_GROUP} if os.name == "nt" else {}
    with log.open("w") as output:
        process = subprocess.Popen([str(dist / "sales.exe"), "--runtime", str(dist / "shared"),
                                    "serve", "--host", "127.0.0.1", "--port", str(port)],
                                   cwd=root, env=environment, stdout=output, stderr=subprocess.STDOUT, **flags)
        try:
            ready(process, port, log)
            process.send_signal(signal.CTRL_BREAK_EVENT if os.name == "nt" else signal.SIGTERM)
            process.wait(timeout=30)
            assert "Application shutdown complete" in log.read_text(), log.read_text()
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=10)
    with socket.socket() as connection:
        assert connection.connect_ex(("127.0.0.1", port)) != 0, "server outlived launcher"


def check_native_launcher(cli: Path, root: Path, environment: dict[str, str]) -> None:
    """Build and start a specialized native executable outside the checkout with no Go on PATH."""
    source = root / "native"
    binary = root / "native.exe"
    # macOS signs the finished launcher with the system codesign executable.
    build_env = dict(environment)
    if sys.platform == "darwin":
        build_env["PATH"] = "/usr/bin"
    invoke([cli, "init", source, "--minimal"], cwd=root, environment=build_env)
    invoke([cli, "compile", source, "--format", "executable", "-o", binary],
           cwd=root, environment=build_env)
    report = json.loads((root / "native.exe.build-report.json").read_text())
    assert report["binaryBytes"] == binary.stat().st_size < 14 * 1024 * 1024, report
    inventory = binary
    if sys.platform == "darwin":
        # A Mach-O signature can exceed zipfile's 64 KiB search window. Run the original signed file.
        inventory = root / "unsigned-inventory"
        shutil.copyfile(binary, inventory)
        invoke(["codesign", "--remove-signature", inventory], cwd=root, environment=build_env)
    with zipfile.ZipFile(inventory) as archive:
        assert set(archive.namelist()) == {"executable.json", "agent/agent-ir.json",
                                          "agent/instructions.md"}, archive.namelist()
    serve_native_binary(binary, root, environment)


def serve_native_binary(binary: Path, root: Path, environment: dict[str, str]) -> None:
    """Require a healthy compiled server on a host without Python on PATH."""
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    log = root / "native.log"
    with log.open("w") as output:
        process = subprocess.Popen([str(binary), "serve", "--port", str(port)], cwd=root,
                                   env=environment, stdout=output, stderr=subprocess.STDOUT)
        try:
            ready(process, port, log)
        finally:
            process.terminate()
            process.wait(timeout=10)


def check_sdk_launcher(cli: Path, root: Path, environment: dict[str, str]) -> None:
    """Compile Python authoring with only the installed SDK, then run without that SDK."""
    sdk, source, binary = root / "sdk", root / "authored", root / "authored.exe"
    build_env = dict(os.environ, HARNEST_AGENT_CACHE=str(root / "build cache"))
    invoke([cli, "runtime", "install", "--directory", sdk, "--bootstrap-python", sys.executable],
           cwd=root, environment=build_env)
    python = sdk / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    probe = """from importlib.util import find_spec
from harnest.frameworks.registry import iter_probe_adapters
from harnest.http import HTTPCallRequest
assert HTTPCallRequest("GET", "/").path == "/"
assert not list(iter_probe_adapters())
assert all(find_spec(name) is None for name in ("fastapi", "litellm", "uvicorn", "langgraph"))
"""
    invoke([python, "-I", "-c", probe], cwd=root, environment=build_env)
    invoke([cli, "init", source, "--minimal"], cwd=root, environment=build_env)
    with (source / "config.yaml").open("a", encoding="utf-8") as config:
        config.write("  entrypoint: agent:root_agent\n  runtime:\n    version: '3.14'\n    dependencyFile: pyproject.toml\n")
    (source / "pyproject.toml").write_text(
        '[project]\nname="authored"\nversion="0.1.0"\nrequires-python=">=3.14,<3.15"\ndependencies=[]\n', encoding="utf-8")
    (source / "agent.py").write_text("""from harnest.agent import Agent
from harnest.model import LiteLLMModel

root_agent = Agent(name="authored", model=LiteLLMModel(model="openai/local"))
""", encoding="utf-8")
    invoke([cli, "--python", python, "compile", source, "--format", "executable", "-o", binary],
           cwd=root, environment=build_env)
    assert binary.stat().st_size < 14 * 1024 * 1024
    shutil.rmtree(sdk)
    serve_native_binary(binary, root, environment)


def check_project_sync(cli: Path, source: Path, environment: dict[str, str]) -> None:
    """Check automatic init and upgrade sync without a manual lock refresh."""
    lock = source / "harnest-runtime.lock"
    assert "harnest-langgraph==" in lock.read_text(encoding="utf-8")
    python = source / ".harnest/environments/agent" / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    assert python.is_file()
    # Simulate a checkout with a missing generated lock, keeping the authored files intact.
    lock.unlink()
    invoke([cli, "--python", python, "upgrade", source], cwd=source.parent, environment=environment)
    assert not lock.exists()
    invoke([cli, "--python", python, "upgrade", source, "--apply"], cwd=source.parent, environment=environment)
    assert "harnest-langgraph==" in lock.read_text(encoding="utf-8")
    invoke([cli, "env", "sync", source, "--frozen"], cwd=source.parent, environment=environment)


def check_framework_switch(cli: Path, source: Path, environment: dict[str, str]) -> None:
    """Exercise a test-first switch and leave the reverse switch for the runtime builder."""
    config = source / "config.yaml"
    original = config.read_text(encoding="utf-8")
    config.write_text(original.replace("name: langgraph", "name: adk"), encoding="utf-8")
    test = source / "tests/unit/test_framework.py"
    test.parent.mkdir(parents=True, exist_ok=True)
    test.write_text("def test_provider():\n    import google.adk\n", encoding="utf-8")
    invoke([cli, "test", source], cwd=source.parent, environment=environment)
    for profile in ("runtime", "development"):
        lock = (source / f"harnest-{profile}.lock").read_text(encoding="utf-8")
        assert "harnest-adk==" in lock and "harnest-langgraph==" not in lock
    test.unlink()
    config.write_text(original, encoding="utf-8")


def check_langgraph_launcher(cli: Path, root: Path, wheel: Path | None) -> None:
    """Exercise the second framework through its original scaffold, lock and compiled runner."""
    source, pack, binary = root / "graphdemo", root / "graph-runtime", root / "graph.exe"
    environment = dict(os.environ, HARNEST_AGENT_CACHE=str(root / "graph cache"))
    invoke([cli, "init", source, "--minimal", "--framework", "langgraph"], cwd=root, environment=environment)
    # The minimal scaffold leaves CLI invocation disabled by default.
    with (source / "config.yaml").open("a", encoding="utf-8") as config:
        config.write("  interfaces:\n    cli: true\n")
    if not wheel:
        check_project_sync(cli, source, environment)
        check_framework_switch(cli, source, environment)
    (source / "agent.py").write_text("""from harnest.agent import Agent
from langchain_core.language_models.chat_models import BaseChatModel
from langchain_core.messages import AIMessage
from langchain_core.outputs import ChatGeneration, ChatResult


class OfflineModel(BaseChatModel):
    @property
    def _llm_type(self):
        return "local"

    def bind_tools(self, tools, **kwargs):
        return self

    def _generate(self, messages, stop=None, run_manager=None, **kwargs):
        return ChatResult(generations=[ChatGeneration(message=AIMessage(content="portable:graphdemo"))])


root_agent = Agent(name="graphdemo", model=OfflineModel())
""", encoding="utf-8")
    extra = ["--wheel", wheel] if wheel else []
    invoke([cli, "runtime", "build", "--agent", source, "--output", pack, *extra], cwd=root, environment=environment)
    if not wheel:
        lock = (source / "harnest-runtime.lock").read_text(encoding="utf-8")
        assert "harnest-langgraph==" in lock and "harnest-adk==" not in lock
        assert not (source / "harnest-development.lock").exists()
        assert not (source / ".harnest/environments/eval").exists()
    invoke([cli, "compile", source, "--runtime", pack, "--output", binary], cwd=root, environment=environment)
    report = json.loads((root / "graph.exe.build-report.json").read_text(encoding="utf-8"))
    packages = {item["name"].lower(): item for item in report["runtime"]["packages"]}
    check_adapter_inventory(packages, "langgraph", "langgraph", "adk", "google-adk")
    environment.update(PATH=str(root / "empty path"))
    invoke([binary, "--runtime", pack, "run", "hello"], cwd=root, environment=environment, expected="portable:graphdemo")


def exercise(cli: Path, root: Path, wheel: Path | None) -> None:
    """Run genuine agents after relocation with no host Python in PATH."""
    dist = build_artifacts(cli, root, wheel)
    environment = deployment_environment(root)
    check_native_launcher(cli, root, environment)
    if not wheel:
        check_sdk_launcher(cli, root, environment)
    check_failures(dist, root, environment)
    for name, pack, label in [("sales", "shared", "sales"), ("support", "shared", "support"),
                              ("alternate", "alternate", "sales")]:
        invoke([dist / f"{name}.exe", "--runtime", dist / pack, "run", "hello with spaces Ω"],
               cwd=root, environment=environment, expected=f"portable:{label}:bundled-resource")
    check_deduplication(dist, Path(environment["HARNEST_AGENT_CACHE"]))
    check_server(dist, root, environment)
    # A fresh cache and hidden packs prove the executable contains its whole runtime.
    (dist / "shared").rename(dist / "hidden-shared")
    (dist / "alternate").rename(dist / "hidden-alternate")
    environment["HARNEST_AGENT_CACHE"] = str(root / "embedded cache")
    invoke([dist / "embedded.exe", "run", "hello"], cwd=root, environment=environment,
           expected="portable:sales:bundled-resource")
    check_langgraph_launcher(cli, root, wheel)
    print("Attached and embedded executable smoke tests passed.")


def main() -> None:
    """Keep all fixtures outside the source checkout, including paths with spaces."""
    parser = argparse.ArgumentParser()
    parser.add_argument("--cli", type=Path, required=True)
    parser.add_argument("--wheel", type=Path)
    options = parser.parse_args()
    wheel = options.wheel.resolve() if options.wheel else None
    with tempfile.TemporaryDirectory(prefix="harnest executable ") as directory:
        exercise(options.cli.resolve(), Path(directory), wheel)


if __name__ == "__main__":
    main()
