"""Plugin adapters ship harnest init starter files that the CLI reads through Python."""

from contextlib import contextmanager, redirect_stdout
import io
from importlib import metadata as importlib_metadata
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from harnest.frameworks import registry
from harnest.frameworks.__main__ import main as frameworks_main
from harnest.frameworks.scaffold import ScaffoldError, framework_scaffold

_METADATA = {
    "name": "crewai",
    "display_name": "CrewAI",
    "distribution": "crewai",
    "versions": ">=0.9,<1",
    "requirements": ["crewai>=0.9,<1"],
    "capabilities": [],
}


def _clear_registry_caches():
    """Forget discovered adapters so the next lookup rescans entry points."""

    for cached in (registry._discovery, registry.framework_metadata, registry.get_framework):
        cached.cache_clear()


@contextmanager
def _plugin_with_scaffold(files):
    """Install a crewai plugin package whose scaffold/ folder holds files.

    ``files`` maps a path under ``scaffold/`` to text, or to bytes for binary files.
    """

    with tempfile.TemporaryDirectory() as directory:
        package = Path(directory) / "crew_plugin"
        package.mkdir()
        (package / "__init__.py").write_text("")
        (package / "adapter.py").write_text("Adapter = object\n")
        (package / "framework.json").write_text(json.dumps(_METADATA))
        for relative, content in files.items():
            target = package / "scaffold" / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            if isinstance(content, bytes):
                target.write_bytes(content)
            else:
                target.write_text(content)
        point = importlib_metadata.EntryPoint(
            name="crewai", value="crew_plugin.adapter:Adapter", group=registry.ENTRY_POINT_GROUP
        )
        sys.path.insert(0, directory)
        _clear_registry_caches()
        try:
            with patch.object(registry, "_plugin_entry_points", return_value=[point]):
                yield
        finally:
            sys.path.remove(directory)
            for module in [key for key in sys.modules if key.split(".")[0] == "crew_plugin"]:
                del sys.modules[module]
            _clear_registry_caches()


class FrameworkScaffoldTests(unittest.TestCase):
    def test_reads_starter_and_advanced_files_and_ignores_the_rest(self):
        files = {
            "advanced/agent.py.tmpl": "root_agent = '{{.Name}}'\n",
            "starter/crew/README.md": "# crew\n",
            "starter/__pycache__/x.pyc": b"\x00",
            "other/ignored.txt": "ignored\n",
        }
        with _plugin_with_scaffold(files):
            self.assertEqual(
                framework_scaffold("crewai"),
                {"advanced/agent.py.tmpl": "root_agent = '{{.Name}}'\n", "starter/crew/README.md": "# crew\n"},
            )
            stdout = io.StringIO()
            with redirect_stdout(stdout):
                self.assertEqual(frameworks_main(["scaffold", "crewai"]), 0)
            self.assertEqual(json.loads(stdout.getvalue())["files"]["starter/crew/README.md"], "# crew\n")

    def test_frameworks_without_a_scaffold_return_nothing(self):
        with _plugin_with_scaffold({}):
            self.assertEqual(framework_scaffold("crewai"), {})
        for name in registry.default_adapter_names():
            with self.subTest(framework=name):
                # Defaults keep their starter files embedded in the Go CLI.
                self.assertEqual(framework_scaffold(name), {})

    def test_rejects_files_init_owns_or_cannot_write(self):
        for label, files in {
            "config": {"starter/config.yaml.tmpl": "spec: {}\n"},
            "lock": {"advanced/harnest.lock": "x\n"},
            "environment": {"starter/.harnest/state.json": "{}\n"},
            "binary": {"starter/logo.png": b"\x89PNG\xff"},
        }.items():
            with self.subTest(case=label), _plugin_with_scaffold(files):
                with self.assertRaises(ScaffoldError):
                    framework_scaffold("crewai")
                with redirect_stdout(io.StringIO()), patch("sys.stderr", io.StringIO()):
                    self.assertEqual(frameworks_main(["scaffold", "crewai"]), 2)

    def test_unknown_frameworks_fail_cleanly(self):
        with patch("sys.stderr", io.StringIO()) as stderr:
            self.assertEqual(frameworks_main(["scaffold", "no-such-framework"]), 2)
        self.assertIn("no-such-framework", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
