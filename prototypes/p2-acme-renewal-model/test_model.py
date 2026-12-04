import unittest
from dataclasses import FrozenInstanceError, replace

from model import (
    CertificateReference,
    RenewalModelError,
    RenewalOutcome,
    RenewalStore,
    SelectionStatus,
    ValidationEvidence,
)


ACTIVE = CertificateReference(
    "tenant-a", "site-a", "active-artifact", ("a.example.test",)
)
CANDIDATE = CertificateReference(
    "tenant-a", "site-a", "renewed-artifact", ("a.example.test",)
)
VERIFIED = ValidationEvidence(
    chain_valid=True, hostname_valid=True, key_matches=True, subject=CANDIDATE
)


class AcmeRenewalModelTests(unittest.TestCase):
    def setUp(self):
        self.store = RenewalStore(ACTIVE)

    def test_failed_renewal_preserves_exact_known_good_reference(self):
        result = self.store.observe(RenewalOutcome.FAILED)

        self.assertIs(self.store.active, ACTIVE)
        self.assertIs(result.active, ACTIVE)
        self.assertIs(result.status, SelectionStatus.PRESERVED_FAILED)

    def test_failed_followup_preserves_latest_selected_reference(self):
        selected = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=CANDIDATE,
            evidence=VERIFIED,
            expected_names=("a.example.test",),
        )
        self.assertIs(selected.active, CANDIDATE)

        failed = self.store.observe(RenewalOutcome.FAILED)

        self.assertIs(self.store.active, CANDIDATE)
        self.assertIs(failed.active, CANDIDATE)
        self.assertIs(failed.status, SelectionStatus.PRESERVED_FAILED)

    def test_uncertain_outcome_preserves_active_and_requires_reconciliation(self):
        result = self.store.observe(RenewalOutcome.UNCERTAIN)

        self.assertIs(self.store.active, ACTIVE)
        self.assertIs(result.active, ACTIVE)
        self.assertIs(result.status, SelectionStatus.RECONCILIATION_REQUIRED)

    def test_absent_candidate_evidence_preserves_known_good(self):
        result = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=CANDIDATE,
            expected_names=("a.example.test",),
        )

        self.assertIs(self.store.active, ACTIVE)
        self.assertIs(result.status, SelectionStatus.PRESERVED_UNVERIFIED)

    def test_evidence_without_a_certificate_subject_preserves_known_good(self):
        result = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=CANDIDATE,
            evidence=ValidationEvidence(chain_valid=True, hostname_valid=True, key_matches=True),
            expected_names=CANDIDATE.dns_names,
        )

        self.assertIs(result.status, SelectionStatus.PRESERVED_UNVERIFIED)
        self.assertIs(result.active, ACTIVE)
        self.assertIs(self.store.active, ACTIVE)

    def test_evidence_for_another_certificate_subject_preserves_latest_selection(self):
        selected = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=CANDIDATE,
            evidence=VERIFIED,
            expected_names=CANDIDATE.dns_names,
        )
        self.assertIs(selected.active, CANDIDATE)

        next_candidate = replace(CANDIDATE, artifact_id="next-artifact")
        for evidence in (
            VERIFIED,
            replace(VERIFIED, subject=replace(next_candidate, tenant_id="tenant-b")),
            replace(VERIFIED, subject=replace(next_candidate, site_id="site-b")),
            replace(VERIFIED, subject=replace(next_candidate, dns_names=("A.example.test",))),
        ):
            with self.subTest(subject=evidence.subject):
                result = self.store.observe(
                    RenewalOutcome.CANDIDATE_READY,
                    candidate=next_candidate,
                    evidence=evidence,
                    expected_names=next_candidate.dns_names,
                )
                self.assertIs(result.status, SelectionStatus.PRESERVED_UNVERIFIED)
                self.assertIs(result.active, CANDIDATE)
                self.assertIs(self.store.active, CANDIDATE)

        verified = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=next_candidate,
            evidence=replace(VERIFIED, subject=next_candidate),
            expected_names=next_candidate.dns_names,
        )
        self.assertIs(verified.status, SelectionStatus.SELECTED_CANDIDATE)
        self.assertIs(self.store.active, next_candidate)

    def test_matching_certificate_subject_allows_reordered_dns_names(self):
        candidate = replace(CANDIDATE, dns_names=("a.example.test", "b.example.test"))
        subject = replace(candidate, dns_names=tuple(reversed(candidate.dns_names)))
        result = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=candidate,
            evidence=replace(VERIFIED, subject=subject),
            expected_names=subject.dns_names,
        )

        self.assertIs(result.status, SelectionStatus.SELECTED_CANDIDATE)
        self.assertIs(result.active, candidate)
        self.assertIs(self.store.active, candidate)

    def test_each_missing_verification_fact_preserves_known_good(self):
        for field_name in ("chain_valid", "hostname_valid", "key_matches"):
            with self.subTest(field=field_name):
                evidence = replace(VERIFIED, **{field_name: False})
                result = self.store.observe(
                    RenewalOutcome.CANDIDATE_READY,
                    candidate=CANDIDATE,
                    evidence=evidence,
                    expected_names=("a.example.test",),
                )

                self.assertIs(self.store.active, ACTIVE)
                self.assertIs(result.active, ACTIVE)
                self.assertIs(result.status, SelectionStatus.PRESERVED_UNVERIFIED)

    def test_wrong_tenant_or_site_candidate_is_denied_without_mutation(self):
        for candidate in (
            replace(CANDIDATE, tenant_id="tenant-b"),
            replace(CANDIDATE, site_id="site-b"),
        ):
            with self.subTest(candidate=candidate):
                result = self.store.observe(
                    RenewalOutcome.CANDIDATE_READY,
                    candidate=candidate,
                    evidence=VERIFIED,
                    expected_names=("a.example.test",),
                )

                self.assertIs(self.store.active, ACTIVE)
                self.assertIs(result.active, ACTIVE)
                self.assertIs(result.status, SelectionStatus.DENIED_SCOPE)

    def test_wrong_or_incomplete_dns_name_set_is_denied_without_mutation(self):
        for candidate_names, expected_names in (
            (("b.example.test",), ("a.example.test",)),
            (("A.example.test",), ("a.example.test",)),
            (("a.example.test", "b.example.test"), ("a.example.test",)),
            (("a.example.test",), ("a.example.test", "b.example.test")),
        ):
            with self.subTest(candidate_names=candidate_names, expected_names=expected_names):
                candidate = replace(CANDIDATE, dns_names=candidate_names)
                result = self.store.observe(
                    RenewalOutcome.CANDIDATE_READY,
                    candidate=candidate,
                    evidence=VERIFIED,
                    expected_names=expected_names,
                )

                self.assertIs(self.store.active, ACTIVE)
                self.assertIs(result.status, SelectionStatus.DENIED_NAMES)

    def test_verified_candidate_selects_one_immutable_reference(self):
        result = self.store.observe(
            RenewalOutcome.CANDIDATE_READY,
            candidate=CANDIDATE,
            evidence=VERIFIED,
            expected_names=("a.example.test",),
        )

        self.assertIs(self.store.active, CANDIDATE)
        self.assertIs(result.active, CANDIDATE)
        self.assertIs(result.status, SelectionStatus.SELECTED_CANDIDATE)
        self.assertEqual(ACTIVE.artifact_id, "active-artifact")

    def test_invalid_evidence_types_are_rejected_without_mutation(self):
        for evidence in (
            object(),
            replace(VERIFIED, chain_valid=1),
            replace(VERIFIED, hostname_valid="true"),
            replace(VERIFIED, subject="renewed-artifact"),
            replace(VERIFIED, subject=replace(CANDIDATE, dns_names=())),
        ):
            with self.subTest(evidence=evidence):
                with self.assertRaises(RenewalModelError):
                    self.store.observe(
                        RenewalOutcome.CANDIDATE_READY,
                        candidate=CANDIDATE,
                        evidence=evidence,
                        expected_names=("a.example.test",),
                    )
                self.assertIs(self.store.active, ACTIVE)

    def test_duplicate_or_malformed_names_are_rejected_without_mutation(self):
        for names in ((), ("",), ("a.example.test", "a.example.test"), ["a.example.test"]):
            with self.subTest(names=names):
                with self.assertRaises(RenewalModelError):
                    self.store.observe(
                        RenewalOutcome.CANDIDATE_READY,
                        candidate=CANDIDATE,
                        evidence=VERIFIED,
                        expected_names=names,
                    )
                self.assertIs(self.store.active, ACTIVE)

    def test_wrong_outcome_type_is_rejected_without_mutation(self):
        for outcome in ("failed", True, 0):
            with self.subTest(outcome=outcome):
                with self.assertRaises(RenewalModelError):
                    self.store.observe(outcome)
                self.assertIs(self.store.active, ACTIVE)

    def test_fixture_values_are_immutable_and_do_not_contain_key_bytes(self):
        with self.assertRaises(FrozenInstanceError):
            ACTIVE.artifact_id = "changed"
        self.assertFalse(hasattr(ACTIVE, "private_key"))
        self.assertFalse(hasattr(VERIFIED, "private_key"))


if __name__ == "__main__":
    unittest.main()
