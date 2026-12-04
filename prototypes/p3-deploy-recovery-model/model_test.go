package recovery

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

func restartModel(t *testing.T, before *Model) Model {
	t.Helper()
	serialized, err := json.Marshal(before)
	if err != nil {
		t.Fatalf("serialize model snapshot: %v", err)
	}
	var after Model
	if err := json.Unmarshal(serialized, &after); err != nil {
		t.Fatalf("restore model snapshot: %v", err)
	}
	return after
}

func readyForSwitch(t *testing.T) *Model {
	t.Helper()
	m := New("release-old", "release-new", true)
	if err := m.RecordArtifact("release-new"); err != nil {
		t.Fatal(err)
	}
	if err := m.StartCandidate(); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkHealthy(); err != nil {
		t.Fatal(err)
	}
	if err := m.RequestSwitch(); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestCannotRecordUnverifiedOrSubstitutedArtifact(t *testing.T) {
	m := New("release-old", "release-new", false)
	if err := m.RecordArtifact("release-new"); !errors.Is(err, ErrArtifactNotVerified) {
		t.Fatalf("unverified artifact error = %v", err)
	}
	m = New("release-old", "release-new", true)
	if err := m.RecordArtifact("different-digest"); !errors.Is(err, ErrArtifactNotVerified) {
		t.Fatalf("substituted artifact error = %v", err)
	}
}

func TestStartCandidateRequiresRecordedArtifact(t *testing.T) {
	m := New("release-old", "release-new", true)
	if err := m.StartCandidate(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("start without recorded artifact = %v, want invalid transition", err)
	}
	if m.State != StateReady || m.ArtifactRecorded || m.CandidateStarted || m.ActualRoute != m.PriorDigest {
		t.Fatalf("rejected candidate start changed model: state=%q artifact=%t started=%t route=%q", m.State, m.ArtifactRecorded, m.CandidateStarted, m.ActualRoute)
	}
}

func TestSwitchEffectIsNotSuccessUntilCandidateRouteObserved(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	if m.State != StateSwitching || m.Outcome != "" {
		t.Fatalf("effect alone claimed success: state=%q outcome=%q", m.State, m.Outcome)
	}
	m.Recover(m.ActualRoute)
	if m.State != StateActive || m.Outcome != "promoted" {
		t.Fatalf("observed promotion = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestRecoveryAfterSerializedRestartBoundaries(t *testing.T) {
	tests := []struct {
		name          string
		prepare       func(t *testing.T) *Model
		observedRoute string
		wantState     State
		wantOutcome   string
	}{
		{
			name: "switch requested but route unchanged",
			prepare: func(t *testing.T) *Model {
				return readyForSwitch(t)
			},
			observedRoute: "release-old",
			wantState:     StateFailed,
			wantOutcome:   "not_promoted",
		},
		{
			name: "route changed before observation",
			prepare: func(t *testing.T) *Model {
				m := readyForSwitch(t)
				if err := m.ApplySwitch(); err != nil {
					t.Fatal(err)
				}
				return m
			},
			observedRoute: "release-new",
			wantState:     StateActive,
			wantOutcome:   "promoted",
		},
		{
			name: "rollback requested but route unchanged",
			prepare: func(t *testing.T) *Model {
				m := readyForSwitch(t)
				if err := m.ApplySwitch(); err != nil {
					t.Fatal(err)
				}
				m.Recover("release-new")
				if err := m.RequestRollback(true, true); err != nil {
					t.Fatal(err)
				}
				m.ObservedRoute = m.PriorDigest // The saved observation predates recovery.
				return m
			},
			observedRoute: "release-new",
			wantState:     StateActive,
			wantOutcome:   "rollback_not_observed",
		},
		{
			name: "rollback route changed before observation",
			prepare: func(t *testing.T) *Model {
				m := readyForSwitch(t)
				if err := m.ApplySwitch(); err != nil {
					t.Fatal(err)
				}
				m.Recover("release-new")
				if err := m.RequestRollback(true, true); err != nil {
					t.Fatal(err)
				}
				if err := m.ApplyRollback(true, true); err != nil {
					t.Fatal(err)
				}
				return m
			},
			observedRoute: "release-old",
			wantState:     StateRolledBack,
			wantOutcome:   "rolled_back",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.prepare(t)
			restarted := restartModel(t, before)
			restarted.Recover(tt.observedRoute)
			if restarted.State != tt.wantState || restarted.Outcome != tt.wantOutcome {
				t.Fatalf("recovery after restart = state %q outcome %q, want state %q outcome %q", restarted.State, restarted.Outcome, tt.wantState, tt.wantOutcome)
			}
		})
	}
}

func TestAmbiguousRouteObservation(t *testing.T) {
	const sharedDigest = "release-shared"
	for _, tc := range []struct {
		state           State
		priorDigest     string
		candidateDigest string
		recordedOutcome string
		wantState       State
		wantOutcome     string
	}{
		{StateSwitching, sharedDigest, sharedDigest, "", StateUncertain, "uncertain"},
		{StateRollingBack, sharedDigest, sharedDigest, "", StateUncertain, "uncertain"},
		{StateSwitching, "", "", "", StateUncertain, "uncertain"},
		{StateRollingBack, "", "", "", StateUncertain, "uncertain"},
		{StateSwitching, "", "release-new", "", StateUncertain, "uncertain"},
		{StateRollingBack, "", "release-new", "", StateUncertain, "uncertain"},
		{StateRolledBack, "", "release-new", "rolled_back", StateUncertain, "uncertain"},
		{StateActive, sharedDigest, sharedDigest, "promoted", StateActive, "promoted"},
		{StateRolledBack, sharedDigest, sharedDigest, "rolled_back", StateRolledBack, "rolled_back"},
	} {
		for _, actualRoute := range []string{tc.priorDigest, "other-release"} {
			t.Run(string(tc.state)+"/prior="+tc.priorDigest+"/candidate="+tc.candidateDigest+"/actual="+actualRoute, func(t *testing.T) {
				m := Model{
					State: tc.state, Outcome: tc.recordedOutcome, PriorDigest: tc.priorDigest, CandidateDigest: tc.candidateDigest,
					CandidateVerified: true, ArtifactRecorded: true, CandidateStarted: true, HealthPassed: true,
					ActualRoute: actualRoute, ObservedRoute: "earlier-observation",
				}
				for attempt := 1; attempt <= 2; attempt++ {
					m = restartModel(t, &m)
					m.Recover(tc.priorDigest)
					if m.State != tc.wantState || m.Outcome != tc.wantOutcome {
						t.Fatalf("observation %d: state=%q outcome=%q, want %q and %q", attempt, m.State, m.Outcome, tc.wantState, tc.wantOutcome)
					}
					if m.ActualRoute != actualRoute || m.ObservedRoute != tc.priorDigest {
						t.Fatalf("observation %d: actual=%q observed=%q, want %q and %q", attempt, m.ActualRoute, m.ObservedRoute, actualRoute, tc.priorDigest)
					}
				}
			})
		}
	}
}

func TestRepeatedPromotionRecoveryIsIdempotent(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	m.Recover(m.CandidateDigest)
	if m.State != StateActive || m.Outcome != "promoted" {
		t.Fatalf("repeated promotion recovery = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestCandidateRouteWithoutCompleteProofRemainsUncertainAfterSnapshotRoundTrip(t *testing.T) {
	proofLoss := []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "candidate verification", mutate: func(m *Model) { m.CandidateVerified = false }},
		{name: "artifact record", mutate: func(m *Model) { m.ArtifactRecorded = false }},
		{name: "candidate started", mutate: func(m *Model) { m.CandidateStarted = false }},
		{name: "health check", mutate: func(m *Model) { m.HealthPassed = false }},
	}

	for _, tc := range proofLoss {
		t.Run(tc.name, func(t *testing.T) {
			before := readyForSwitch(t)
			if err := before.ApplySwitch(); err != nil {
				t.Fatal(err)
			}
			tc.mutate(before)

			restarted := restartModel(t, before)
			restarted.Recover(restarted.CandidateDigest)
			if restarted.State != StateUncertain || restarted.Outcome != "uncertain" {
				t.Fatalf("recovery with missing proof = state %q outcome %q, want uncertainty", restarted.State, restarted.Outcome)
			}
		})
	}
}

func TestActiveRecoveryWithoutCompleteProofBecomesUncertain(t *testing.T) {
	proofLoss := []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "candidate verification", mutate: func(m *Model) { m.CandidateVerified = false }},
		{name: "artifact record", mutate: func(m *Model) { m.ArtifactRecorded = false }},
		{name: "candidate started", mutate: func(m *Model) { m.CandidateStarted = false }},
		{name: "health check", mutate: func(m *Model) { m.HealthPassed = false }},
	}

	for _, tc := range proofLoss {
		t.Run(tc.name, func(t *testing.T) {
			m := readyForSwitch(t)
			if err := m.ApplySwitch(); err != nil {
				t.Fatal(err)
			}
			m.Recover(m.CandidateDigest)
			routeBefore := m.ActualRoute
			tc.mutate(m)
			m.Recover(m.CandidateDigest)

			if m.State != StateUncertain || m.Outcome != "uncertain" || m.ActualRoute != routeBefore || m.ObservedRoute != m.CandidateDigest {
				t.Fatalf("active recovery with lost proof = state %q outcome %q actual=%q observed=%q", m.State, m.Outcome, m.ActualRoute, m.ObservedRoute)
			}
		})
	}
}

func TestApplySwitchRechecksPromotionProof(t *testing.T) {
	proofLoss := []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "candidate verification", mutate: func(m *Model) { m.CandidateVerified = false }},
		{name: "artifact record", mutate: func(m *Model) { m.ArtifactRecorded = false }},
		{name: "candidate started", mutate: func(m *Model) { m.CandidateStarted = false }},
		{name: "health check", mutate: func(m *Model) { m.HealthPassed = false }},
	}

	for _, tc := range proofLoss {
		t.Run(tc.name, func(t *testing.T) {
			m := readyForSwitch(t)
			tc.mutate(m)
			routeBefore := m.ActualRoute
			if err := m.ApplySwitch(); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("promotion effect without complete proof = %v, want invalid transition", err)
			}
			if m.State != StateSwitching || m.ActualRoute != routeBefore || m.Outcome != "" {
				t.Fatalf("rejected promotion effect changed model: state=%q route=%q outcome=%q", m.State, m.ActualRoute, m.Outcome)
			}
		})
	}
}

func TestContradictoryObservationAfterPromotionBecomesUncertain(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	m.Recover(m.PriorDigest)
	if m.State != StateUncertain || m.Outcome != "uncertain" {
		t.Fatalf("contradictory promotion observation = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestOldRouteAfterInterruptedSwitchIsNotPromotion(t *testing.T) {
	m := readyForSwitch(t)
	m.Recover(m.PriorDigest)
	if m.State != StateFailed || m.Outcome != "not_promoted" {
		t.Fatalf("old route recovery = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestRepeatedNotPromotedRecoveryIsIdempotent(t *testing.T) {
	m := readyForSwitch(t)
	m.Recover(m.PriorDigest)
	m.Recover(m.PriorDigest)
	if m.State != StateFailed || m.Outcome != "not_promoted" {
		t.Fatalf("repeated not-promoted recovery = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestRecoveryFromNonRecoveryStateBecomesUncertain(t *testing.T) {
	m := readyForSwitch(t)
	m.State = StateReady
	routeBefore := m.ActualRoute
	m.Recover(m.CandidateDigest)
	if m.State != StateUncertain || m.Outcome != "uncertain" || m.ActualRoute != routeBefore || m.ObservedRoute != m.CandidateDigest {
		t.Fatalf("recovery from ready state = state %q outcome %q actual=%q observed=%q", m.State, m.Outcome, m.ActualRoute, m.ObservedRoute)
	}
}

func TestContradictoryObservationAfterFailedPromotionBecomesUncertain(t *testing.T) {
	m := readyForSwitch(t)
	m.Recover(m.PriorDigest)
	if m.State != StateFailed || m.Outcome != "not_promoted" {
		t.Fatalf("initial failed promotion = state %q outcome %q", m.State, m.Outcome)
	}
	routeBefore := m.ActualRoute
	m.Recover(m.CandidateDigest)
	if m.State != StateUncertain || m.Outcome != "uncertain" || m.ActualRoute != routeBefore || m.ObservedRoute != m.CandidateDigest {
		t.Fatalf("contradictory failed-promotion observation = state %q outcome %q actual=%q observed=%q", m.State, m.Outcome, m.ActualRoute, m.ObservedRoute)
	}
}

func TestUnknownRouteDuringRollbackBecomesUncertain(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	if err := m.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	routeBefore := m.ActualRoute
	m.Recover("unrecognized-release")
	if m.State != StateUncertain || m.Outcome != "uncertain" || m.ActualRoute != routeBefore || m.ObservedRoute != "unrecognized-release" {
		t.Fatalf("unknown rollback observation = state %q outcome %q actual=%q observed=%q", m.State, m.Outcome, m.ActualRoute, m.ObservedRoute)
	}
}
func TestUnknownRouteRemainsUncertain(t *testing.T) {
	m := readyForSwitch(t)
	m.Recover("unrecognized-release")
	if m.State != StateUncertain || m.Outcome != "uncertain" {
		t.Fatalf("unknown route recovery = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestUnrecognizedRouteRemainsUncertainAfterSerializedRestart(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}

	const observedRoute = "unrecognized-release"
	routeBefore := m.ActualRoute
	restarted := restartModel(t, m)
	if restarted.State != StateSwitching || restarted.Outcome != "" || restarted.ActualRoute != routeBefore || restarted.ObservedRoute != restarted.PriorDigest {
		t.Fatalf("switch state after restart = state %q outcome %q actual=%q observed=%q", restarted.State, restarted.Outcome, restarted.ActualRoute, restarted.ObservedRoute)
	}

	restarted.Recover(observedRoute)
	if restarted.State != StateUncertain || restarted.Outcome != "uncertain" || restarted.ActualRoute != routeBefore || restarted.ObservedRoute != observedRoute {
		t.Fatalf("unknown route recovery after switch restart = state %q outcome %q actual=%q observed=%q", restarted.State, restarted.Outcome, restarted.ActualRoute, restarted.ObservedRoute)
	}

	uncertainRestart := restartModel(t, &restarted)
	if uncertainRestart.State != StateUncertain || uncertainRestart.Outcome != "uncertain" || uncertainRestart.ActualRoute != routeBefore || uncertainRestart.ObservedRoute != observedRoute {
		t.Fatalf("uncertain state after restart = state %q outcome %q actual=%q observed=%q", uncertainRestart.State, uncertainRestart.Outcome, uncertainRestart.ActualRoute, uncertainRestart.ObservedRoute)
	}

	uncertainRestart.Recover(observedRoute)
	if uncertainRestart.State != StateUncertain || uncertainRestart.Outcome != "uncertain" || uncertainRestart.ActualRoute != routeBefore || uncertainRestart.ObservedRoute != observedRoute {
		t.Fatalf("repeated unknown route recovery = state %q outcome %q actual=%q observed=%q", uncertainRestart.State, uncertainRestart.Outcome, uncertainRestart.ActualRoute, uncertainRestart.ObservedRoute)
	}
}

func TestRollbackIsSuccessOnlyAfterPriorRouteObserved(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.ActualRoute)
	if err := m.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyRollback(true, true); err != nil {
		t.Fatal(err)
	}
	if m.State != StateRollingBack || m.Outcome != "" {
		t.Fatalf("rollback effect claimed completion: state=%q outcome=%q", m.State, m.Outcome)
	}
	m.Recover(m.ActualRoute)
	if m.State != StateRolledBack || m.Outcome != "rolled_back" {
		t.Fatalf("observed rollback = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestRepeatedRollbackRecoveryIsIdempotent(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	if err := m.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyRollback(true, true); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.PriorDigest)
	m.Recover(m.PriorDigest)
	if m.State != StateRolledBack || m.Outcome != "rolled_back" {
		t.Fatalf("repeated rollback recovery = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestRollbackRecoveryWithIncompleteCandidateProofAfterRestart(t *testing.T) {
	pending := readyForSwitch(t)
	if err := pending.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	pending.Recover(pending.CandidateDigest)
	if err := pending.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	pending.ObservedRoute = pending.PriorDigest // The fresh observation must replace this saved route.

	for _, tc := range []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "candidate verification", mutate: func(m *Model) { m.CandidateVerified = false }},
		{name: "artifact record", mutate: func(m *Model) { m.ArtifactRecorded = false }},
		{name: "candidate started", mutate: func(m *Model) { m.CandidateStarted = false }},
		{name: "health check", mutate: func(m *Model) { m.HealthPassed = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := *pending
			tc.mutate(&snapshot)
			restarted := restartModel(t, &snapshot)
			restarted.Recover(restarted.CandidateDigest)
			if restarted.State != StateUncertain || restarted.Outcome != "uncertain" || restarted.ActualRoute != snapshot.ActualRoute || restarted.ObservedRoute != snapshot.CandidateDigest {
				t.Fatalf("rollback recovery with missing proof = state %q outcome %q actual=%q observed=%q", restarted.State, restarted.Outcome, restarted.ActualRoute, restarted.ObservedRoute)
			}
		})
	}
}

func TestRepeatedRollbackNotObservedRecoveryIsIdempotentAfterSnapshotRoundTrip(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	if err := m.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	if m.State != StateActive || m.Outcome != "rollback_not_observed" {
		t.Fatalf("rollback with candidate route observed = state %q outcome %q", m.State, m.Outcome)
	}

	restarted := restartModel(t, m)
	routeBefore := restarted.ActualRoute
	restarted.Recover(restarted.CandidateDigest)
	if restarted.State != StateActive || restarted.Outcome != "rollback_not_observed" {
		t.Fatalf("repeated candidate observation = state %q outcome %q, want active and rollback_not_observed", restarted.State, restarted.Outcome)
	}
	if restarted.ActualRoute != routeBefore || restarted.ActualRoute != restarted.CandidateDigest {
		t.Fatalf("repeated observation changed simulated route from %q to %q", routeBefore, restarted.ActualRoute)
	}
}

func TestActiveRecoveryRequiresKnownOutcome(t *testing.T) {
	promoted := readyForSwitch(t)
	if err := promoted.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	promoted.Recover(promoted.CandidateDigest)
	rollback := *promoted
	if err := rollback.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	rollback.Recover(rollback.CandidateDigest)
	if promoted.Outcome != "promoted" || rollback.Outcome != "rollback_not_observed" {
		t.Fatalf("unexpected initial outcomes: promotion=%q rollback=%q", promoted.Outcome, rollback.Outcome)
	}
	promoted.Outcome, rollback.Outcome = "", ""
	if *promoted != rollback {
		t.Fatal("expected both histories to have identical records after losing the outcome")
	}

	for _, tc := range []struct {
		name, savedOutcome string
		wantState          State
		wantOutcome        string
	}{
		{"promotion", "promoted", StateActive, "promoted"},
		{"rollback not observed", "rollback_not_observed", StateActive, "rollback_not_observed"},
		{"missing", "", StateUncertain, "uncertain"},
		{"contradictory rollback", "rolled_back", StateUncertain, "uncertain"},
		{"contradictory failed promotion", "not_promoted", StateUncertain, "uncertain"},
		{"contradictory uncertainty", "uncertain", StateUncertain, "uncertain"},
		{"unrecognized", "unrecognized-outcome", StateUncertain, "uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := rollback
			snapshot.Outcome = tc.savedOutcome
			snapshot.ObservedRoute = snapshot.PriorDigest
			restarted := snapshot
			for attempt := 1; attempt <= 2; attempt++ {
				restarted = restartModel(t, &restarted)
				restarted.Recover(snapshot.CandidateDigest)
				if restarted.State != tc.wantState || restarted.Outcome != tc.wantOutcome ||
					restarted.ActualRoute != snapshot.ActualRoute || restarted.ObservedRoute != snapshot.CandidateDigest {
					t.Fatalf("recovery %d with saved outcome %q = state %q outcome %q actual %q observed %q",
						attempt, tc.savedOutcome, restarted.State, restarted.Outcome, restarted.ActualRoute, restarted.ObservedRoute)
				}
			}
		})
	}
}

func TestContradictoryObservationAfterRollbackBecomesUncertain(t *testing.T) {
	m := readyForSwitch(t)
	if err := m.ApplySwitch(); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.CandidateDigest)
	if err := m.RequestRollback(true, true); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyRollback(true, true); err != nil {
		t.Fatal(err)
	}
	m.Recover(m.PriorDigest)
	m.Recover(m.CandidateDigest)
	if m.State != StateUncertain || m.Outcome != "uncertain" {
		t.Fatalf("contradictory rollback observation = state %q outcome %q", m.State, m.Outcome)
	}
}

func TestPriorReleaseMustBeAvailableAndVerifiedForRollback(t *testing.T) {
	tests := []struct {
		name           string
		priorDigest    string
		priorAvailable bool
		priorVerified  bool
	}{
		{name: "unavailable", priorDigest: "release-old", priorAvailable: false, priorVerified: true},
		{name: "unverified", priorDigest: "release-old", priorAvailable: true, priorVerified: false},
		{name: "missing prior digest", priorDigest: "", priorAvailable: true, priorVerified: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := readyForSwitch(t)
			if err := m.ApplySwitch(); err != nil {
				t.Fatal(err)
			}
			m.Recover(m.CandidateDigest)

			m.PriorDigest = tc.priorDigest
			if err := m.RequestRollback(tc.priorAvailable, tc.priorVerified); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("rollback request error = %v, want invalid transition", err)
			}
			if m.State != StateActive || m.ActualRoute != m.CandidateDigest || m.Outcome != "promoted" {
				t.Fatalf("rejected rollback request changed state: state=%q route=%q outcome=%q", m.State, m.ActualRoute, m.Outcome)
			}
		})
	}
}

func TestApplyRollbackRechecksPriorReleaseProof(t *testing.T) {
	proofLoss := []struct {
		name           string
		priorDigest    string
		priorAvailable bool
		priorVerified  bool
	}{
		{name: "prior release unavailable", priorDigest: "release-old", priorAvailable: false, priorVerified: true},
		{name: "prior release unverified", priorDigest: "release-old", priorAvailable: true, priorVerified: false},
		{name: "prior digest lost", priorDigest: "", priorAvailable: true, priorVerified: true},
	}

	for _, tc := range proofLoss {
		t.Run(tc.name, func(t *testing.T) {
			m := readyForSwitch(t)
			if err := m.ApplySwitch(); err != nil {
				t.Fatal(err)
			}
			m.Recover(m.CandidateDigest)
			if err := m.RequestRollback(true, true); err != nil {
				t.Fatal(err)
			}
			m.PriorDigest = tc.priorDigest
			if err := m.ApplyRollback(tc.priorAvailable, tc.priorVerified); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("rollback effect without complete prior-release proof = %v, want invalid transition", err)
			}
			if m.State != StateRollingBack || m.ActualRoute != m.CandidateDigest || m.Outcome != "" {
				t.Fatalf("rejected rollback effect changed state: state=%q route=%q outcome=%q", m.State, m.ActualRoute, m.Outcome)
			}
		})
	}
}

func TestTransitionGuardsRejectCallsOutsideTheirState(t *testing.T) {
	tests := []struct {
		name string
		run  func(*Model) error
	}{
		{name: "request switch outside healthy state", run: func(m *Model) error { return m.RequestSwitch() }},
		{name: "apply switch outside switching state", run: func(m *Model) error { return m.ApplySwitch() }},
		{name: "request rollback outside active state", run: func(m *Model) error { return m.RequestRollback(true, true) }},
		{name: "apply rollback outside rolling-back state", run: func(m *Model) error { return m.ApplyRollback(true, true) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := New("release-old", "release-new", true)
			if err := tc.run(&m); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("out-of-state transition error = %v, want invalid transition", err)
			}
			if m.ActualRoute != m.PriorDigest || m.State != StateReady || m.Outcome != "" {
				t.Fatalf("rejected transition changed model: state=%q route=%q outcome=%q", m.State, m.ActualRoute, m.Outcome)
			}
		})
	}
}

// This test constructs inconsistent in-memory records solely to exercise the guard predicates;
// these states are not reachable through the legal model transition sequence.
func TestRequestSwitchRequiresHealthyCandidateProof(t *testing.T) {
	tests := []struct {
		name              string
		candidateVerified bool
		candidateStarted  bool
		artifactRecorded  bool
		healthPassed      bool
	}{
		{name: "candidate verification missing", candidateVerified: false, candidateStarted: true, artifactRecorded: true, healthPassed: true},
		{name: "candidate start missing", candidateVerified: true, candidateStarted: false, artifactRecorded: true, healthPassed: true},
		{name: "health proof missing", candidateVerified: true, candidateStarted: true, artifactRecorded: true, healthPassed: false},
		{name: "artifact proof missing", candidateVerified: true, candidateStarted: true, artifactRecorded: false, healthPassed: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := New("release-old", "release-new", true)
			m.State = StateHealthy
			m.CandidateVerified = tc.candidateVerified
			m.CandidateStarted = tc.candidateStarted
			m.ArtifactRecorded = tc.artifactRecorded
			m.HealthPassed = tc.healthPassed
			if err := m.RequestSwitch(); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("switch without required proof = %v, want invalid transition", err)
			}
			if m.State != StateHealthy || m.ActualRoute != m.PriorDigest || m.Outcome != "" {
				t.Fatalf("rejected switch changed model: state=%q route=%q outcome=%q", m.State, m.ActualRoute, m.Outcome)
			}
		})
	}
}
func TestAdmissionRetryWithSameKeyAndPayloadReturnsOneJob(t *testing.T) {
	model := NewAdmissionModel()
	request := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	first, err := model.Admit(request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := model.Admit(request)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || model.JobCount() != 1 {
		t.Fatalf("retry created or returned a different job: first=%q second=%q count=%d", first, second, model.JobCount())
	}
}

func TestAdmissionRejectsKeyReuseWithDifferentPayload(t *testing.T) {
	model := NewAdmissionModel()
	request := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	originalID, err := model.Admit(request)
	if err != nil {
		t.Fatal(err)
	}
	changed := request
	changed.PayloadDigest = "digest-b"
	if conflictID, err := model.Admit(changed); conflictID != "" || !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed payload = id %q, error %v; want empty id and idempotency conflict", conflictID, err)
	}
	if retryID, err := model.Admit(request); err != nil || retryID != originalID {
		t.Fatalf("original retry after conflict = id %q, error %v; want original id %q", retryID, err, originalID)
	}
	if conflictID, err := model.Admit(changed); conflictID != "" || !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("repeated changed payload = id %q, error %v; want empty id and idempotency conflict", conflictID, err)
	}
	if model.JobCount() != 1 {
		t.Fatalf("conflict changed job count to %d", model.JobCount())
	}
}

func TestAdmissionKeysAreScopedByTenantAndAppInThisModel(t *testing.T) {
	model := NewAdmissionModel()
	base := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	first, err := model.Admit(base)
	if err != nil {
		t.Fatal(err)
	}
	otherTenant := base
	otherTenant.TenantID = "tenant-b"
	second, err := model.Admit(otherTenant)
	if err != nil {
		t.Fatal(err)
	}
	otherApp := base
	otherApp.AppID = "app-b"
	third, err := model.Admit(otherApp)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || first == third || second == third || model.JobCount() != 3 {
		t.Fatalf("scope separation failed: ids=(%q,%q,%q) count=%d", first, second, third, model.JobCount())
	}
}

func TestAdmissionSameKeyDifferentPayloadAcrossScopesIsIndependent(t *testing.T) {
	model := NewAdmissionModel()
	requests := []AdmissionRequest{
		{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"},
		{TenantID: "tenant-b", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-b"},
		{TenantID: "tenant-a", AppID: "app-b", Key: "request-1", PayloadDigest: "digest-c"},
	}

	jobIDs := make([]string, len(requests))
	for i, request := range requests {
		jobID, err := model.Admit(request)
		if err != nil {
			t.Fatalf("admit request %d in another modeled scope: %v", i, err)
		}
		jobIDs[i] = jobID
	}

	for i, request := range requests {
		retryID, err := model.Admit(request)
		if err != nil {
			t.Fatalf("retry request %d: %v", i, err)
		}
		if retryID != jobIDs[i] {
			t.Errorf("retry %d returned job %q, want original %q", i, retryID, jobIDs[i])
		}
	}

	if jobIDs[0] == jobIDs[1] || jobIDs[0] == jobIDs[2] || jobIDs[1] == jobIDs[2] {
		t.Errorf("different modeled scopes aliased job IDs: %q", jobIDs)
	}
	if got := model.JobCount(); got != len(requests) {
		t.Errorf("job count = %d, want %d", got, len(requests))
	}
}

func TestAdmissionRejectsMissingScopeOrIdempotencyFields(t *testing.T) {
	request := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	fields := []struct {
		name   string
		mutate func(*AdmissionRequest, string)
	}{
		{name: "tenant", mutate: func(r *AdmissionRequest, value string) { r.TenantID = value }},
		{name: "app", mutate: func(r *AdmissionRequest, value string) { r.AppID = value }},
		{name: "key", mutate: func(r *AdmissionRequest, value string) { r.Key = value }},
		{name: "payload digest", mutate: func(r *AdmissionRequest, value string) { r.PayloadDigest = value }},
	}
	values := []struct {
		name  string
		value string
	}{
		{name: "empty", value: ""},
		{name: "ASCII whitespace", value: " \t\r\n"},
		{name: "Unicode whitespace", value: "\u00a0\u2003"},
	}
	for _, field := range fields {
		for _, value := range values {
			t.Run(field.name+"/"+value.name, func(t *testing.T) {
				model := NewAdmissionModel()
				bad := request
				field.mutate(&bad, value.value)
				jobID, err := model.Admit(bad)
				if !errors.Is(err, ErrInvalidAdmission) {
					t.Fatalf("invalid request error = %v, want %v", err, ErrInvalidAdmission)
				}
				if jobID != "" {
					t.Fatalf("invalid request job ID = %q, want empty", jobID)
				}
				if got := model.JobCount(); got != 0 {
					t.Fatalf("invalid request created %d jobs, want 0", got)
				}
			})
		}
	}
}

func TestAdmissionDoesNotNormalizeNonblankValues(t *testing.T) {
	t.Run("scope strings remain distinct", func(t *testing.T) {
		base := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
		variants := []struct {
			name   string
			mutate func(*AdmissionRequest)
		}{
			{name: "tenant", mutate: func(r *AdmissionRequest) { r.TenantID = " tenant-a " }},
			{name: "app", mutate: func(r *AdmissionRequest) { r.AppID = " app-a " }},
			{name: "key", mutate: func(r *AdmissionRequest) { r.Key = " request-1 " }},
		}
		for _, variant := range variants {
			t.Run(variant.name, func(t *testing.T) {
				model := NewAdmissionModel()
				firstID, err := model.Admit(base)
				if err != nil {
					t.Fatalf("admit base request: %v", err)
				}
				changedScope := base
				variant.mutate(&changedScope)
				secondID, err := model.Admit(changedScope)
				if err != nil {
					t.Fatalf("admit request with nonblank surrounding whitespace: %v", err)
				}
				if secondID == firstID {
					t.Fatalf("nonblank %s whitespace normalized into original scope job %q", variant.name, firstID)
				}
				if got := model.JobCount(); got != 2 {
					t.Fatalf("job count = %d, want 2", got)
				}
			})
		}
	})

	t.Run("payload digest comparison preserves original string", func(t *testing.T) {
		model := NewAdmissionModel()
		request := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
		if _, err := model.Admit(request); err != nil {
			t.Fatalf("admit base request: %v", err)
		}
		request.PayloadDigest = " digest-a "
		if jobID, err := model.Admit(request); !errors.Is(err, ErrIdempotencyConflict) || jobID != "" {
			t.Fatalf("padded digest retry = (%q, %v), want empty ID and conflict", jobID, err)
		}
		if got := model.JobCount(); got != 1 {
			t.Fatalf("job count = %d, want 1", got)
		}
	})
}

func TestConcurrentIdenticalAdmissionRetriesReturnOneJob(t *testing.T) {
	model := NewAdmissionModel()
	request := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	const callers = 64
	ids := make(chan string, callers)
	errs := make(chan error, callers)
	var group sync.WaitGroup
	group.Add(callers)
	for range callers {
		go func() {
			defer group.Done()
			id, err := model.Admit(request)
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		}()
	}
	group.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Errorf("concurrent retry failed: %v", err)
	}
	var first string
	count := 0
	for id := range ids {
		if first == "" {
			first = id
		} else if id != first {
			t.Errorf("concurrent retries returned multiple jobs: %q and %q", first, id)
		}
		count++
	}
	if count != callers || model.JobCount() != 1 {
		t.Fatalf("got %d successful callers and %d jobs; want %d and 1", count, model.JobCount(), callers)
	}
}

func TestConcurrentChangedPayloadsUnderOneKeyHaveSingleWinner(t *testing.T) {
	model := NewAdmissionModel()
	base := AdmissionRequest{TenantID: "tenant-a", AppID: "app-a", Key: "request-1", PayloadDigest: "digest-a"}
	const callers = 64
	results := make(chan struct {
		digest string
		id     string
		err    error
	}, callers)
	var group sync.WaitGroup
	group.Add(callers)
	for i := range callers {
		request := base
		if i%2 == 1 {
			request.PayloadDigest = "digest-b"
		}
		go func() {
			defer group.Done()
			id, err := model.Admit(request)
			results <- struct {
				digest string
				id     string
				err    error
			}{digest: request.PayloadDigest, id: id, err: err}
		}()
	}
	group.Wait()
	close(results)
	var winnerDigest, winnerID string
	accepted, conflicts := 0, 0
	for result := range results {
		switch {
		case result.err == nil:
			accepted++
			if winnerDigest == "" {
				winnerDigest, winnerID = result.digest, result.id
			} else if winnerDigest != result.digest || winnerID != result.id {
				t.Errorf("multiple payloads/jobs accepted: (%q,%q) and (%q,%q)", winnerDigest, winnerID, result.digest, result.id)
			}
		case errors.Is(result.err, ErrIdempotencyConflict):
			conflicts++
		default:
			t.Errorf("unexpected admission error: %v", result.err)
		}
	}
	if accepted == 0 || conflicts != callers-accepted || model.JobCount() != 1 {
		t.Fatalf("accepted=%d conflicts=%d jobs=%d; want one winner and one job", accepted, conflicts, model.JobCount())
	}
}
