"""Verify CI selection, release packaging, and installer contracts."""

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest.mock import patch
import zipfile
from pathlib import Path

import yaml
from packaging.requirements import Requirement
from packaging.version import Version

import tomllib


OFFICIAL_EXTENSIONS = ("threadify",)
ROOT = Path(__file__).resolve().parents[2]


def load_yaml(relative_path: str):
    return yaml.safe_load((ROOT / relative_path).read_text(encoding="utf-8"))


def workflow_events(workflow):
    # PyYAML follows YAML 1.1 and may decode GitHub's `on` key as boolean true.
    return workflow.get("on", workflow.get(True))


def distribution_requirements(metadata: str) -> dict[str, str]:
    """Return normalized dependency constraints from wheel metadata."""
    requirements = {}
    for line in metadata.splitlines():
        if line.startswith("Requires-Dist: "):
            requirement = Requirement(line.removeprefix("Requires-Dist: "))
            requirements[requirement.name] = str(requirement.specifier)
    return requirements


def write_executable(path: Path, source: str):
    path.write_text(textwrap.dedent(source).lstrip(), encoding="utf-8")
    path.chmod(0o755)


def write_installer_fakes(directory: Path, version: str, checksum_newline: str = "\\n"):
    write_executable(
        directory / "uname",
        """
        #!/bin/sh
        case "$1" in
          -s) printf 'Darwin\\n' ;;
          -m) printf 'arm64\\n' ;;
        esac
        """,
    )
    write_executable(
        directory / "curl",
        f"""
        #!/bin/sh
        output=
        while [ "$#" -gt 0 ]; do
          if [ "$1" = "--output" ]; then shift; output=$1; fi
          shift
        done
        case "$output" in
          *checksums.txt) printf 'abc harnest_{version}_darwin_arm64.tar.gz{checksum_newline}' > "$output" ;;
          *) printf 'archive' > "$output" ;;
        esac
        """,
    )
    write_executable(
        directory / "shasum",
        """
        #!/bin/sh
        printf 'abc  %s\\n' "$3"
        """,
    )
    write_executable(
        directory / "sha256sum",
        """
        #!/bin/sh
        printf 'abc  %s\\n' "$1"
        """,
    )
    write_executable(
        directory / "tar",
        f"""
        #!/bin/sh
        destination=
        while [ "$#" -gt 0 ]; do
          if [ "$1" = "-C" ]; then shift; destination=$1; fi
          shift
        done
        printf '%s\\n' '#!/bin/sh' 'printf "harnest version {version}\\n"' > "$destination/harnest"
        """,
    )


class CISelectionTests(unittest.TestCase):
    """Exercise job selection against real Git history and GitHub event files."""

    def setUp(self):
        """Create an isolated repository with core and extension source files."""
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.git("init", "-b", "main")
        self.git("config", "user.name", "CI Test")
        self.git("config", "user.email", "ci-test@example.invalid")
        (self.root / "core.py").write_text("original\n")
        extension = self.root / "official-extensions/threadify/lib.py"
        extension.parent.mkdir(parents=True)
        extension.write_text("original\n")
        self.base = self.commit()

    def git(self, *args):
        """Run Git only within the disposable history used by this test."""
        return subprocess.run(
            ["git", *args], cwd=self.root, check=True,
            text=True, capture_output=True,
        ).stdout.strip()

    def commit(self):
        """Snapshot fixture changes and return the exact event revision."""
        self.git("add", ".")
        self.git("commit", "-m", "test: update CI fixture")
        return self.git("rev-parse", "HEAD")

    def select(self, event_name, event):
        """Invoke the same CLI as Actions and collect its actual job outputs."""
        event_path = self.root / "event.json"
        output_path = self.root / "outputs.txt"
        event_path.write_text(json.dumps(event))
        output_path.write_text("")
        result = subprocess.run(
            [sys.executable, str(ROOT / "scripts/ci_changes.py")],
            cwd=self.root, capture_output=True, text=True,
            env={**os.environ, "GITHUB_EVENT_NAME": event_name,
                 "GITHUB_EVENT_PATH": str(event_path),
                 "GITHUB_OUTPUT": str(output_path)},
        )
        return result, output_path.read_text()

    def test_pr_excludes_base_changes_but_push_includes_them(self):
        """A core change on main must not turn an extension-only PR into core CI."""
        self.git("checkout", "-b", "extension-change")
        (self.root / "official-extensions/threadify/lib.py").write_text("updated\n")
        head = self.commit()
        self.git("checkout", "main")
        (self.root / "core.py").write_text("updated base\n")
        base = self.commit()
        event = {"pull_request": {"base": {"sha": base}, "head": {"sha": head}}}
        result, output = self.select("pull_request", event)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "core=false\nextensions=true\n")
        result, output = self.select("push", {"before": base, "after": head})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "core=true\nextensions=true\n")

    def test_move_into_extension_keeps_core_deletion_checks(self):
        """Renames across ownership boundaries must validate both sides."""
        self.git("mv", "core.py", "official-extensions/threadify/moved.py")
        head = self.commit()
        result, output = self.select("push", {"before": self.base, "after": head})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "core=true\nextensions=true\n")

    def test_core_only_and_workflow_changes_select_expected_checks(self):
        """Ordinary core changes avoid extension builds; coordinator edits validate both."""
        (self.root / "core.py").write_text("updated\n")
        head = self.commit()
        result, output = self.select("push", {"before": self.base, "after": head})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "core=true\nextensions=false\n")
        coordinator = self.root / ".github/workflows/ci.yml"
        coordinator.parent.mkdir(parents=True)
        coordinator.write_text("updated\n")
        next_head = self.commit()
        result, output = self.select("push", {"before": head, "after": next_head})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "core=true\nextensions=true\n")

    def test_full_checks_and_invalid_baselines_fail_closed(self):
        """Manual/initial runs validate everything; bad history must fail selection."""
        for event_name, event in (
            ("workflow_dispatch", {}),
            ("push", {"before": "0" * 40, "after": self.base}),
        ):
            with self.subTest(event=event_name):
                result, output = self.select(event_name, event)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, "core=true\nextensions=true\n")
        for baseline in ("HEAD", "f" * 40):
            with self.subTest(baseline=baseline):
                result, output = self.select("push", {"before": baseline, "after": self.base})
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")


class ReleaseWorkflowTests(unittest.TestCase):
    def test_windows_release_verifies_archive_before_extracting_cli(self):
        """Reject missing, ambiguous, or mismatched checksums before creating executable files."""
        with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
            from package_windows_release import extract_cli
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            archive = root / "harnest_1.2.3_windows_amd64.zip"
            with zipfile.ZipFile(archive, "w") as package:
                package.writestr("harnest.exe", b"verified executable")
                package.writestr("../unrelated.txt", b"do not extract")
            checksum = hashlib.sha256(archive.read_bytes()).hexdigest()
            valid = f"{checksum}  {archive.name}"
            for manifest in ("", valid + "\n" + valid, f"{'0' * 64}  {archive.name}"):
                with self.subTest(manifest=manifest):
                    with self.assertRaisesRegex(ValueError, "Checksum verification failed"):
                        extract_cli(archive, manifest, root / "output")
                    self.assertFalse((root / "output").exists())
            cli = extract_cli(archive, valid, root / "output")
            self.assertEqual(cli.read_bytes(), b"verified executable")
            self.assertEqual(list(cli.parent.iterdir()), [cli])
            self.assertFalse((root / "unrelated.txt").exists())

    def test_windows_release_manifest_keeps_lf_line_endings(self):
        """Publish checksums.txt with LF endings so POSIX installers can match archive names."""
        with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
            import package_windows_release
        version = "1.2.3"
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary) / "out"
            zip_name = f"harnest_{version}_windows_amd64.zip"
            darwin_entry = f"{'a' * 64}  harnest_{version}_darwin_amd64.tar.gz"

            def fake_release_command(*args, repo):
                destination = Path(args[args.index("--dir") + 1])
                archive = destination / zip_name
                with zipfile.ZipFile(archive, "w") as package:
                    package.writestr("harnest.exe", b"cli")
                zip_entry = f"{hashlib.sha256(archive.read_bytes()).hexdigest()}  {zip_name}"
                # Simulate a manifest that already picked up CRLF on a previous run.
                (destination / "checksums.txt").write_bytes(
                    f"{darwin_entry}\r\n{zip_entry}\r\n".encode()
                )
                return ""

            def fake_build(cli, build_version, arch, destination):
                msi = destination / f"harnest_{build_version}_windows_{arch}.msi"
                msi.write_bytes(b"msi")
                return msi

            with patch.object(package_windows_release, "release_command", fake_release_command), \
                    patch.object(package_windows_release, "build", fake_build):
                package_windows_release.package_release("owner/repo", f"v{version}", output)

            manifest = (output / "checksums.txt").read_bytes()
            self.assertNotIn(b"\r", manifest)
            names = [line.split()[-1] for line in manifest.decode().splitlines()]
            self.assertEqual(
                names,
                [f"harnest_{version}_darwin_amd64.tar.gz", zip_name, f"harnest_{version}_windows_amd64.msi"],
            )

    def test_windows_installer_rejects_unrepresentable_versions(self):
        """Refuse MSI version truncation, which could silently permit an unintended downgrade."""
        with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
            from build_windows_installer import build
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for version in ("1.2.3rc1", "1.2.3.4", "256.1.0", "1.256.0", "1.2.65536"):
                with self.subTest(version=version), self.assertRaises(ValueError):
                    build(root / "absent.exe", version, "amd64", root / "out")
            self.assertFalse((root / "out").exists())


    def test_official_extensions_publish_with_trusted_publishing(self):
        """Share read-only validation while keeping publishing permissions isolated."""
        workflow = load_yaml(".github/workflows/publish-extensions.yml")
        events = workflow_events(workflow)
        validator = load_yaml(".github/workflows/validate-extensions.yml")
        build_job = validator["jobs"]["build"]
        scripts = "\n".join(step.get("run", "") for step in build_job["steps"])

        self.assertEqual(workflow["name"], "Publish Official Extensions")
        self.assertEqual(set(workflow["jobs"]), {"build", *(f"publish-{name}" for name in OFFICIAL_EXTENSIONS)})
        self.assertEqual(
            events["push"]["tags"],
            [f"harnest-extension-{slug}-v*" for slug in OFFICIAL_EXTENSIONS],
        )
        self.assertEqual(set(events), {"push", "workflow_dispatch"})
        self.assertEqual(set(events["push"]), {"tags"})
        self.assertEqual(set(workflow_events(validator)), {"workflow_call"})
        self.assertEqual(validator["permissions"], {"contents": "read"})
        self.assertEqual(
            workflow["jobs"]["build"]["uses"],
            "./.github/workflows/validate-extensions.yml",
        )
        self.assertEqual(
            events["workflow_dispatch"]["inputs"]["extension"]["options"],
            list(OFFICIAL_EXTENSIONS),
        )
        self.assertEqual(
            build_job["strategy"]["matrix"]["extension"],
            list(OFFICIAL_EXTENSIONS),
        )
        self.assertEqual(workflow["permissions"]["contents"], "read")
        self.assertNotIn("id-token", workflow["permissions"])
        expected_actions = {
            "actions/checkout": "d23441a48e516b6c34aea4fa41551a30e30af803",
            "actions/setup-python": "ece7cb06caefa5fff74198d8649806c4678c61a1",
            "actions/upload-artifact": "ea165f8d65b6e75b540449e92b4886f43607fa02",
            "actions/download-artifact": "634f93cb2916e3fdff6788551b99b062d0335ce0",
            "pypa/gh-action-pypi-publish": (
                "dc37677b2e1c63e2034f94d8a5b11f265b73ba33"
            ),
        }
        for job in [build_job, *workflow["jobs"].values()]:
            for step in job.get("steps", []):
                action = step.get("uses")
                if action is None:
                    continue
                repository, revision = action.split("@", 1)
                self.assertEqual(revision, expected_actions[repository])
        for slug in OFFICIAL_EXTENSIONS:
            publish_job = workflow["jobs"][f"publish-{slug}"]
            publish_step = next(
                step
                for step in publish_job["steps"]
                if step["name"] == "Publish extension to PyPI"
            )
            self.assertEqual(publish_job["permissions"]["id-token"], "write")
            self.assertEqual(publish_job["needs"], "build")
            self.assertEqual(publish_job["environment"], "pypi")
            self.assertIn(f"harnest-extension-{slug}-v", publish_job["if"])
            self.assertTrue(
                publish_step["uses"].startswith(
                    "pypa/gh-action-pypi-publish@dc37677"
                )
            )
            self.assertNotIn("password", publish_step.get("with", {}))
            self.assertTrue(publish_step["with"]["skip-existing"])
        self.assertIn('GITHUB_REF}" != "refs/heads/main', scripts)
        self.assertIn('tag_version}" != "${project_version}', scripts)
        self.assertIn(
            'git merge-base --is-ancestor "${GITHUB_SHA}" "origin/main"',
            scripts,
        )
        checkout = build_job["steps"][0]
        self.assertEqual(checkout["with"]["fetch-depth"], 0)
        self.assertFalse(checkout["with"]["persist-credentials"])
        self.assertIn("official-extensions/${EXTENSION}", scripts)
        self.assertIn("pip install --no-deps dist/*.whl", scripts)
        self.assertIn("distribution.files", scripts)
        self.assertIn("entries[0].load()", scripts)
        self.assertIn("official-extensions/threadify/_tests", scripts)
        self.assertIn("check_python_complexity.py --max 10", scripts)

    def test_official_extension_wheels_expose_verified_entry_points(self):
        expected_modules = {
            "threadify": {"lib/py.typed", "lib/telemetry.py", "lib/exporter.py", "lib/filtering.py"},
        }
        expected_requirements = {
            "threadify": {"harnest": "<1,>=0.3.1", "threadify-sdk": "<0.7,>=0.6.0"},
        }
        for slug in OFFICIAL_EXTENSIONS:
            with (
                self.subTest(extension=slug),
                tempfile.TemporaryDirectory() as temporary,
            ):
                temporary_root = Path(temporary)
                source = temporary_root / slug
                distribution = temporary_root / "dist"
                shutil.copytree(ROOT / "official-extensions" / slug, source)
                result = subprocess.run(
                    [
                        sys.executable,
                        "-m",
                        "build",
                        "--wheel",
                        "--no-isolation",
                        "--outdir",
                        str(distribution),
                        str(source),
                    ],
                    capture_output=True,
                    text=True,
                    check=False,
                )

                self.assertEqual(result.returncode, 0, result.stderr)
                wheel = next(distribution.glob("*.whl"))
                package = f"harnest_extension_{slug}"
                with zipfile.ZipFile(wheel) as archive:
                    names = archive.namelist()
                    entry_points_path = next(
                        name
                        for name in names
                        if name.endswith(".dist-info/entry_points.txt")
                    )
                    metadata_path = next(
                        name
                        for name in names
                        if name.endswith(".dist-info/METADATA")
                    )
                    entry_points = archive.read(entry_points_path).decode("utf-8")
                    readme = archive.read(f"{package}/README.md").decode("utf-8")
                    metadata = archive.read(metadata_path).decode("utf-8")

                self.assertIn(f"{package}/extension.py", names)
                self.assertIn(f"{package}/extension.yaml", names)
                self.assertIn(f"{package}/README.md", names)
                self.assertTrue(
                    {
                        f"{package}/{relative}"
                        for relative in expected_modules[slug]
                    }.issubset(names)
                )
                self.assertFalse(
                    any(
                        "/_tests/" in name
                        or "/_scripts/" in name
                        or "__pycache__" in name
                        for name in names
                    )
                )
                self.assertIn("Harnest Extension", readme)
                self.assertIn("not an Agent Plugin", readme)
                self.assertIn("Description-Content-Type: text/markdown", metadata)
                self.assertIn("not an Agent Plugin", metadata)
                self.assertEqual(
                    distribution_requirements(metadata),
                    expected_requirements[slug],
                )
                self.assertIn("[harnest.extensions]", entry_points)
                self.assertIn(
                    f"{slug} = {package}.extension:extension", entry_points
                )

    def test_official_extension_harnest_version_bounds(self):
        """Require the reset runtime and exclude the first stable major until reviewed."""
        projects = [ROOT / "official-extensions" / slug for slug in OFFICIAL_EXTENSIONS]
        for folder in projects:
            slug = folder.name
            project = tomllib.loads((folder / "pyproject.toml").read_text())
            requirements = [Requirement(value) for value in project["project"]["dependencies"]]
            bounds = next(item.specifier for item in requirements if item.name == "harnest")
            for version, allowed in (("0.3.0", False), ("0.3.1", True), ("0.4.0", True), ("1.0.0", False), ("2.9.0", False)):
                with self.subTest(extension=slug, version=version):
                    self.assertEqual(bounds.contains(version), allowed)

    def test_official_extension_projects_have_local_build_backends_and_readmes(self):
        project = tomllib.loads((ROOT / "pyproject.toml").read_text("utf-8"))
        quality_requirements = set(
            project["project"]["optional-dependencies"]["quality"]
        )
        for slug in OFFICIAL_EXTENSIONS:
            with self.subTest(extension=slug):
                root = ROOT / "official-extensions" / slug
                extension = tomllib.loads(
                    (root / "pyproject.toml").read_text("utf-8")
                )
                manifest = yaml.safe_load(
                    (root / "extension.yaml").read_text("utf-8")
                )
                readme = (root / "README.md").read_text("utf-8")
                documentation = (
                    f"https://usefused.com/docs/harnest/build/extensions/official/{slug}"
                )

                self.assertEqual(extension["project"]["readme"], "README.md")
                self.assertEqual(
                    extension["project"]["version"],
                    manifest["metadata"]["version"],
                )
                self.assertEqual(
                    extension["project"]["urls"]["Documentation"], documentation
                )
                self.assertIn(
                    "README.md",
                    extension["tool"]["setuptools"]["package-data"][
                        f"harnest_extension_{slug}"
                    ],
                )
                self.assertTrue(
                    set(extension["build-system"]["requires"]).issubset(
                        quality_requirements
                    )
                )
                self.assertIn("## Table of contents", readme)
                self.assertIn(documentation, readme)
                self.assertIn("https://github.com/Usefused/harnest", readme)

    def test_ci_coordinates_one_cancellable_branch_pipeline(self):
        """Run single-version quality and Linux smoke checks on push/PR while keeping broader matrices scheduled."""
        workflow = load_yaml(".github/workflows/ci.yml")
        quality_job = workflow["jobs"]["quality"]
        quality_step = next(
            step for step in quality_job["steps"] if step["name"] == "Run quality gates"
        )
        python_step = next(
            step for step in quality_job["steps"] if step["name"] == "Set up Python"
        )

        events = workflow_events(workflow)
        self.assertEqual(set(events), {"pull_request", "push", "workflow_dispatch"})
        self.assertEqual(events["push"], {"branches": ["main"]})
        self.assertTrue(workflow["concurrency"]["cancel-in-progress"])
        self.assertIn("github.head_ref || github.ref_name", workflow["concurrency"]["group"])
        self.assertIn("head.repo.full_name", workflow["concurrency"]["group"])
        # All Python workers and the independent checks must use the same change filter.
        for name, output in (
            ("quality", "core"), ("python-tests", "core"), ("studio-release", "core"),
            ("extensions", "extensions"),
        ):
            job = workflow["jobs"][name]
            self.assertEqual(job["needs"], "changes")
            self.assertEqual(job["if"], f"needs.changes.outputs.{output} == 'true'")
        self.assertNotIn("framework-compatibility", workflow["jobs"])
        self.assertEqual(
            workflow["jobs"]["extensions"]["uses"],
            "./.github/workflows/validate-extensions.yml",
        )
        self.assertNotIn("strategy", quality_job)
        self.assertEqual(python_step["with"]["python-version"], "3.14")
        self.assertEqual(quality_step["run"], "make quality-checks PYTHON=python")
        workers = workflow["jobs"]["python-tests"]
        self.assertEqual(workers["strategy"]["matrix"]["shard"], [1, 2, 3, 4])
        self.assertEqual(set(workers["services"]), {"postgres", "redis"})
        self.assertEqual(workers["steps"][-1]["run"],
                         "python scripts/run_python_tests.py all --shard ${{ matrix.shard }} 4")
        self.assertNotIn("if", quality_step)
        makefile = (ROOT / "Makefile").read_text()
        self.assertIn("quality: test-python quality-checks", makefile)
        checks = makefile.partition("quality-checks:")[2].splitlines()[0].split()
        self.assertIn("studio-tests", checks)
        self.assertIn("test-go", checks)
        self.assertIn("node --test studio/tests/*.test.mjs", makefile)
        self.assertNotIn("release-tag", workflow["jobs"])
        self.assertEqual(workflow["permissions"]["contents"], "read")

    def test_compatibility_runs_on_schedule_without_blocking_every_push(self):
        """Keep the full Python/framework compatibility matrix on nightly scheduled and manual runs."""
        workflow = load_yaml(".github/workflows/framework-compatibility.yml")
        self.assertEqual(
            set(workflow_events(workflow)), {"workflow_call", "workflow_dispatch", "schedule"}
        )
        self.assertTrue(workflow["concurrency"]["cancel-in-progress"])
        caller = load_yaml(".github/workflows/ci.yml")
        self.assertNotEqual(workflow["concurrency"]["group"], caller["concurrency"]["group"])
        self.assertNotIn("framework-compatibility", caller["jobs"])
        inputs = workflow_events(workflow)["workflow_call"]["inputs"]
        self.assertEqual(inputs["matrix"], {
            "description": "Optional compatibility matrix for the calling CI workflow",
            "type": "string", "default": "",
        })
        matrix = workflow["jobs"]["contracts"]["strategy"]["matrix"]
        fallback = re.fullmatch(r"\$\{\{ fromJSON\(inputs.matrix \|\| '(.*)'\) \}\}", matrix)
        self.assertIsNotNone(fallback)
        self.assertEqual(json.loads(fallback[1]), {
            "python": ["3.11", "3.14"], "resolution": ["locked", "minimum", "latest"],
        })
        self.assertNotIn("docker", str(workflow["jobs"]["contracts"]["steps"]))

    def test_ci_example_test_withholds_external_credentials(self):
        """Keep the default example lane offline even on credentialed runners."""

        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        command = makefile.partition("example-test:\n")[2].splitlines()[0]

        self.assertIn("OPENAI_API_KEY=", command)
        self.assertNotIn("OLLAMA_API_KEY", command)
        self.assertIn("KNOWLEDGE_MCP_TOKEN=", command)
        self.assertIn("OPENAI_BASE_URL=$(OPENAI_BASE_URL)", command)
        self.assertIn("OPENAI_MODEL=$(OPENAI_MODEL)", command)
        self.assertNotIn("--smoke", command)
        self.assertNotIn("--evals", command)

    def test_release_please_runs_after_successful_main_ci(self):
        """Keep release follow-up steps guarded, use GITHUB_TOKEN, and chain packaging via workflow_call."""
        workflow = load_yaml(".github/workflows/release-please.yml")
        events = workflow_events(workflow)
        release_job = workflow["jobs"]["release-please"]
        package_job = workflow["jobs"]["package-release"]
        release_step = next(
            step
            for step in release_job["steps"]
            if step["name"] == "Propose or create release"
        )
        checkout_step = next(
            step
            for step in release_job["steps"]
            if step["name"] == "Check out release proposal"
        )
        finalize_step = next(
            step
            for step in release_job["steps"]
            if step["name"] == "Mark authored changelog notes with the proposed release"
        )

        self.assertEqual(workflow["name"], "Prepare Release")
        self.assertEqual(set(events), {"workflow_call", "workflow_dispatch"})
        self.assertIn("github.ref == 'refs/heads/main'", release_job["if"])
        self.assertTrue(workflow["concurrency"]["cancel-in-progress"])
        self.assertEqual(
            release_step["uses"],
            "googleapis/release-please-action@"
            "5c625bfb5d1ff62eadeeb3772007f7f66fdcf071",
        )
        self.assertEqual(
            checkout_step["uses"],
            "actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803",
        )
        self.assertEqual(workflow["permissions"]["issues"], "write")
        self.assertEqual(
            release_step["with"]["token"],
            "${{ secrets.GITHUB_TOKEN }}",
        )
        self.assertEqual(
            checkout_step["with"]["ref"],
            "${{ fromJSON(steps.release.outputs.pr || '{}').headBranchName }}",
        )
        self.assertEqual(
            checkout_step["with"]["token"],
            "${{ secrets.GITHUB_TOKEN }}",
        )
        self.assertEqual(
            finalize_step["env"]["RELEASE_BRANCH"], checkout_step["with"]["ref"]
        )
        for step in (checkout_step, finalize_step):
            self.assertEqual(step["if"], "${{ steps.release.outputs.prs_created == 'true' }}")
        self.assertIn("scripts/finalize_release_changelog.py", finalize_step["run"])
        self.assertIn('git push origin "HEAD:${RELEASE_BRANCH}"', finalize_step["run"])
        self.assertEqual(tuple(workflow["jobs"]), ("release-please", "package-release"))
        self.assertEqual(package_job["needs"], "release-please")
        self.assertEqual(
            package_job["if"],
            "${{ needs.release-please.outputs.release_created == 'true' }}",
        )
        self.assertEqual(package_job["uses"], "./.github/workflows/release.yml")
        self.assertEqual(
            package_job["with"],
            {
                "tag_name": "${{ needs.release-please.outputs.tag_name }}",
                "release_sha": "${{ needs.release-please.outputs.sha }}",
            },
        )

    def test_release_preparation_requires_successful_main_validation(self):
        """Never prepare releases from failed, cancelled, or skipped core checks."""
        caller = load_yaml(".github/workflows/ci.yml")["jobs"]["prepare-release"]
        self.assertEqual(caller["uses"], "./.github/workflows/release-please.yml")
        self.assertEqual(set(caller["needs"]), {
            "python-tests", "quality", "studio-release", "extensions",
        })
        self.assertIn("!cancelled()", caller["if"])
        self.assertIn("github.event_name == 'push'", caller["if"])
        self.assertIn("github.ref == 'refs/heads/main'", caller["if"])
        # Core quality and Linux native smoke gates must both succeed before Release Please runs.
        for name in ("python-tests", "quality", "studio-release"):
            self.assertIn(f"needs.{name}.result == 'success'", caller["if"])
        self.assertIn("needs.extensions.result == 'success'", caller["if"])
        self.assertIn("needs.extensions.result == 'skipped'", caller["if"])

    def test_release_please_updates_both_source_versions(self):
        config = json.loads((ROOT / "release-please-config.json").read_text())
        manifest = json.loads(
            (ROOT / ".release-please-manifest.json").read_text()
        )
        package = config["packages"]["."]
        compatibility = (ROOT / "src/harnest/compatibility.py").read_text()

        self.assertEqual(package["release-type"], "python")
        self.assertTrue(package["bump-minor-pre-major"])
        self.assertTrue(package["bump-patch-for-minor-pre-major"])
        self.assertFalse(package["include-component-in-tag"])
        self.assertTrue(package["include-v-in-tag"])
        self.assertIn(
            {"type": "generic", "path": "src/harnest/compatibility.py"},
            package["extra-files"],
        )
        self.assertIn("x-release-please-version", compatibility)
        self.assertEqual(tuple(manifest), (".",))
        project_version = tomllib.loads((ROOT / "pyproject.toml").read_text())[
            "project"
        ]["version"]
        # The bootstrap manifest may lead the stale source once; the generated
        # release PR brings both forward to the same reviewed version.
        self.assertGreaterEqual(Version(manifest["."]), Version(project_version))

    def test_packaging_verifies_release_please_tag_and_source_versions(self):
        workflow = load_yaml(".github/workflows/release.yml")
        events = workflow_events(workflow)
        release_job = workflow["jobs"]["goreleaser"]
        scripts = "\n".join(step.get("run", "") for step in release_job["steps"])

        self.assertEqual(events["release"]["types"], ["published"])
        self.assertTrue(events["workflow_call"]["inputs"]["tag_name"]["required"])
        self.assertTrue(events["workflow_call"]["inputs"]["release_sha"]["required"])
        self.assertTrue(
            events["workflow_dispatch"]["inputs"]["release_sha"]["required"]
        )
        self.assertEqual(
            release_job["env"]["RELEASE_TAG"],
            "${{ github.event.release.tag_name || inputs.tag_name }}",
        )
        self.assertIn('tagged_sha=$(git rev-list -n 1 "${RELEASE_TAG}")', scripts)
        self.assertIn(
            "git fetch --no-tags origin main:refs/remotes/origin/main", scripts
        )
        self.assertIn(
            '"${GITHUB_EVENT_NAME}" = "workflow_dispatch"', scripts
        )
        self.assertIn(
            'git merge-base --is-ancestor "${tagged_sha}" "origin/main"',
            scripts,
        )
        self.assertIn('pathlib.Path("pyproject.toml")', scripts)
        self.assertIn("src/harnest/compatibility.py", scripts)
        self.assertIn(
            'scripts/finalize_release_changelog.py --version "${tag_version}" --check',
            scripts,
        )
        self.assertIn('gh release view "${RELEASE_TAG}"', scripts)
        self.assertNotIn("git tag --annotate", scripts)
        self.assertNotIn("git push origin", scripts)
        expected_actions = {
            "actions/checkout": "d23441a48e516b6c34aea4fa41551a30e30af803",
            "actions/setup-go": "924ae3a1cded613372ab5595356fb5720e22ba16",
            "actions/setup-python": "ece7cb06caefa5fff74198d8649806c4678c61a1",
            "goreleaser/goreleaser-action": (
                "f06c13b6b1a9625abc9e6e439d9c05a8f2190e94"
            ),
        }
        for step in release_job["steps"]:
            action = step.get("uses")
            if action is None:
                continue
            repository, revision = action.split("@", 1)
            self.assertEqual(revision, expected_actions[repository])

    def test_native_executables_run_linux_in_ci_and_all_platforms_on_schedule(self):
        """Keep fast Linux smoke coverage on push/PR and run macOS/Windows coverage nightly."""
        caller = load_yaml(".github/workflows/ci.yml")["jobs"]["studio-release"]
        self.assertEqual(caller["uses"], "./.github/workflows/native-release.yml")
        self.assertEqual(json.loads(caller["with"]["platforms"]), ["ubuntu-latest"])
        workflow = load_yaml(".github/workflows/native-release.yml")
        events = workflow_events(workflow)
        self.assertEqual(set(events), {"workflow_call", "workflow_dispatch", "schedule"})
        self.assertEqual(events["schedule"], [{"cron": "41 6 * * *"}])
        self.assertFalse(events["workflow_dispatch"]["inputs"]["arm64"]["default"])
        job = workflow["jobs"]["smoke"]
        matrix = job["strategy"]["matrix"]["os"]
        self.assertIn("inputs.platforms", matrix)
        platforms = [json.loads(value) for value in re.findall(r"'(\[.*?\])'", matrix)]
        self.assertEqual(platforms, [["macos-15"], ["ubuntu-latest", "macos-15-intel", "macos-15", "windows-latest"]])
        scripts = "\n".join(step.get("run", "") for step in job["steps"])
        self.assertIn('scripts/prepare_agent_launchers.py --target "$(go env GOOS)-$(go env GOARCH)"', scripts)
        self.assertIn("go test ./internal/agentpack ./cmd/harnest-agent", scripts)
        self.assertIn("scripts/smoke_agent_executable.py --cli", scripts)
        self.assertNotIn("node --test", scripts)
        self.assertFalse(any(step.get("uses", "").startswith("actions/setup-node@") for step in job["steps"]))

    @unittest.skipUnless(shutil.which("go"), "Go is required to build native launchers")
    def test_native_smoke_builds_only_the_selected_launcher(self):
        """A native build emits one target's pack launcher and offline build inputs."""
        platform = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], text=True).splitlines()
        with tempfile.TemporaryDirectory() as directory:
            destination = Path(directory)
            result = subprocess.run(
                [sys.executable, str(ROOT / "scripts/prepare_agent_launchers.py"),
                 "--target", "-".join(platform), "--output-directory", directory],
                capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual([path.name for path in destination.iterdir()], ["agent_" + "_".join(platform)])
            suffix = ".exe" if platform[0] == "windows" else ""
            with zipfile.ZipFile(next(destination.iterdir())) as bundle:
                for name in ("pack", "compile" + suffix, "link" + suffix):
                    self.assertGreater(bundle.getinfo(name).file_size, 1000)
                packages = json.loads(bundle.read("packages.json"))
                self.assertTrue(any(item.get("files") for item in packages))
                self.assertTrue(any(item["object"] in bundle.namelist() for item in packages))

    def test_goreleaser_embeds_the_versioned_wheel_before_go_build(self):
        """Release builds carry the resolver, native agent launcher, and matching wheel."""
        config = load_yaml(".goreleaser.yaml")
        uv_hook = config["before"]["hooks"][1]
        launcher_hook = config["before"]["hooks"][2]
        wheel_hook = config["before"]["hooks"][3]

        self.assertEqual(uv_hook, "python3 scripts/prepare_uv_assets.py")
        self.assertEqual(launcher_hook, "python3 scripts/prepare_agent_launchers.py")
        self.assertEqual(
            wheel_hook,
            "python3 scripts/build_runtime_wheel.py --version {{ .Version }} "
            "{{ if .IsSnapshot }}--allow-version-override{{ end }} "
            "--outdir internal/runtimewheel/assets",
        )
        self.assertEqual(config["release"]["mode"], "keep-existing")
        self.assertEqual(
            config["release"]["extra_files"],
            [{"glob": "internal/runtimewheel/assets/harnest*.whl"}],
        )
        self.assertEqual(
            config["checksum"]["extra_files"],
            [{"glob": "internal/runtimewheel/assets/harnest*.whl"}],
        )
        self.assertNotIn("github", config["release"])
        self.assertEqual(config["archives"][0]["ids"], ["harnest"])
        self.assertEqual(config["builds"][0]["tags"], ["harnest_release"])
        self.assertEqual(
            config["archives"][0]["files"],
            ["LICENSE", "THIRD_PARTY_NOTICES.md", "licenses/uv-LICENSE-MIT", "README.md"],
        )
        self.assertEqual(config["snapshot"]["version_template"], "{{ incpatch .Version }}.dev0")

    def test_release_checkout_discards_stale_repository_targets(self):
        workflow = load_yaml(".github/workflows/release.yml")
        release_job = workflow["jobs"]["goreleaser"]
        target_step = next(
            step
            for step in release_job["steps"]
            if step["name"] == "Target the current repository"
        )

        self.assertEqual(
            target_step["env"]["CURRENT_REPOSITORY"],
            "${{ github.repository }}",
        )
        self.assertIn("git remote set-url origin", target_step["run"])
        self.assertIn("re.subn(", target_step["run"])

    def test_snapshot_wheel_uses_the_explicit_build_version(self):
        """Release staging carries the matching runtime and bundled providers."""

        snapshot_version = "9.8.7.dev0"
        with tempfile.TemporaryDirectory() as temporary:
            result = subprocess.run(
                [
                    sys.executable,
                    str(ROOT / "scripts/build_runtime_wheel.py"),
                    "--version",
                    snapshot_version,
                    "--outdir",
                    temporary,
                    "--allow-version-override",
                    "--no-isolation",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            wheel = next(Path(temporary).glob("harnest-*.whl"))
            with zipfile.ZipFile(wheel) as archive:
                archived_paths = set(archive.namelist())
                self.assertFalse(any(name.startswith("harnest/_playground/") for name in archived_paths))
                self._assert_extension_stubs(archive, archived_paths)
                metadata_path = next(
                    name for name in archive.namelist() if name.endswith(".dist-info/METADATA")
                )
                metadata_text = archive.read(metadata_path).decode("utf-8")
                assistant = json.loads(archive.read("harnest_builder/_assistant/harnest-manifest.json"))
            self._assert_adapter_wheels(wheel, snapshot_version)
            self._assert_bundled_provider_imports(wheel)
            self._assert_runtime_sdk_split(wheel, snapshot_version)

        self.assertIn(f"Version: {snapshot_version}\n", metadata_text)
        self.assertIn("Classifier: Typing :: Typed\n", metadata_text)
        self.assertIn("harnest/py.typed", archived_paths)
        self._assert_studio_bundle(archived_paths, assistant, snapshot_version, metadata_text)
        for package in ("harnest_postgres", "harnest_redis"):
            self.assertIn(f"{package}/__init__.py", archived_paths)
            self.assertIn(f"{package}/py.typed", archived_paths)
        requirements = distribution_requirements(metadata_text)
        self.assertEqual(requirements["anyio"], "<5,>=4.5")
        # Keep the staged wheel aligned with the reviewed LiteLLM security pin.
        self.assertEqual(requirements["litellm"], "==1.110.2")
        self.assertNotIn("harnest-postgres", requirements)
        self.assertNotIn("harnest-redis", requirements)
        for dependency in ("threadify-sdk", "harnest-fused", "harnest-threadify"):
            self.assertNotIn(dependency, requirements)

    def _assert_extension_stubs(self, archive: zipfile.ZipFile, paths: set[str]) -> None:
        """Ship editor support for the official catalog without bundling agent packages."""
        stubs = {path for path in paths if path.startswith("harnest/extensions/") and path.endswith(".pyi")}
        self.assertEqual(stubs, {f"harnest/extensions/{name}.pyi" for name in OFFICIAL_EXTENSIONS})
        for path in stubs:
            compile(archive.read(path), path, "exec")
            self.assertNotIn(str(Path(path).with_suffix(".py")), paths)
        self.assertNotIn("harnest/extensions/fused.py", paths)
        self.assertFalse(any(path.startswith(("harnest_fused/", "harnest_threadify/", "harnest_extension_")) for path in paths))

    def _assert_studio_bundle(self, archived_paths, assistant, snapshot_version, metadata_text):
        """Verify release assets, compiled version identity, and the assistant framework pin."""
        self.assertIn("harnest_builder/__main__.py", archived_paths)
        self.assertIn("harnest_builder/py.typed", archived_paths)
        self.assertIn("harnest_builder/ui_sdk/index.d.ts", archived_paths)
        self.assertIn("harnest_builder/ui_sdk/package.json", archived_paths)
        self.assertIn("harnest_builder/ui_packs/default/assets/appearance.js", archived_paths)
        self.assertIn("harnest_builder/_assistant/__main__.py", archived_paths)
        self.assertNotIn("harnest_builder/assistant_source/agent.py", archived_paths)
        self.assertEqual(assistant["harnestVersion"], snapshot_version)
        studio_pin = Requirement(next(line.removeprefix("Requires-Dist: ") for line in metadata_text.splitlines()
                                       if line.startswith("Requires-Dist: google-adk==") and "studio" in line))
        self.assertEqual(str(studio_pin.specifier), "==" + assistant["framework"]["version"])
        self.assertTrue(studio_pin.marker.evaluate({"extra": "studio"}))

    def _assert_adapter_wheels(self, wheel: Path, version: str) -> None:
        """Require disjoint file ownership, declared provider constraints and exact snapshot pins."""
        with zipfile.ZipFile(wheel) as sdk:
            manifest = json.loads(sdk.read("harnest/frameworks/wheels.json"))
            owned = set(sdk.namelist())
            requirements = distribution_requirements(sdk.read(f"harnest-{version}.dist-info/METADATA").decode())
            specs = [json.loads(sdk.read(path)) for path in owned if path.endswith("/framework.json")]
        self.assertEqual(len(manifest), len(specs))
        self.assertGreater(len(specs), 0)
        for spec in specs:
            name = "harnest-" + spec["install_extra"]
            filename = f"{name.replace('-', '_')}-{version}-py3-none-any.whl"
            companion = wheel.parent / filename
            self.assertEqual(manifest[filename], hashlib.sha256(companion.read_bytes()).hexdigest())
            self.assertEqual(requirements[name], "==" + version)
            with zipfile.ZipFile(companion) as adapter:
                self.assertTrue(owned.isdisjoint(adapter.namelist()))
                self.assertIn(f"harnest/frameworks/{spec['name']}/adapter.py", adapter.namelist())
                owned.update(adapter.namelist())
                metadata = next(path for path in adapter.namelist() if path.endswith(".dist-info/METADATA"))
                dependencies = distribution_requirements(adapter.read(metadata).decode())
            self.assertEqual(dependencies["harnest"], "==" + version)
            for value in spec["requirements"] + spec.get("mcp_requirements", []):
                requirement = Requirement(value)
                self.assertEqual(dependencies[requirement.name], str(requirement.specifier))

    def _assert_runtime_sdk_split(self, wheel: Path, version: str) -> None:
        """Exercise the native pack probe against a real wheel and verify the compiler handoff."""
        packages = wheel.parent / "packages"
        compiler = wheel.parent / "pack/compiler"
        with zipfile.ZipFile(wheel) as archive:
            archive.extractall(packages)
        probe = ROOT / "internal/pysource/files/probes/runtime_pack.py"
        result = subprocess.run([sys.executable, "-I", "-B", probe, packages, compiler],
                                capture_output=True, text=True, check=True)
        self.assertEqual(json.loads(result.stdout), version)
        package = packages / "harnest"
        self.assertFalse((package / "_unit_sdk").exists())
        self.assertEqual(set(json.loads((package / "_unit_sdk.json").read_text())), {"go", "node"})
        sync = (
            "import sys; sys.path.insert(0, sys.argv[1]); from pathlib import Path; "
            "from harnest.compiled_units import sync_libraries; sync_libraries(Path(sys.argv[2]))"
        )
        args = [sys.executable, "-I", "-B", "-c", sync, packages, wheel.parent / "agent"]
        env = dict(os.environ, HARNEST_UNIT_SDK_DIR=str(compiler))
        subprocess.run(args, env=env, check=True, capture_output=True)
        (compiler / "node/index.js").write_text("modified")
        rejected = subprocess.run(args, env=env, capture_output=True, text=True)
        self.assertNotEqual(rejected.returncode, 0)
        self.assertIn("does not match the runtime pack", rejected.stderr)

    def _assert_bundled_provider_imports(self, wheel: Path) -> None:
        """Import providers from the built artifact, not editable source paths."""

        script = textwrap.dedent("""
            import sys
            sys.path.insert(0, sys.argv[1])
            from harnest.frameworks import registry
            from harnest.frameworks.base import FrameworkDependencyError
            from harnest.agent import Agent
            assert Agent(name="demo", model="local")
            assert not list(registry.iter_probe_adapters())
            for name in registry.default_adapter_names():
                try:
                    registry.get_framework(name)
                except FrameworkDependencyError as error:
                    assert f"harnest[{name}]" in str(error)
                else:
                    raise AssertionError(f"unexpected adapter in SDK wheel: {name}")
            import harnest_postgres
            import harnest_redis
            from harnest.durability import LeasedDurabilityStore
            from harnest.playground import playground_available
            assert not playground_available(), 'production wheel must not contain the agent playground'
            for module in (harnest_postgres, harnest_redis):
                assert module.__file__.startswith(sys.argv[1]), module.__file__
            postgres = harnest_postgres.PostgresStore('postgresql://not-connected')
            redis = harnest_redis.RedisStore('redis://not-connected')
            for store in (postgres, redis):
                assert isinstance(store, LeasedDurabilityStore)
            # Provider construction must not load/connect optional DB drivers.
            assert 'asyncpg' not in sys.modules
            assert 'redis.asyncio' not in sys.modules
        """)
        result = subprocess.run(
            [sys.executable, "-I", "-c", script, str(wheel)],
            cwd=wheel.parent, capture_output=True, text=True, check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_release_wheel_rejects_a_version_not_in_source(self):
        with tempfile.TemporaryDirectory() as temporary:
            result = subprocess.run(
                [
                    sys.executable,
                    str(ROOT / "scripts/build_runtime_wheel.py"),
                    "--version",
                    "9.8.7",
                    "--outdir",
                    temporary,
                    "--no-isolation",
                ],
                capture_output=True,
                text=True,
                check=False,
            )

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not match source", result.stderr)

    def test_no_studio_wheel_skips_studio_bundle(self) -> None:
        """The --no-studio flag parses cleanly and builds a standalone runtime wheel without Studio."""
        with patch.object(sys, "path", [str(ROOT / "scripts"), *sys.path]):
            import build_runtime_wheel

        default_args = build_runtime_wheel.parse_arguments(
            ["--version", "9.8.7.dev0", "--outdir", "/tmp/out"]
        )
        self.assertFalse(default_args.no_studio)
        standalone_args = build_runtime_wheel.parse_arguments(
            ["--version", "9.8.7.dev0", "--outdir", "/tmp/out", "--no-studio"]
        )
        self.assertTrue(standalone_args.no_studio)

        snapshot_version = "9.8.7.dev0"
        with tempfile.TemporaryDirectory() as temporary:
            result = subprocess.run(
                [
                    sys.executable,
                    str(ROOT / "scripts/build_runtime_wheel.py"),
                    "--version",
                    snapshot_version,
                    "--outdir",
                    temporary,
                    "--allow-version-override",
                    "--no-isolation",
                    "--no-studio",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            wheel = next(Path(temporary).glob("harnest-*.whl"))
            with zipfile.ZipFile(wheel) as archive:
                archived_paths = set(archive.namelist())
        self.assertIn("harnest/__init__.py", archived_paths)
        self.assertIn("harnest/units.py", archived_paths)
        self.assertFalse(any(name.startswith("harnest_builder/") for name in archived_paths))

    def test_goreleaser_changelog_omits_commit_identity(self):
        config = load_yaml(".goreleaser.yaml")

        # Release notes should describe changes without exposing implementation IDs.
        self.assertEqual(config["changelog"]["format"], "{{ .Message }}")

    def test_installer_bootstraps_the_runtime_from_the_binary(self):
        installer = (ROOT / "install.sh").read_text(encoding="utf-8")
        readme = (ROOT / "README.md").read_text(encoding="utf-8")

        self.assertIn("repo=${HARNEST_REPO:-Usefused/harnest}", installer)
        self.assertIn('"${extract_directory}/harnest" runtime install', installer)
        self.assertIn('[ -n "${HARNEST_BOOTSTRAP_PYTHON:-}" ]', installer)
        self.assertNotIn("HARNEST_BOOTSTRAP_PYTHON:-python3", installer)
        self.assertNotIn("python/harnest-", installer)
        self.assertIn("Warning: harnest currently resolves to", installer)
        self.assertIn("is_legacy_python_launcher", installer)
        self.assertIn("install_directory=$existing_directory", installer)
        self.assertIn("replaced the legacy Python launcher", installer)
        self.assertIn("harnest init my-agent --framework adk", installer)
        self.assertNotIn("harnest env sync .", installer)
        self.assertNotIn("%s init my-agent", installer)
        self.assertIn("managed internally by Harnest", installer)
        self.assertIn("does not require a preinstalled Python", readme)

    def test_python_wheel_does_not_publish_the_native_cli_name(self):
        project = (ROOT / "pyproject.toml").read_text(encoding="utf-8")

        # The Go binary owns `harnest`; the bundled wheel is an internal runtime.
        self.assertNotIn("[project.scripts]", project)

    def test_optional_runtime_extras_are_isolated_from_minimal_framework_installs(self):
        """Minimal framework extras omit optional store drivers, protocol SDKs, and OTel."""

        parsed = tomllib.loads((ROOT / "pyproject.toml").read_text(encoding="utf-8"))
        core_dependencies = parsed["project"]["dependencies"]
        extras = parsed["project"]["optional-dependencies"]

        def has_prefix(requirements: list[str], prefix: str) -> bool:
            """Report whether any requirement string starts with the given distribution prefix."""

            return any(value.startswith(prefix) for value in requirements)

        # Core dependencies must not unconditionally pull optional protocol or telemetry stacks.
        for package in ("a2a-sdk", "croniter", "opentelemetry-", "asyncpg", "redis",
                        "litellm", "fastapi", "uvicorn", "jsonschema", "google-adk", "langgraph", "harnest-"):
            self.assertFalse(
                has_prefix(core_dependencies, package),
                f"unexpected core dependency prefix {package}",
            )

        # Default framework extras stay lean; store drivers live in their own extras.
        for extra in ("adk", "langgraph"):
            self.assertFalse(has_prefix(extras[extra], "asyncpg"))
            self.assertFalse(has_prefix(extras[extra], "redis"))

        # Dedicated extras carry each optional stack and are aggregated by the all extra.
        expected = {
            "postgres": "asyncpg",
            "redis": "redis",
            "a2a": "a2a-sdk",
            "cron": "croniter",
            "telemetry": "opentelemetry-sdk",
        }
        for extra, prefix in expected.items():
            self.assertTrue(has_prefix(extras[extra], prefix))
        self.assertIn("harnest[a2a,cron,telemetry,postgres,redis]", extras["all"])

    def test_base_runtime_includes_httpx_socks_transport(self):
        """Released installs support operator-provided SOCKS proxy environments."""

        dependencies = tomllib.loads(
            (ROOT / "pyproject.toml").read_text(encoding="utf-8")
        )["project"]["dependencies"]

        self.assertIn("httpx[socks]>=0.28,<1", dependencies)

    def test_task_workers_do_not_require_an_optional_queue_engine(self):
        """Keep built-in workers independent of removed queue extras."""

        extras = tomllib.loads(
            (ROOT / "pyproject.toml").read_text(encoding="utf-8")
        )["project"]["optional-dependencies"]

        self.assertNotIn("tasks", extras)
        self.assertNotIn("procrastinate", repr(extras))

    def test_runtime_extras_exclude_eval_and_adk_extension_stacks(self):
        """Keep serving independent from evaluation and broad provider bundles."""

        extras = tomllib.loads(
            (ROOT / "pyproject.toml").read_text(encoding="utf-8")
        )["project"]["optional-dependencies"]

        self.assertEqual(extras["test"], ["pytest>=9.0.3,<10"])
        self.assertIn("google-cloud-aiplatform>=2.7,<3", extras["eval"])
        self.assertIn("harnest[eval,adk-mcp]", extras["all"])
        # Serving extras must not pull test tooling into production environments.
        self.assertFalse(any("pytest" in value for value in extras["adk"]))
        self.assertFalse(
            any("eval" in value or "extensions" in value for value in extras["adk"])
        )
        self.assertFalse(any("google-adk" in value for value in extras["langgraph"]))
        self.assertFalse(any("extensions" in value for value in extras["all"]))

    def test_installer_replaces_a_writable_legacy_python_launcher(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fake_bin = root / "fake-bin"
            legacy_bin = root / "legacy-bin"
            test_version = "9.8.7"
            fake_bin.mkdir()
            legacy_bin.mkdir()
            write_installer_fakes(fake_bin, test_version)
            write_executable(
                legacy_bin / "harnest",
                """
                #!/usr/bin/env python3
                from harnest.cli import main
                """,
            )
            environment = {
                "PATH": f"{fake_bin}:{legacy_bin}:/usr/bin:/bin",
                "HOME": str(root / "home"),
                "HARNEST_VERSION": test_version,
                "HARNEST_YES": "1",
            }

            result = subprocess.run(
                ["/bin/sh", str(ROOT / "install.sh")],
                env=environment,
                capture_output=True,
                text=True,
                check=False,
            )

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(f"CLI:     {legacy_bin}/harnest", result.stdout)
            self.assertIn("Migrated: replaced the legacy Python launcher", result.stdout)
            self.assertNotIn("Warning:", result.stdout)
            self.assertIn("\n  harnest doctor\n", result.stdout)
            self.assertNotIn(f"\n  {legacy_bin}/harnest doctor\n", result.stdout)
            self.assertIn(
                f"harnest version {test_version}",
                (legacy_bin / "harnest").read_text(),
            )
            self.assertFalse((root / "home" / ".local/bin/harnest").exists())

    def test_installer_accepts_a_crlf_checksum_manifest(self):
        """Release v2.0.0 shipped a CRLF manifest; the installer must still find its archive."""
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fake_bin = root / "fake-bin"
            fake_bin.mkdir()
            test_version = "9.8.7"
            write_installer_fakes(fake_bin, test_version, checksum_newline="\\r\\n")
            environment = {
                "PATH": f"{fake_bin}:/usr/bin:/bin",
                "HOME": str(root / "home"),
                "HARNEST_VERSION": test_version,
                "HARNEST_YES": "1",
                "HARNEST_INSTALL_DIR": str(root / "bin"),
            }

            result = subprocess.run(
                ["/bin/sh", str(ROOT / "install.sh")],
                env=environment,
                capture_output=True,
                text=True,
                check=False,
            )

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(f"Installed Harnest {test_version}", result.stdout)
            self.assertTrue((root / "bin" / "harnest").exists())

    def test_source_fallback_matches_project_version(self):
        project = (ROOT / "pyproject.toml").read_text(encoding="utf-8")
        compatibility = (ROOT / "src/harnest/compatibility.py").read_text(
            encoding="utf-8"
        )
        project_version = re.search(r'^version = "([^"]+)"$', project, re.MULTILINE)
        source_version = re.search(
            r'^_SOURCE_VERSION = "([^"]+)"', compatibility, re.MULTILINE
        )

        self.assertIsNotNone(project_version)
        self.assertIsNotNone(source_version)
        self.assertEqual(project_version.group(1), source_version.group(1))


if __name__ == "__main__":
    unittest.main()
