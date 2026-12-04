"""Non-normative synthetic model for preserving a known-good certificate."""

from __future__ import annotations

from dataclasses import dataclass
from enum import Enum


class RenewalModelError(ValueError):
    """Invalid synthetic renewal input."""


class RenewalOutcome(Enum):
    """Coarse fixture outcomes; no retry or timing policy is modeled."""

    FAILED = "failed"
    UNCERTAIN = "uncertain"
    CANDIDATE_READY = "candidate_ready"


class SelectionStatus(Enum):
    """Result of evaluating a fixture candidate against one active reference."""

    PRESERVED_FAILED = "preserved_failed"
    RECONCILIATION_REQUIRED = "reconciliation_required"
    PRESERVED_UNVERIFIED = "preserved_unverified"
    DENIED_SCOPE = "denied_scope"
    DENIED_NAMES = "denied_names"
    SELECTED_CANDIDATE = "selected_candidate"


@dataclass(frozen=True)
class CertificateReference:
    """Synthetic identity only; contains no certificate or private-key bytes."""

    tenant_id: str
    site_id: str
    artifact_id: str
    dns_names: tuple[str, ...]


@dataclass(frozen=True)
class ValidationEvidence:
    """Injected fixture observations and the certificate reference they describe."""

    chain_valid: bool
    hostname_valid: bool
    key_matches: bool
    subject: CertificateReference | None = None


@dataclass(frozen=True)
class Selection:
    """Synthetic pointer and outcome after one candidate evaluation."""

    active: CertificateReference
    status: SelectionStatus


class RenewalStore:
    """In-memory fixture that retains its prior reference on unsafe outcomes.

    This is an acceptance-preparation model. ``active`` is only an immutable
    Python value; it does not represent a served certificate or host install.
    """

    def __init__(self, active: CertificateReference) -> None:
        self._active = _validate_reference(active, label="active reference")

    @property
    def active(self) -> CertificateReference:
        return self._active

    def observe(
        self,
        outcome: RenewalOutcome,
        *,
        candidate: CertificateReference | None = None,
        evidence: ValidationEvidence | None = None,
        expected_names: tuple[str, ...] | None = None,
    ) -> Selection:
        """Preserve the previous reference unless all synthetic checks pass.

        Failed and uncertain outcomes retain the current reference. A candidate
        becomes selected only when its tenant/site binding, exact DNS-name set,
        and injected chain/hostname/key-match observations for that same
        reference all validate. The model deliberately assigns no real serving
        or installation behavior.
        """

        if type(outcome) is not RenewalOutcome:
            raise RenewalModelError("outcome must be a RenewalOutcome")

        if outcome is RenewalOutcome.FAILED:
            if candidate is not None or evidence is not None:
                raise RenewalModelError("failed outcome cannot carry a candidate")
            return Selection(self._active, SelectionStatus.PRESERVED_FAILED)

        if outcome is RenewalOutcome.UNCERTAIN:
            if candidate is not None or evidence is not None:
                raise RenewalModelError("uncertain outcome cannot carry an accepted candidate")
            return Selection(self._active, SelectionStatus.RECONCILIATION_REQUIRED)

        if outcome is not RenewalOutcome.CANDIDATE_READY:
            raise RenewalModelError("unsupported synthetic renewal outcome")
        if candidate is None or evidence is None:
            return Selection(self._active, SelectionStatus.PRESERVED_UNVERIFIED)

        checked = _validate_reference(candidate, label="candidate")
        checked_evidence = _validate_evidence(evidence)
        names = _validate_names(expected_names, label="expected names")

        if (checked.tenant_id, checked.site_id) != (
            self._active.tenant_id,
            self._active.site_id,
        ):
            return Selection(self._active, SelectionStatus.DENIED_SCOPE)

        candidate_names = frozenset(checked.dns_names)
        if candidate_names != frozenset(names):
            return Selection(self._active, SelectionStatus.DENIED_NAMES)

        subject = checked_evidence.subject
        if subject is None or not all(
            (
                subject.tenant_id == checked.tenant_id,
                subject.site_id == checked.site_id,
                subject.artifact_id == checked.artifact_id,
                frozenset(subject.dns_names) == candidate_names,
                checked_evidence.chain_valid,
                checked_evidence.hostname_valid,
                checked_evidence.key_matches,
            )
        ):
            return Selection(self._active, SelectionStatus.PRESERVED_UNVERIFIED)

        self._active = checked
        return Selection(self._active, SelectionStatus.SELECTED_CANDIDATE)


def _validate_reference(value: object, *, label: str) -> CertificateReference:
    if type(value) is not CertificateReference:
        raise RenewalModelError(f"{label} must be a CertificateReference")
    for field_name in ("tenant_id", "site_id", "artifact_id"):
        field_value = getattr(value, field_name)
        if not isinstance(field_value, str) or not field_value:
            raise RenewalModelError(f"{label} {field_name} must be a non-empty string")
    _validate_names(value.dns_names, label=f"{label} DNS names")
    return value


def _validate_names(value: object, *, label: str) -> tuple[str, ...]:
    if not isinstance(value, tuple) or not value:
        raise RenewalModelError(f"{label} must be a non-empty tuple")
    if any(not isinstance(name, str) or not name for name in value):
        raise RenewalModelError(f"{label} must contain non-empty strings")
    if len(set(value)) != len(value):
        raise RenewalModelError(f"{label} must not contain duplicates")
    return value


def _validate_evidence(value: object) -> ValidationEvidence:
    if type(value) is not ValidationEvidence:
        raise RenewalModelError("evidence must be a ValidationEvidence")
    for field_name in ("chain_valid", "hostname_valid", "key_matches"):
        if type(getattr(value, field_name)) is not bool:
            raise RenewalModelError(f"evidence {field_name} must be a boolean")
    if value.subject is not None:
        _validate_reference(value.subject, label="evidence subject")
    return value
