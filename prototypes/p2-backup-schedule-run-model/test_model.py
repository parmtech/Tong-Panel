import unittest
from concurrent.futures import ThreadPoolExecutor
from dataclasses import FrozenInstanceError
from functools import partial
from threading import Event, Lock
from unittest.mock import patch

from model import RunRecord, ScheduleRegistration, ScheduleRunDenied, ScheduleRunModel


class ScheduleRunModelTests(unittest.TestCase):
    def make_model(self):
        model = ScheduleRunModel()
        registration = model.register_schedule("tenant-a", "nightly", "revision-1")
        return model, registration

    def test_first_delivery_records_one_run_with_registered_owner(self):
        model, registration = self.make_model()

        run = model.deliver(registration.schedule_ref, "occurrence-1")

        self.assertEqual(
            run,
            RunRecord(
                run_id="run-000001",
                tenant_id="tenant-a",
                schedule_id="nightly",
                occurrence_token="occurrence-1",
                revision="revision-1",
            ),
        )
        self.assertEqual(model.runs, (run,))

    def test_exact_duplicate_delivery_returns_the_same_immutable_run(self):
        model, registration = self.make_model()
        first = model.deliver(registration.schedule_ref, "occurrence-1")

        duplicate = model.deliver(
            registration.schedule_ref,
            "occurrence-1",
            snapshot_revision="revision-1",
        )

        self.assertIs(duplicate, first)
        self.assertEqual(model.runs, (first,))

    def overlapping_record_creations(self, record_type, prepare_calls):
        first_constructing = Event()
        second_blocked_or_finished = Event()

        class ObservedLock:
            def __init__(self):
                self.native = Lock()

            def __enter__(self):
                if not self.native.acquire(blocking=False):
                    second_blocked_or_finished.set()
                    if not self.native.acquire(timeout=5):
                        raise TimeoutError("timed out acquiring the model lock")
                return True

            def __exit__(self, *exc):
                self.native.release()

        def construct_record(*args, **kwargs):
            if not first_constructing.is_set():
                first_constructing.set()
                # A separate, uncontended lock lets the second operation finish
                # before the first publishes its record.
                self.assertTrue(second_blocked_or_finished.wait(5), "second call did not progress")
            return record_type(*args, **kwargs)

        with patch("model.threading", create=True) as model_threads:
            model_threads.Lock.side_effect = ObservedLock
            model = ScheduleRunModel()
            first_call, second_call = prepare_calls(model)

            def run_second():
                try:
                    return second_call()
                finally:
                    second_blocked_or_finished.set()

            with (
                patch(f"model.{record_type.__name__}", new=construct_record),
                ThreadPoolExecutor(max_workers=2) as workers,
            ):
                first = workers.submit(first_call)
                self.assertTrue(first_constructing.wait(5), "first call did not start")
                second = workers.submit(run_second)
        return model, first, second

    def overlapping_deliveries(self, second_token):
        def deliveries(model):
            reference = model.register_schedule("tenant-a", "nightly", "revision-1").schedule_ref
            return (
                partial(model.deliver, reference, "occurrence-1"),
                partial(model.deliver, reference, second_token),
            )

        model, first, second = self.overlapping_record_creations(RunRecord, deliveries)
        return model, model.schedules[0], first.result(), second.result()

    def overlapping_registrations(self, second_schedule):
        def registrations(model):
            return (
                partial(model.register_schedule, "tenant-a", "nightly", "revision-1"),
                partial(model.register_schedule, "tenant-a", second_schedule, "revision-2"),
            )

        return self.overlapping_record_creations(ScheduleRegistration, registrations)

    def test_concurrent_duplicate_registration_keeps_first_revision_and_next_reference(self):
        model, first_call, second_call = self.overlapping_registrations("nightly")
        first = first_call.result()
        with self.assertRaises(ScheduleRunDenied):
            second_call.result()
        self.assertEqual(model.schedules, (first,))
        self.assertEqual(model.deliver(first.schedule_ref, "occurrence").revision, "revision-1")
        next_registration = model.register_schedule("tenant-a", "weekly", "revision-1")
        self.assertEqual(next_registration.schedule_ref, "schedule-000002")

    def test_concurrent_distinct_registrations_keep_both_references(self):
        model, first_call, second_call = self.overlapping_registrations("weekly")
        nightly, weekly = first_call.result(), second_call.result()
        self.assertNotEqual(nightly.schedule_ref, weekly.schedule_ref)
        self.assertCountEqual(model.schedules, (nightly, weekly))
        for registration in (nightly, weekly):
            run = model.deliver(registration.schedule_ref, "occurrence")
            self.assertEqual(run.schedule_id, registration.schedule_id)
            self.assertEqual(run.revision, registration.revision)

    def test_delivery_during_registration_keeps_owner_and_stable_snapshots(self):
        def calls(model):
            original = model.register_schedule("tenant-a", "nightly", "revision-1")

            def deliver_and_read():
                run = model.deliver(original.schedule_ref, "occurrence")
                return original, run, model.schedules, model.runs

            return (
                partial(model.register_schedule, "tenant-b", "nightly", "revision-2"),
                deliver_and_read,
            )

        model, writing, reading = self.overlapping_record_creations(ScheduleRegistration, calls)
        added = writing.result()
        original, first_run, schedules, runs = reading.result()
        self.assertEqual(model.schedules, (original, added))
        second_run = model.deliver(added.schedule_ref, "occurrence")
        model.register_schedule("tenant-c", "weekly", "revision-3")

        self.assertEqual((first_run.tenant_id, first_run.revision), ("tenant-a", "revision-1"))
        self.assertEqual((second_run.tenant_id, second_run.revision), ("tenant-b", "revision-2"))
        self.assertNotEqual(first_run.run_id, second_run.run_id)
        self.assertEqual(model.runs, (first_run, second_run))
        self.assertIn(schedules, ((original,), (original, added)))
        self.assertEqual(runs, (first_run,))

    def test_concurrent_duplicate_deliveries_reuse_one_record_and_one_id(self):
        model, registration, first, duplicate = self.overlapping_deliveries("occurrence-1")
        self.assertIs(duplicate, first)
        self.assertEqual(model.runs, (first,))
        self.assertEqual(first.run_id, "run-000001")
        self.assertEqual(model.deliver(registration.schedule_ref, "next").run_id, "run-000002")

    def test_concurrent_distinct_occurrences_receive_distinct_run_ids(self):
        model, _, first, second = self.overlapping_deliveries("occurrence-2")
        self.assertEqual(
            (first.occurrence_token, second.occurrence_token), ("occurrence-1", "occurrence-2")
        )
        self.assertEqual({first.run_id, second.run_id}, {"run-000001", "run-000002"})
        self.assertCountEqual(model.runs, (first, second))

    def test_same_occurrence_token_is_scoped_to_tenant_and_schedule(self):
        model = ScheduleRunModel()
        tenant_a = model.register_schedule("tenant-a", "nightly", "revision-1")
        tenant_b = model.register_schedule("tenant-b", "nightly", "revision-1")

        run_a = model.deliver(tenant_a.schedule_ref, "same-occurrence")
        run_b = model.deliver(tenant_b.schedule_ref, "same-occurrence")

        self.assertNotEqual(run_a.run_id, run_b.run_id)
        self.assertEqual(run_a.tenant_id, "tenant-a")
        self.assertEqual(run_b.tenant_id, "tenant-b")
        self.assertEqual(run_a.schedule_id, run_b.schedule_id)
        self.assertEqual(run_a.occurrence_token, run_b.occurrence_token)
        self.assertEqual(model.runs, (run_a, run_b))

    def test_same_tenant_schedules_keep_separate_runs_for_the_same_occurrence(self):
        model = ScheduleRunModel()
        nightly = model.register_schedule("tenant-a", "nightly", "revision-1")
        weekly = model.register_schedule("tenant-a", "weekly", "revision-1")
        token = "same-occurrence"

        nightly_run = model.deliver(nightly.schedule_ref, token)
        weekly_run = model.deliver(weekly.schedule_ref, token)

        self.assertNotEqual(nightly_run.run_id, weekly_run.run_id)
        self.assertEqual((nightly_run.tenant_id, nightly_run.schedule_id), ("tenant-a", "nightly"))
        self.assertEqual((weekly_run.tenant_id, weekly_run.schedule_id), ("tenant-a", "weekly"))
        self.assertIs(model.deliver(nightly.schedule_ref, token), nightly_run)
        self.assertIs(model.deliver(weekly.schedule_ref, token), weekly_run)
        self.assertEqual(model.runs, (nightly_run, weekly_run))

    def test_unknown_schedule_and_tenant_override_share_generic_denial(self):
        model = ScheduleRunModel()
        tenant_a = model.register_schedule("tenant-a", "nightly", "revision-1")
        tenant_b = model.register_schedule("tenant-b", "nightly", "revision-1")
        before = model.runs

        with self.assertRaises(ScheduleRunDenied) as overridden:
            model.deliver(tenant_b.schedule_ref, "occurrence-1", tenant_override="tenant-a")
        with self.assertRaises(ScheduleRunDenied) as unknown:
            model.deliver("schedule-unknown", "occurrence-1")

        self.assertEqual(str(overridden.exception), str(unknown.exception))
        self.assertEqual(model.runs, before)
        # A valid event still uses the registration owner, without an override.
        self.assertEqual(model.deliver(tenant_a.schedule_ref, "occurrence-1").tenant_id, "tenant-a")

    def test_tenant_override_cannot_change_registered_owner(self):
        model, registration = self.make_model()
        schedules_before = model.schedules
        runs_before = model.runs

        for tenant_override in ("tenant-a", "tenant-b"):
            with self.subTest(tenant_override=tenant_override):
                with self.assertRaises(ScheduleRunDenied) as denied:
                    model.deliver(
                        registration.schedule_ref,
                        "occurrence-1",
                        tenant_override=tenant_override,
                    )
                self.assertEqual(str(denied.exception), "scheduled occurrence denied")
                self.assertEqual(model.schedules, schedules_before)
                self.assertEqual(model.runs, runs_before)

        self.assertEqual(model.deliver(registration.schedule_ref, "occurrence-1").tenant_id, "tenant-a")

    def test_conflicting_snapshot_revision_replay_cannot_replace_run(self):
        model, registration = self.make_model()
        original = model.deliver(registration.schedule_ref, "occurrence-1")
        before = model.runs

        with self.assertRaises(ScheduleRunDenied):
            model.deliver(
                registration.schedule_ref,
                "occurrence-1",
                snapshot_revision="revision-2",
            )

        self.assertEqual(model.runs, before)
        self.assertIs(model.deliver(registration.schedule_ref, "occurrence-1"), original)

    def test_conflicting_snapshot_revision_on_first_delivery_does_not_consume_run_id(self):
        model, registration = self.make_model()

        with self.assertRaises(ScheduleRunDenied):
            model.deliver(
                registration.schedule_ref,
                "occurrence-1",
                snapshot_revision="revision-2",
            )

        self.assertEqual(model.runs, ())
        valid_run = model.deliver(registration.schedule_ref, "occurrence-1")

        self.assertEqual(valid_run.run_id, "run-000001")
        self.assertEqual(valid_run.revision, registration.revision)
        self.assertEqual(model.runs, (valid_run,))

    def test_run_identity_fields_and_schedule_registration_are_immutable(self):
        model, registration = self.make_model()
        run = model.deliver(registration.schedule_ref, "occurrence-1")

        for field in ("run_id", "tenant_id", "schedule_id", "occurrence_token", "revision"):
            with self.subTest(record="run", field=field):
                with self.assertRaises(FrozenInstanceError):
                    setattr(run, field, "replacement")

        for field in ("schedule_ref", "tenant_id", "schedule_id", "revision"):
            with self.subTest(record="schedule", field=field):
                with self.assertRaises(FrozenInstanceError):
                    setattr(registration, field, "replacement")

        self.assertEqual(model.runs, (run,))
        self.assertEqual(model.schedules, (registration,))

    def test_distinct_occurrence_creates_a_new_run_without_replacing_prior_run(self):
        model, registration = self.make_model()
        first = model.deliver(registration.schedule_ref, "occurrence-1")

        second = model.deliver(registration.schedule_ref, "occurrence-2")

        self.assertNotEqual(first.run_id, second.run_id)
        self.assertEqual(first.occurrence_token, "occurrence-1")
        self.assertEqual(second.occurrence_token, "occurrence-2")
        self.assertEqual(model.runs, (first, second))

    def test_malformed_schedule_registration_ids_are_denied_without_mutation(self):
        malformed = (None, "", 7, True, b"bytes")
        for field in ("tenant", "schedule", "revision"):
            for value in malformed:
                with self.subTest(field=field, value=value):
                    model = ScheduleRunModel()
                    values = {
                        "tenant": "tenant-a",
                        "schedule": "nightly",
                        "revision": "revision-1",
                    }
                    values[field] = value
                    with self.assertRaises(ScheduleRunDenied):
                        model.register_schedule(
                            values["tenant"], values["schedule"], values["revision"]
                        )
                    self.assertEqual(model.schedules, ())
                    self.assertEqual(model.runs, ())
                    valid = model.register_schedule("tenant-a", "nightly", "revision-1")
                    self.assertEqual(valid.schedule_ref, "schedule-000001")

    def test_malformed_delivery_ids_are_denied_without_mutation(self):
        malformed = (None, "", 7, True, b"bytes")
        for field in ("schedule_ref", "occurrence", "revision"):
            for value in malformed:
                with self.subTest(field=field, value=value):
                    model, registration = self.make_model()
                    kwargs = {}
                    schedule_ref = registration.schedule_ref
                    occurrence = "occurrence-1"
                    if field == "schedule_ref":
                        schedule_ref = value
                    elif field == "occurrence":
                        occurrence = value
                    elif field == "revision":
                        kwargs["snapshot_revision"] = value
                    with self.assertRaises(ScheduleRunDenied):
                        model.deliver(schedule_ref, occurrence, **kwargs)

                    self.assertEqual(model.runs, ())
                    next_run = model.deliver(registration.schedule_ref, "occurrence-1")
                    self.assertEqual(next_run.run_id, "run-000001")

    def test_duplicate_schedule_registration_cannot_replace_fixture_snapshot(self):
        model, registration = self.make_model()
        before = model.schedules

        with self.assertRaises(ScheduleRunDenied):
            model.register_schedule("tenant-a", "nightly", "revision-2")

        self.assertEqual(model.schedules, before)
        self.assertIs(model.schedules[0], registration)


if __name__ == "__main__":
    unittest.main()
