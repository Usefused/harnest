"""Checks the Harnest feature matrix against the classifier, SDKs and runtime contracts."""

from pathlib import Path
import json
import re

ROOT = Path(__file__).resolve().parents[1]
DOCS = ROOT / "docs/codebase"
RANK = {"None": 0, "Partial": 1, "Full": 2}
# Project commands and distribution require a source tree or an artifact builder.
PROJECT_ONLY = {
    "Project lifecycle", "Editor support and type generation", "Local reload",
    "Batch deployment", "Project tests",
}
BUNDLE_LIMITS = {
    "SDKs and units", "Artifacts", "Extensions and plugins", "Packs", "Skill review",
}
STUDIO = {"Studio", "Studio integrations"}
# Projects enforce rules with their own hooks, or with the pack they were made from.
EMBEDDED_ONLY = {"Pack governance"}


def require(condition: bool, message: str) -> None:
    """Fail under optimized Python too, with the affected row or contract."""
    if not condition:
        raise SystemExit(f"feature parity: {message}")


def rows(text: str, section: str) -> list[list[str]]:
    """Read one H2's data rows, including tables below nested headings."""
    body = text.split(f"## {section}\n", 1)[1].split("\n## ", 1)[0]
    return [
        [value.strip() for value in line.strip("|").split("|")]
        for line in body.splitlines()
        if line.startswith("| ") and not line.startswith(("| ---", "| Feature |", "| Names |"))
    ]


def minimum(name: str) -> list[int]:
    """Require full portable behavior by default and keep project-specific limits explicit."""
    # Standalone Studio needs an open project, and it cannot edit graphs that code computes.
    if name in STUDIO:
        return [1] * 3 + [0] * 3
    if name in EMBEDDED_ONLY:
        return [0] * 3 + [2] * 3
    # Artifact creation and project management require a project workspace.
    if name in PROJECT_ONLY:
        return [2] * 3 + [0] * 3
    # These rows combine running a packaged capability and authoring it.
    if name in BUNDLE_LIMITS:
        return [2] * 3 + [1] * 3
    return [2] * 6


def check_features(matrix: str, classifier: str) -> None:
    """Compare all six values, language symmetry, classifier order and summary totals."""
    features = []
    for category in ("Agent Loop", "Agent Harness"):
        actual = rows(matrix, category)
        expected = rows(classifier, category)
        require([r[0] for r in actual] == [r[0] for r in expected], f"{category} differs from the classifier")
        features.extend(actual)
    names = {r[0] for r in features}
    require(len(names) == len(features) == 100, "expected 100 distinct classified features")
    require((STUDIO | EMBEDDED_ONLY | PROJECT_ONLY | BUNDLE_LIMITS) <= names, "obsolete exception in matrix gate")
    for row in features:
        name, ratings = row[0], row[1:7]
        require(len(row) == 8 and row[-1], f"missing ratings or evidence for {name}")
        require(all(r in RANK for r in ratings), f"invalid rating for {name}")
        require(all(RANK[value] >= floor for value, floor in zip(ratings, minimum(name))), f"regression in {name}")
        # No language can lose support or add an unported feature in either hosting mode.
        require(len(set(ratings[:3])) == len(set(ratings[3:])) == 1, f"language drift in {name}")
    for label in RANK:
        totals = [sum(row[i] == label for row in features) for i in range(1, 7)]
        line = "| " + label + " | " + " | ".join(map(str, totals)) + " |"
        require(line in matrix.split("## Agent Loop")[0].splitlines(), f"stale {label} totals")


def phases(path: str) -> list[str]:
    """Read named Go hook or setup constants without relying on duplicate counts."""
    return re.findall(r'\sPhase[A-Za-z]+\s+= "([a-z_]+)"', (ROOT / path).read_text())


def check_sdk_packaging() -> None:
    """Reject helpers available only in the source checkout of any SDK."""
    packages = {
        "go": ("go.mod", "unit/*.go", "harnest/*.go"),
        "node": ("package.json", "*.js", "*.d.ts"),
        "python/unit": ("*.py",),
        "python/harnest": ("*.py",),
    }
    for package, patterns in packages.items():
        root = ROOT / "sdk" / package
        directives = re.findall(r"^//go:embed (.+)$", (root / "embed.go").read_text(), re.M)
        embedded = {p for line in directives for pattern in line.split() for p in root.glob(pattern)}
        # Go keeps package tests alongside production sources. Other SDKs have separate test folders.
        sources = {p for pattern in patterns for p in root.glob(pattern) if not p.name.endswith("_test.go")}
        missing = sorted(str(p.relative_to(root)) for p in sources - embedded)
        require(not missing, f"{package} SDK export missing {missing}")


def check_operations() -> list[str]:
    """Match wire operations against the real Go dispatch switches and each public SDK."""
    protocol = (ROOT / "sdk/protocol/PROTOCOL.md").read_text().split("## Calls back into Harnest\n")[1].split("## Lifecycle steps\n")[0]
    ops = re.findall(r"^\| `([a-z_]+\.[a-z_]+)` \|", protocol, re.M)
    dispatch = ROOT / "internal/goruntime/hostops"
    source = (dispatch / "dispatch.go").read_text().split("func dispatchTaskRun(")[0]
    source += (dispatch / "dispatch_ext.go").read_text().split("func dispatchTurnOperation(")[0]
    routed = set(re.findall(r'"([a-z_]+\.[a-z_]+)"', "\n".join(re.findall(r"^\s*case (.+):$", source, re.M))))
    require(len(ops) == len(set(ops)) and routed == set(ops), f"host operations disagree: {routed ^ set(ops)}")
    for folder, pattern in (("go/unit", "*.go"), ("python/unit", "*.py"), ("node", "*.js")):
        files = (ROOT / "sdk" / folder).glob(pattern)
        helpers = "\n".join(p.read_text() for p in files if not p.name.endswith("_test.go"))
        missing = [op for op in ops if f'"{op}"' not in helpers]
        require(not missing, f"{folder} missing operations {missing}")
    return ops


def check_contracts(matrix: str) -> None:
    """Require every operation, step, provider and phase in the matrix exactly once."""
    defs = json.loads((ROOT / "schemas/agent-ir.schema.json").read_text())["$defs"]
    bindings = defs["runtimeSpec"]["properties"]["bindings"]["additionalProperties"]
    factories = phases("sdk/go/harnest/factory_phases.go")
    contracts = {
        "Lifecycle steps": json.loads((ROOT / "schemas/lifecycle-steps.schema.json").read_text())["properties"],
        "Application providers": bindings["properties"]["kind"]["enum"],
        "Unit host operations": check_operations(),
        "Hooks and factories": phases("internal/goruntime/contract/types.go") + factories,
    }
    for section, expected in contracts.items():
        found = []
        for row in rows(matrix, section):
            require(row[1:] == ["Full"] * 6, f"incomplete {section}: {row[0]}")
            found.extend(re.findall(r"`([\w.]+)`", row[0]))
        require(sorted(found) == sorted(expected), f"{section} inventory differs from code or schema")
    for app in ("sdk/python/unit/app.py", "sdk/node/app.js"):
        source = (ROOT / app).read_text()
        for phase in factories:
            require(f'"{phase}"' in source, f"{app} missing factory {phase}")


def main() -> None:
    """Verify the inventory alongside the executable parity tests."""
    matrix = (DOCS / "feature-parity.md").read_text()
    check_features(matrix, (DOCS / "feature-classifier.md").read_text())
    check_sdk_packaging()
    check_contracts(matrix)
    print("Verified 100 features across six SDK paths and all contract inventories.")


if __name__ == "__main__":
    main()
