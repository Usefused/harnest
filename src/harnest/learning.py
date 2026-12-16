"""Own trace-derived skill drafts, isolated evaluation and operator publication."""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Sequence
from hashlib import sha256
import json
from typing import TYPE_CHECKING, Literal
from uuid import uuid4

from pydantic import BaseModel, ConfigDict, Field

from ._durability_records import DurableRecords
from ._learning_config import SkillPolicy
from .skills import SkillDescriptor, SkillDocument


if TYPE_CHECKING:
    from ._eval_capture import CaptureRecord


class SkillEvaluation(BaseModel):
    """Paired test results for an immutable draft, without fixture contents."""

    model_config = ConfigDict(frozen=True)
    cases: int
    baseline: int
    assisted: int
    regressions: int

    @property
    def passed(self) -> bool:
        """Require a measurable gain without losing any passing scenario."""

        return self.assisted > self.baseline and not self.regressions


class SkillCandidate(BaseModel):
    """One version of a workflow, with evidence kept outside the skill body."""

    model_config = ConfigDict(frozen=True)
    name: str
    version: str
    tools: tuple[str, ...]
    evidence: tuple[str, ...]
    verified: bool
    nominated: bool
    instructions: str
    status: Literal["draft", "active", "superseded", "rejected", "retired"] = "draft"
    evaluation: SkillEvaluation | None = None

    def document(self) -> SkillDocument:
        """Expose only reviewed procedure and routing metadata to skill consumers."""

        description = "Workflow for " + " then ".join(self.tools[:4]) + "."
        descriptor = SkillDescriptor(self.name, self.name, description, self.version)
        return SkillDocument(descriptor, self.instructions)


class _Pattern(BaseModel):
    """Accumulate a bounded set of successful observations in execution order."""

    tools: tuple[str, ...]
    evidence: list[str] = Field(default_factory=list)
    nomination: str | None = None
    verified: bool = True


class _Catalog(BaseModel):
    """Keep the active pointer and version history atomic on tier-one stores."""

    recent: list[str] = Field(default_factory=list)
    patterns: dict[str, _Pattern] = Field(default_factory=dict)
    versions: dict[str, SkillCandidate] = Field(default_factory=dict)


def _digest(*parts: str) -> str:
    """Separate identity components without embedding principal IDs in storage keys."""

    return sha256(json.dumps(parts, separators=(",", ":")).encode()).hexdigest()


def _draft(pattern: _Pattern, fingerprint: str) -> SkillCandidate:
    """Render procedural guidance exclusively from registered tool identifiers."""

    steps = [
        "Use this sequence only when the current task needs these actions.",
        "Confirm authorization and required approvals for each action. "
        "Use current inputs and check for already completed work before making changes.",
    ]
    for index, tool in enumerate(pattern.tools, start=1):
        steps.append(f"{index}. Use `{tool}` and verify its result before continuing.")
    steps.append(
        "Stop on failure or missing information. Report only confirmed outcomes."
    )
    return SkillCandidate(
        name=pattern.nomination
        or f"workflow-{pattern.tools[0][:32].lower().replace('_', '-')}-{fingerprint[:10]}",
        version=uuid4().hex,
        tools=pattern.tools,
        evidence=tuple(pattern.evidence),
        nominated=pattern.nomination is not None,
        verified=pattern.verified,
        instructions="\n".join(steps),
    )


class SkillLearning:
    """Provide trusted operators with scoped review access outside the agent context."""

    def __init__(
        self, agent: str, policy: SkillPolicy, records: DurableRecords
    ) -> None:
        """Bind one root, its policy and the application's shared storage gateway."""

        self.agent = agent
        self.policy = policy
        self._records = records
        self._permissions: dict[str, frozenset[str]] = {}

    def review(self, *, subject: str | None = None) -> SkillReview:
        """Open one catalog by authenticated user, team or organization ID when scoped."""

        if self.policy.scope == "agent":
            if subject is not None:
                raise ValueError("agent learning has no subject")
        elif not isinstance(subject, str) or not subject.strip():
            raise ValueError(f"{self.policy.scope} learning requires a subject")
        key = _digest(self.agent, self.policy.scope, subject or "")
        return SkillReview(self, key)


class SkillReview:
    """Manage one bounded catalog without exposing mutation rights to model tools."""

    def __init__(self, learning: SkillLearning, key: str) -> None:
        """Use a single hashed scope key for all read and write operations."""

        self._learning = learning
        self._key = key

    async def _read(self) -> tuple[_Catalog, int | None]:
        """Decode a detached snapshot so conflicting writers can safely retry."""

        row = await self._learning._records.get_record("skill_learning", self._key)
        if row is None:
            return _Catalog(), None
        return _Catalog.model_validate(row.value), row.version

    async def _update(
        self, change: Callable[[_Catalog], None | Literal[False]]
    ) -> None:
        """Retry only pure state transitions, never external evaluation callbacks."""

        for _ in range(8):
            catalog, version = await self._read()
            # Skip the write entirely on replay or an already cataloged workflow.
            if change(catalog) is False:
                return
            written = await self._learning._records.put_record(
                "skill_learning",
                self._key,
                catalog.model_dump(mode="json"),
                if_absent=version is None,
                expected_version=version,
            )
            if written is not None:
                return
        raise RuntimeError("concurrent skill catalog updates exceeded retry limit")

    async def observe(self, record: CaptureRecord, *, successful: bool) -> None:
        """Import a verified historical outcome without copying the captured content."""

        if self._learning.policy.scope != "agent":
            # CaptureRecord deliberately omits the authenticated principal.
            raise ValueError("historical captures require agent scope")
        if record.agent_name != self._learning.agent or not record.invocation_id:
            raise ValueError("capture must identify this agent and invocation")
        if not _verified(record, successful):
            return
        tools = tuple(call.name for call in record.tool_calls)
        if not 1 <= len(tools) <= 16 or any(call.error for call in record.tool_calls):
            return
        if set(tools) <= self._learning._permissions.keys():
            await self._observe(tools, record.invocation_id, None, None, verified=True)

    async def _observe(
        self,
        tools: tuple[str, ...],
        invocation: str,
        trace: str | None,
        nomination: str | None,
        *,
        verified: bool,
    ) -> None:
        """Count each run once, even if a runtime retries or replays its response."""

        fingerprint = _digest(str(self._learning.policy.requireOutcome), *tools)
        run = _digest(invocation)
        evidence = trace or run

        def record(catalog: _Catalog) -> None | Literal[False]:
            """Bound partial patterns independently from immutable reviewed versions."""

            if run in catalog.recent or _known(catalog, tools, self._learning.policy):
                return False
            catalog.recent = [*catalog.recent[-511:], run]
            pattern = catalog.patterns.setdefault(fingerprint, _Pattern(tools=tools))
            if len(catalog.patterns) > 64:
                del catalog.patterns[next(iter(catalog.patterns))]
            if evidence in pattern.evidence:
                return False
            pattern.evidence.append(evidence)
            pattern.verified &= verified
            pattern.nomination = nomination or pattern.nomination
            if len(pattern.evidence) >= self._learning.policy.minSuccessfulRuns:
                del catalog.patterns[fingerprint]
                self._propose(catalog, _draft(pattern, fingerprint))
            return None

        await self._update(record)

    def _propose(self, catalog: _Catalog, draft: SkillCandidate) -> None:
        """Keep repeated observations from reopening rejected or retired workflows."""

        if len(catalog.versions) >= 256:
            raise RuntimeError("skill catalog version limit reached")
        catalog.versions[draft.version] = draft

    async def list(self) -> tuple[SkillCandidate, ...]:
        """Return drafts and review history to the trusted caller."""

        catalog, _ = await self._read()
        return tuple(catalog.versions.values())

    async def evaluate(
        self,
        version: str,
        *,
        cases: Sequence[str],
        run: Callable[[str, SkillDocument | None], Awaitable[bool]],
    ) -> SkillEvaluation:
        """Compare held-out fixtures with and without the draft using an offline runner."""

        catalog, _ = await self._read()
        candidate = _pending(catalog, version)
        score = await _compare(candidate.document(), cases, run)

        def save(current: _Catalog) -> None:
            """Reject a stale evaluation if another reviewer acted in the meantime."""

            if _pending(current, version) != candidate:
                raise ValueError("skill evaluation changed during review")
            current.versions[version] = candidate.model_copy(
                update={"evaluation": score}
            )
            if score.passed and self._learning.policy.approval == "automatic":
                self._activate(current, version)

        await self._update(save)
        return score

    def _check_eligibility(self, item: SkillCandidate) -> None:
        """Check the current deployment policy even when rolling back old versions."""

        if self._learning.policy.requireOutcome and not item.verified:
            raise ValueError("verified outcomes required")
        if set(item.tools).difference(self._learning._permissions):
            raise ValueError("skill references unavailable tools")
        if len(item.evidence) < self._learning.policy.minSuccessfulRuns:
            raise ValueError("insufficient successful runs")
        if item.evaluation is None:
            if self._learning.policy.evaluation == "required":
                raise ValueError("evaluation required")
        elif not item.evaluation.passed:
            raise ValueError("evaluation failed")

    def _activate(self, catalog: _Catalog, version: str) -> None:
        """Atomically switch one name, preserving the previously approved version."""

        item = catalog.versions[version]
        self._check_eligibility(item)
        for key, existing in catalog.versions.items():
            if item.name == existing.name and existing.status == "active":
                catalog.versions[key] = existing.model_copy(
                    update={"status": "superseded"}
                )
        catalog.versions[version] = item.model_copy(update={"status": "active"})

    async def approve(self, version: str) -> None:
        """Publish the exact reviewed draft after checking all current gates."""

        def publish(catalog: _Catalog) -> None:
            """Require an unpublished version inside the atomic transition."""

            _pending(catalog, version)
            self._activate(catalog, version)

        await self._update(publish)

    async def reject(self, version: str) -> None:
        """Permanently decline a pending workflow."""

        def decline(catalog: _Catalog) -> None:
            """Leave previously published versions unchanged."""

            item = _pending(catalog, version)
            catalog.versions[version] = item.model_copy(update={"status": "rejected"})

        await self._update(decline)

    async def rollback(self, version: str) -> None:
        """Restore a previously published version that still meets current policy."""

        def restore(catalog: _Catalog) -> None:
            """Prevent rollback from bypassing review or retirement."""

            if catalog.versions[version].status != "superseded":
                raise ValueError("expected a superseded skill")
            self._activate(catalog, version)

        await self._update(restore)

    async def retire(self, version: str) -> None:
        """Withdraw a published workflow and all its prior versions."""

        def withdraw(catalog: _Catalog) -> None:
            """Invalidate even pinned loads of an explicitly withdrawn workflow."""

            item = catalog.versions[version]
            if item.status != "active":
                raise ValueError("expected an active skill")
            for key, existing in catalog.versions.items():
                if existing.name == item.name and existing.status in (
                    "active",
                    "superseded",
                ):
                    catalog.versions[key] = existing.model_copy(
                        update={"status": "retired"}
                    )

        await self._update(withdraw)


def _known(catalog: _Catalog, tools: tuple[str, ...], policy: SkillPolicy) -> bool:
    """Respect explicit denials while allowing fresh evidence under stricter policy."""

    for item in catalog.versions.values():
        if item.tools != tools:
            continue
        if item.status in ("rejected", "retired"):
            return True
        if policy.requireOutcome and not item.verified:
            continue
        if len(item.evidence) >= policy.minSuccessfulRuns:
            return True
    return False


def _verified(record: CaptureRecord, successful: bool) -> bool:
    """Require both the operator's business outcome and a completed execution."""

    return successful is True and record.status == "completed" and not record.error_type


def _pending(catalog: _Catalog, version: str) -> SkillCandidate:
    """Ensure a review cannot overwrite a completed decision."""

    item = catalog.versions[version]
    if item.status != "draft":
        raise ValueError("expected a draft skill")
    return item


async def _compare(
    document: SkillDocument,
    cases: Sequence[str],
    run: Callable[[str, SkillDocument | None], Awaitable[bool]],
) -> SkillEvaluation:
    """Keep scenario inputs, model outputs and the harness itself outside storage."""

    if isinstance(cases, str) or not cases or len(set(cases)) != len(cases):
        raise ValueError("provide distinct held-out scenario IDs")
    baseline = assisted = regressions = 0
    for case in cases:
        before = await run(case, None)
        after = await run(case, document)
        if type(before) is not bool or type(after) is not bool:
            raise TypeError("scenario runner must return a boolean")
        baseline += before
        assisted += after
        regressions += before and not after
    return SkillEvaluation(
        cases=len(cases), baseline=baseline, assisted=assisted, regressions=regressions
    )


__all__ = ["SkillCandidate", "SkillEvaluation", "SkillLearning", "SkillReview"]
