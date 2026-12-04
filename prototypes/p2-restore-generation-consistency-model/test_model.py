import unittest
from dataclasses import FrozenInstanceError, fields, replace
from itertools import permutations
from unittest.mock import patch

from model import (
    REQUIRED_COMPONENTS,
    ActivationAcknowledgmentLost,
    ActivationFailedBeforeActivation,
    ActivationOutcomeUnresolved,
    ActivationState,
    ActivationStore,
    ActiveBundle,
    BundleIdentity,
    ComponentRecord,
    InjectedActivationFailure,
    RestoreCandidate,
    RestoreContractError,
)


INITIAL_IDENTITY = BundleIdentity("tenant-a", "backup-a", 1, "marker-one")


def records_for(identity=INITIAL_IDENTITY):
    return tuple(
        ComponentRecord(
            component=name,
            tenant=identity.tenant,
            backup_id=identity.backup_id,
            generation=identity.generation,
            marker=identity.marker,
        )
        for name in REQUIRED_COMPONENTS
    )


def candidate_for(identity=INITIAL_IDENTITY, components=None):
    if components is None:
        components = records_for(identity)
    return RestoreCandidate(identity, components)


def change_component(components, component_name, **changes):
    return tuple(
        replace(record, **changes) if record.component == component_name else record
        for record in components
    )


class RestoreGenerationConsistencyTests(unittest.TestCase):
    def assert_denied_without_changing_active(self, invalid_candidate):
        store = ActivationStore()
        original = store.activate(candidate_for())

        with self.assertRaises(RestoreContractError):
            store.activate(invalid_candidate)

        self.assertIs(store.active, original)
        self.assertEqual(store.active.identity, INITIAL_IDENTITY)
        self.assertEqual(store.active.components, records_for())

    def test_all_components_must_agree_before_first_activation(self):
        store = ActivationStore()
        identity = BundleIdentity("tenant-b", "backup-b", 7, "opaque-marker-7")

        active = store.activate(candidate_for(identity))

        self.assertIs(store.active, active)
        self.assertEqual(active.identity, identity)
        self.assertEqual(tuple(record.component for record in active.components), REQUIRED_COMPONENTS)
        self.assertTrue(all(record.tenant == "tenant-b" for record in active.components))
        self.assertTrue(all(record.backup_id == "backup-b" for record in active.components))
        self.assertTrue(all(record.generation == 7 for record in active.components))
        self.assertTrue(all(record.marker == "opaque-marker-7" for record in active.components))

    def test_activation_canonicalizes_input_component_order(self):
        exact = ActiveBundle(INITIAL_IDENTITY, records_for())
        for records in permutations(exact.components):
            with self.subTest(order=tuple(record.component for record in records)):
                store = ActivationStore()
                active = store.activate(candidate_for(components=records))
                self.assertEqual(active, exact)
                self.assertIs(store.active, active)

    def test_replay_of_known_active_bundle_preserves_pointer_and_outcome(self):
        replay_identity = replace(INITIAL_IDENTITY)
        replay = candidate_for(replay_identity, tuple(reversed(records_for(replay_identity))))
        replacement = candidate_for(replace(INITIAL_IDENTITY, generation=2, marker="marker-two"))

        for failure in (None, *InjectedActivationFailure):
            with self.subTest(failure=failure):
                store = ActivationStore()
                original = store.activate(candidate_for())
                with self.assertRaises(ActivationFailedBeforeActivation):
                    store.activate(replacement, failure=InjectedActivationFailure.BEFORE_ACTIVATION)
                self.assertIs(store.active, original)
                self.assertIs(store.last_outcome.state, ActivationState.INACTIVE)

                replayed = store.activate(replay, failure=failure)

                self.assertIs(replayed, original)
                self.assertIs(store.active, original)
                self.assertIs(store.last_outcome.candidate, original)
                self.assertIs(store.last_outcome.state, ActivationState.ACTIVE)

    def test_complete_replacement_swaps_one_bundle_without_mixed_generations(self):
        store = ActivationStore()
        original = store.activate(candidate_for())
        replacement_identity = BundleIdentity("tenant-a", "backup-a", 2, "marker-two")

        replacement = store.activate(candidate_for(replacement_identity))

        self.assertIs(store.active, replacement)
        self.assertIsNot(store.active, original)
        self.assertEqual(original.identity, INITIAL_IDENTITY)
        self.assertEqual(replacement.identity, replacement_identity)
        self.assertEqual(
            {(record.tenant, record.backup_id, record.generation, record.marker)
             for record in store.active.components},
            {("tenant-a", "backup-a", 2, "marker-two")},
        )
        self.assertEqual(tuple(record.component for record in store.active.components), REQUIRED_COMPONENTS)

    def test_non_enum_activation_failpoint_is_denied_without_mutation(self):
        store = ActivationStore()
        original = store.activate(candidate_for())
        prior_outcome = store.last_outcome
        replacement_identity = BundleIdentity("tenant-a", "backup-a", 2, "marker-two")
        replacement_candidate = candidate_for(replacement_identity)

        with self.assertRaisesRegex(
            RestoreContractError, "failure must be an injected activation failpoint"
        ):
            store.activate(replacement_candidate, failure="before_activation")

        self.assertIs(store.active, original)
        self.assertIs(store.last_outcome, prior_outcome)
        self.assertIs(store.last_outcome.state, prior_outcome.state)
        self.assertIs(store.last_outcome.candidate, prior_outcome.candidate)

    def test_failure_before_activation_is_known_inactive_and_preserves_prior_active(self):
        store = ActivationStore()
        original = store.activate(candidate_for())
        replacement_identity = BundleIdentity("tenant-a", "backup-a", 2, "marker-two")
        replacement_candidate = candidate_for(replacement_identity)

        with self.assertRaises(ActivationFailedBeforeActivation):
            store.activate(
                replacement_candidate,
                failure=InjectedActivationFailure.BEFORE_ACTIVATION,
            )

        outcome = store.last_outcome
        self.assertEqual(outcome.state, ActivationState.INACTIVE)
        self.assertEqual(outcome.candidate.identity, replacement_identity)
        self.assertIs(store.active, original)
        self.assertEqual(store.active.identity, INITIAL_IDENTITY)

        # A known pre-activation failure permits a direct retry because the
        # candidate was not installed and no outcome is unresolved.
        replacement = store.activate(replacement_candidate)
        self.assertEqual(store.last_outcome.state, ActivationState.ACTIVE)
        self.assertIs(store.active, replacement)
        self.assertEqual(store.active.identity, replacement_identity)

    def test_failure_before_first_activation_is_known_inactive_not_unresolved(self):
        store = ActivationStore()
        candidate = candidate_for()

        with self.assertRaises(ActivationFailedBeforeActivation):
            store.activate(candidate, failure=InjectedActivationFailure.BEFORE_ACTIVATION)

        self.assertEqual(store.last_outcome.state, ActivationState.INACTIVE)
        self.assertIsNone(store.active)

        active = store.activate(candidate)
        self.assertEqual(store.last_outcome.state, ActivationState.ACTIVE)
        self.assertIs(store.active, active)

    def test_lost_acknowledgment_hides_active_until_exact_readback(self):
        store = ActivationStore()
        original = store.activate(candidate_for())
        replacement_identity = BundleIdentity("tenant-a", "backup-a", 2, "marker-two")
        replacement_candidate = candidate_for(replacement_identity)
        expected_read_back = ActiveBundle(
            replacement_identity,
            records_for(replacement_identity),
        )

        with self.assertRaises(ActivationAcknowledgmentLost):
            store.activate(
                replacement_candidate,
                failure=InjectedActivationFailure.ACK_LOST_AFTER_ACTIVATION,
            )

        unresolved = store.last_outcome
        self.assertEqual(unresolved.state, ActivationState.RECONCILIATION_REQUIRED)
        self.assertEqual(unresolved.candidate.identity, replacement_identity)
        self.assertIsNone(store.active)
        self.assertIsNot(store.active, original)

        reconciled = store.reconcile(expected_read_back)

        self.assertIs(store.active, reconciled)
        self.assertEqual(store.active.identity, replacement_identity)
        self.assertEqual(store.last_outcome.state, ActivationState.ACTIVE)

    def test_reconcile_requires_stored_component_order(self):
        candidate = candidate_for()
        exact = ActiveBundle(candidate.expected_identity, candidate.components)
        for records in permutations(exact.components):
            if records == exact.components:
                continue
            with self.subTest(order=tuple(record.component for record in records)):
                store = ActivationStore()
                with self.assertRaises(ActivationAcknowledgmentLost):
                    store.activate(
                        candidate, failure=InjectedActivationFailure.ACK_LOST_AFTER_ACTIVATION,
                    )
                unresolved = store.last_outcome
                self.assertEqual(unresolved.state, ActivationState.RECONCILIATION_REQUIRED)

                with self.assertRaises(ActivationOutcomeUnresolved):
                    store.reconcile(ActiveBundle(exact.identity, records))
                self.assertIs(store.last_outcome, unresolved)
                self.assertIsNone(store.active)

                resolved = store.reconcile(exact)
                self.assertEqual(resolved, exact)
                self.assertIs(store.active, resolved)
                self.assertEqual(store.last_outcome.state, ActivationState.ACTIVE)

    def test_mismatched_readback_and_blind_retries_stay_unresolved_without_mutation(self):
        store = ActivationStore()
        store.activate(candidate_for())
        replacement_identity = BundleIdentity("tenant-a", "backup-a", 2, "marker-two")
        replacement_candidate = candidate_for(replacement_identity)
        with self.assertRaises(ActivationAcknowledgmentLost):
            store.activate(
                replacement_candidate,
                failure=InjectedActivationFailure.ACK_LOST_AFTER_ACTIVATION,
            )

        unresolved = store.last_outcome
        invalid_read_backs = (
            None,
            ActiveBundle(INITIAL_IDENTITY, records_for()),
            ActiveBundle(
                replacement_identity,
                change_component(
                    records_for(replacement_identity),
                    "settings",
                    marker="different-marker",
                ),
            ),
            ActiveBundle(
                replace(replacement_identity, generation=True),
                records_for(replace(replacement_identity, generation=True)),
            ),
            ActiveBundle(
                replace(replacement_identity, generation=1.0),
                records_for(replace(replacement_identity, generation=1.0)),
            ),
            ActiveBundle(
                replacement_identity,
                (
                    replace(
                        records_for(replacement_identity)[0],
                        generation=True,
                    ),
                    *records_for(replacement_identity)[1:],
                ),
            ),
            ActiveBundle(
                replacement_identity,
                (
                    replace(
                        records_for(replacement_identity)[0],
                        generation=1.0,
                    ),
                    *records_for(replacement_identity)[1:],
                ),
            ),
            object(),
        )
        for read_back in invalid_read_backs:
            with self.subTest(read_back=read_back):
                with self.assertRaises(ActivationOutcomeUnresolved):
                    store.reconcile(read_back)
                self.assertIs(store.last_outcome, unresolved)
                self.assertEqual(
                    store.last_outcome.state,
                    ActivationState.RECONCILIATION_REQUIRED,
                )
                self.assertIsNone(store.active)

        for retry_candidate in (replacement_candidate, candidate_for()):
            for failure in (None, *InjectedActivationFailure):
                with self.subTest(identity=retry_candidate.expected_identity, failure=failure):
                    with self.assertRaises(ActivationOutcomeUnresolved):
                        store.activate(retry_candidate, failure=failure)
                    self.assertIs(store.last_outcome, unresolved)
                    self.assertIsNone(store.active)

        resolved = store.reconcile(
            ActiveBundle(replacement_identity, records_for(replacement_identity))
        )
        self.assertEqual(resolved.identity, replacement_identity)
        self.assertIs(store.active, resolved)

    def test_partial_typed_readback_preserves_unresolved_outcome(self):
        candidate = candidate_for()
        exact = ActiveBundle(candidate.expected_identity, candidate.components)

        def without_field(value, name):
            # Reconstruct a partial observation without mutating the stored record.
            partial = object.__new__(type(value))
            vars(partial).update({key: item for key, item in vars(value).items() if key != name})
            return partial

        cases = [
            (f"bundle.{field.name}", without_field(exact, field.name)) for field in fields(exact)
        ]
        for field in fields(exact.identity):
            identity = without_field(exact.identity, field.name)
            cases.append((f"identity.{field.name}", replace(exact, identity=identity)))
        for index, record in enumerate(exact.components):
            for field in fields(record):
                parts = list(exact.components)
                parts[index] = without_field(record, field.name)
                evidence = replace(exact, components=tuple(parts))
                cases.append((f"{record.component}.{field.name}", evidence))

        store = ActivationStore()
        with self.assertRaises(ActivationAcknowledgmentLost):
            store.activate(candidate, failure=InjectedActivationFailure.ACK_LOST_AFTER_ACTIVATION)
        pending = store.last_outcome
        self.assertIs(pending.state, ActivationState.RECONCILIATION_REQUIRED)
        for name, evidence in cases:
            with self.subTest(missing=name):
                with self.assertRaises(ActivationOutcomeUnresolved) as rejected:
                    store.reconcile(evidence)
                self.assertIsInstance(rejected.exception.__cause__, RestoreContractError)
                self.assertIs(store.last_outcome, pending)
                self.assertIsNone(store.active)

        unrelated = without_field(exact.identity, "marker")
        internal_error = AttributeError("unrelated validator error", name="marker", obj=unrelated)
        with patch("model._validated_bundle", side_effect=internal_error):
            with self.assertRaises(AttributeError) as raised:
                store.reconcile(exact)
        self.assertIs(raised.exception, internal_error)
        self.assertIs(store.last_outcome, pending)
        self.assertIsNone(store.active)
        self.assertIs(store.reconcile(exact), pending.candidate)
        self.assertIs(store.active, pending.candidate)
        self.assertIs(store.last_outcome.state, ActivationState.ACTIVE)

    def test_reconcile_rejects_numerically_equal_noninteger_generations(self):
        candidate = candidate_for()
        exact = ActiveBundle(candidate.expected_identity, candidate.components)
        self.assertIs(type(exact.identity.generation), int)
        for generation in (True, 1.0):
            self.assertEqual(generation, exact.identity.generation)
            wrong_identity = replace(exact.identity, generation=generation)
            wrong_components = change_component(exact.components, "database", generation=generation)
            read_backs = (
                ("bundle identity", replace(exact, identity=wrong_identity)),
                ("database component", replace(exact, components=wrong_components)),
            )
            for location, read_back in read_backs:
                with self.subTest(location=location, generation=generation):
                    store = ActivationStore()
                    with self.assertRaises(ActivationAcknowledgmentLost):
                        store.activate(
                            candidate, failure=InjectedActivationFailure.ACK_LOST_AFTER_ACTIVATION,
                        )
                    unresolved = store.last_outcome
                    self.assertEqual(unresolved.state, ActivationState.RECONCILIATION_REQUIRED)

                    with self.assertRaises(ActivationOutcomeUnresolved):
                        store.reconcile(read_back)
                    self.assertIs(store.last_outcome, unresolved)
                    self.assertIsNone(store.active)
                    with self.assertRaises(ActivationOutcomeUnresolved):
                        store.activate(candidate)
                    self.assertIs(store.last_outcome, unresolved)
                    self.assertIsNone(store.active)

                    resolved = store.reconcile(exact)
                    self.assertIs(type(resolved.identity.generation), int)
                    for component in resolved.components:
                        self.assertIs(type(component.generation), int, component.component)
                    self.assertEqual(resolved, exact)
                    self.assertIs(store.active, resolved)
                    self.assertEqual(store.last_outcome.state, ActivationState.ACTIVE)

    def test_reconcile_without_pending_outcome_is_denied_without_mutation(self):
        store = ActivationStore()
        active = store.activate(candidate_for())
        outcome = store.last_outcome

        with self.assertRaises(RestoreContractError):
            store.reconcile(active)

        self.assertIs(store.active, active)
        self.assertIs(store.last_outcome, outcome)

    def test_missing_empty_or_non_string_expected_markers_are_denied_without_mutation(self):
        for marker in (None, ""):
            with self.subTest(marker=marker):
                identity = replace(INITIAL_IDENTITY, marker=marker)
                self.assert_denied_without_changing_active(candidate_for(identity))

    def test_each_component_missing_or_empty_marker_is_denied_without_mutation(self):
        for component_name in REQUIRED_COMPONENTS:
            for marker in (None, ""):
                with self.subTest(component=component_name, marker=marker):
                    components = change_component(
                        records_for(), component_name, marker=marker
                    )
                    self.assert_denied_without_changing_active(
                        candidate_for(components=components)
                    )

    def test_missing_duplicate_and_unknown_components_are_denied_without_mutation(self):
        records = records_for()
        cases = (
            ("missing", (records[0], records[1])),
            ("duplicate", (records[0], records[0], records[2])),
            (
                "unknown",
                (records[0], records[1], replace(records[2], component="manifest")),
            ),
        )

        for name, components in cases:
            with self.subTest(case=name):
                self.assert_denied_without_changing_active(candidate_for(components=components))

    def test_non_string_component_name_is_denied_without_mutation(self):
        components = change_component(records_for(), "settings", component=None)
        self.assert_denied_without_changing_active(candidate_for(components=components))

    def test_wrong_outer_candidate_type_is_denied_without_mutation(self):
        self.assert_denied_without_changing_active(object())

    def test_each_component_identity_mismatch_is_denied_without_mutation(self):
        mismatches = (
            ("tenant", {"tenant": "tenant-b"}),
            ("backup_id", {"backup_id": "backup-b"}),
            ("generation", {"generation": 2}),
            ("marker", {"marker": "other-marker"}),
        )

        for component_name in REQUIRED_COMPONENTS:
            for field_name, changes in mismatches:
                with self.subTest(component=component_name, field=field_name):
                    components = change_component(
                        records_for(), component_name, **changes
                    )
                    self.assert_denied_without_changing_active(
                        candidate_for(components=components)
                    )

    def test_non_component_records_and_malformed_tenant_or_backup_ids_are_denied(self):
        records = records_for()
        cases = (
            ("non-record", (records[0], object(), records[2])),
            (
                "tenant-type",
                change_component(records, "site_files", tenant=None),
            ),
            (
                "backup-id-type",
                change_component(records, "settings", backup_id=42),
            ),
        )

        for name, components in cases:
            with self.subTest(case=name):
                self.assert_denied_without_changing_active(
                    candidate_for(components=components)
                )

    def test_invalid_expected_identity_and_non_tuple_components_are_denied_without_mutation(self):
        invalid_generations = (0, -1, True, 1.0)
        for generation in invalid_generations:
            with self.subTest(generation=generation):
                identity = replace(INITIAL_IDENTITY, generation=generation)
                self.assert_denied_without_changing_active(candidate_for(identity))

        self.assert_denied_without_changing_active(RestoreCandidate(None, records_for()))
        self.assert_denied_without_changing_active(RestoreCandidate(INITIAL_IDENTITY, None))
        self.assert_denied_without_changing_active(
            RestoreCandidate(INITIAL_IDENTITY, list(records_for()))
        )

    def test_identity_candidate_records_and_active_bundle_are_immutable(self):
        candidate = candidate_for()
        active = ActivationStore().activate(candidate)

        with self.assertRaises(FrozenInstanceError):
            candidate.expected_identity.generation = 8
        with self.assertRaises(FrozenInstanceError):
            candidate.components[0].marker = "changed"
        with self.assertRaises(FrozenInstanceError):
            active.identity.marker = "changed"
        with self.assertRaises(FrozenInstanceError):
            active.components = ()


if __name__ == "__main__":
    unittest.main()
