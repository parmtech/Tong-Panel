package review

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func samplePlan() Plan {
	return Plan{
		ID:                "migration-opaque-1",
		TenantID:          "tenant-opaque-1",
		SourceSHA256:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ParserVersion:     "cpanel-fixture-v1",
		DestinationID:     "host-opaque-1",
		InventoryRevision: "revision-7",
		Actions: []Action{
			{Ref: "step-1", Kind: "create_site", ObjectRef: "site-opaque-1", ExpectedRevision: "fixture-revision-4"},
			{Ref: "step-2", Kind: "reset_mailbox_credential", ObjectRef: "mailbox-opaque-1", DependsOn: []string{"step-1"}},
		},
	}
}

func currentFor(plan Plan, review Review) ExecutionContext {
	return ExecutionContext{
		TenantID:          plan.TenantID,
		DestinationID:     plan.DestinationID,
		InventoryRevision: plan.InventoryRevision,
		PolicyRevision:    review.PolicyRevision,
		PrincipalID:       review.PrincipalID,
		Authorization: AuthorizationResult{
			TenantID:        plan.TenantID,
			DestinationID:   plan.DestinationID,
			PrincipalID:     review.PrincipalID,
			ActionSetSHA256: review.ActionSetSHA256,
			PolicyRevision:  review.PolicyRevision,
			Allowed:         true,
		},
	}
}

func TestRevalidateAcceptsUnchangedReviewedScope(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, " operator-opaque-1 ", "\tpolicy-3\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := Revalidate(plan, review, currentFor(plan, review)); err != nil {
		t.Fatalf("Revalidate() error = %v", err)
	}
}

func TestReviewScopeRoundTripsValidUnicode(t *testing.T) {
	plan := samplePlan()
	const principal = " opérateur-\uFFFD "
	const policy = "\t改訂-\uFFFD\t"
	receipt, err := RecordReview(plan, principal, policy)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Review
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != receipt || decoded.PrincipalID != principal || decoded.PolicyRevision != policy {
		t.Fatalf("review scope changed across JSON round trip: %+v", decoded)
	}
	if err := Revalidate(plan, decoded, currentFor(plan, receipt)); err != nil {
		t.Fatalf("Revalidate() rejected unchanged Unicode scope: %v", err)
	}
}

func TestReviewRejectsInvalidUTF8Scope(t *testing.T) {
	plan := samplePlan()
	receipt, err := RecordReview(plan, "operator", "policy")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, principal, policy string
		want                    error
	}{
		{"malformed principal", "operator-\xff", "policy", ErrAuthorityChanged},
		{"malformed policy revision", "operator", "policy-\xfe", ErrPolicyChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RecordReview(plan, tc.principal, tc.policy)
			if !errors.Is(err, ErrInvalidPlan) || got != (Review{}) {
				t.Errorf("RecordReview() returned (%+v, %v), want empty review and ErrInvalidPlan", got, err)
			}
			malformed := receipt
			malformed.PrincipalID, malformed.PolicyRevision = tc.principal, tc.policy
			if err := Revalidate(plan, malformed, currentFor(plan, malformed)); !errors.Is(err, tc.want) {
				t.Errorf("Revalidate() error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRevalidateRejectsPlanOrActionMutation(t *testing.T) {
	tests := map[string]func(*Plan){
		"source changed":            func(p *Plan) { p.SourceSHA256 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" },
		"plan id changed":           func(p *Plan) { p.ID = "other-migration" },
		"tenant changed":            func(p *Plan) { p.TenantID = "other-tenant" },
		"parser version changed":    func(p *Plan) { p.ParserVersion = "different-parser" },
		"destination changed":       func(p *Plan) { p.DestinationID = "other-host" },
		"expected revision changed": func(p *Plan) { p.Actions[0].ExpectedRevision = "revision-99" },
		"dependency changed":        func(p *Plan) { p.Actions[1].DependsOn = nil },
		"action removed":            func(p *Plan) { p.Actions = p.Actions[:1] },
		"action ref changed":        func(p *Plan) { p.Actions[1].Ref = "step-3" },
		"action target changed":     func(p *Plan) { p.Actions[0].ObjectRef = "other-object" },
		"action kind changed":       func(p *Plan) { p.Actions[1].Kind = "create_site" },
		"action added": func(p *Plan) {
			p.Actions = append(p.Actions, Action{Ref: "step-3", Kind: "create_db", ObjectRef: "db-opaque-1"})
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			plan := samplePlan()
			review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
			if err != nil {
				t.Fatal(err)
			}
			mutate(&plan)
			if err := Revalidate(plan, review, currentFor(plan, review)); !errors.Is(err, ErrPlanChanged) {
				t.Fatalf("Revalidate() error = %v, want ErrPlanChanged", err)
			}
		})
	}
}

func TestRevalidateRejectsChangedAuthority(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*ExecutionContext){
		"tenant":                 func(c *ExecutionContext) { c.TenantID = "other-tenant" },
		"missing tenant":         func(c *ExecutionContext) { c.TenantID = " " },
		"destination":            func(c *ExecutionContext) { c.DestinationID = "other-host" },
		"missing destination":    func(c *ExecutionContext) { c.DestinationID = " " },
		"principal":              func(c *ExecutionContext) { c.PrincipalID = "other-operator" },
		"principal padding":      func(c *ExecutionContext) { c.PrincipalID += " " },
		"missing principal":      func(c *ExecutionContext) { c.PrincipalID = " " },
		"authorized tenant":      func(c *ExecutionContext) { c.Authorization.TenantID = "other-tenant" },
		"authorized destination": func(c *ExecutionContext) { c.Authorization.DestinationID = "other-host" },
		"authorized principal":   func(c *ExecutionContext) { c.Authorization.PrincipalID = "other-operator" },
		"authorized action set":  func(c *ExecutionContext) { c.Authorization.ActionSetSHA256 = "different" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			current := currentFor(plan, review)
			mutate(&current)
			if err := Revalidate(plan, review, current); !errors.Is(err, ErrAuthorityChanged) {
				t.Fatalf("Revalidate() error = %v, want ErrAuthorityChanged", err)
			}
		})
	}
}

func TestRevalidateRejectsStaleDestinationInventory(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	current := currentFor(plan, review)
	current.InventoryRevision = "revision-8"
	if err := Revalidate(plan, review, current); !errors.Is(err, ErrInventoryChanged) {
		t.Fatalf("Revalidate() error = %v, want ErrInventoryChanged", err)
	}
}

func TestRevalidateRejectsStalePlanInventoryRevision(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	plan.InventoryRevision = "revision-8"
	if err := Revalidate(plan, review, currentFor(plan, review)); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("Revalidate() error = %v, want ErrPlanChanged", err)
	}
}

func TestRevalidateRejectsStalePolicyRevision(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*ExecutionContext){
		"context revision is stale": func(current *ExecutionContext) {
			current.PolicyRevision = "policy-4"
		},
		"authorization revision is stale": func(current *ExecutionContext) {
			current.Authorization.PolicyRevision = "policy-4"
		},
		"context revision padding": func(current *ExecutionContext) {
			current.PolicyRevision += "\t"
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			current := currentFor(plan, review)
			mutate(&current)
			if err := Revalidate(plan, review, current); !errors.Is(err, ErrPolicyChanged) {
				t.Fatalf("Revalidate() error = %v, want ErrPolicyChanged", err)
			}
		})
	}
}

func TestRevalidateRequiresCurrentAuthorization(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	current := currentFor(plan, review)
	current.Authorization.Allowed = false
	if err := Revalidate(plan, review, current); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Revalidate() error = %v, want ErrUnauthorized", err)
	}
}

func TestCanonicalHashesIgnoreActionAndDependencyPermutation(t *testing.T) {
	plan := samplePlan()
	plan.ID = "移行-\uFFFD"
	plan.Actions[0].Ref = "étape-1"
	plan.Actions[1].DependsOn[0] = plan.Actions[0].Ref
	plan.Actions = append(plan.Actions, Action{
		Ref: "step-3", Kind: "create_db", ObjectRef: "db-opaque-1",
		DependsOn: []string{plan.Actions[0].Ref, plan.Actions[1].Ref},
	})
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	plan.Actions[0], plan.Actions[2] = plan.Actions[2], plan.Actions[0]
	plan.Actions[0].DependsOn[0], plan.Actions[0].DependsOn[1] = plan.Actions[0].DependsOn[1], plan.Actions[0].DependsOn[0]
	if err := Revalidate(plan, review, currentFor(plan, review)); err != nil {
		t.Fatalf("Revalidate() rejected reordered equivalent plan: %v", err)
	}
}

func TestCanonicalHashesTreatNilAndEmptyDependenciesEquivalently(t *testing.T) {
	nilDependencies := samplePlan()
	nilDependencies.Actions[0].DependsOn = nil
	original, err := RecordReview(nilDependencies, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}

	emptyDependencies := samplePlan()
	emptyDependencies.Actions[0].DependsOn = []string{}
	if emptyDependencies.Actions[0].DependsOn == nil || len(emptyDependencies.Actions[0].DependsOn) != 0 {
		t.Fatal("empty-dependency fixture must be a non-nil empty slice")
	}
	equivalent, err := RecordReview(emptyDependencies, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	if equivalent != original {
		t.Fatalf("review for empty dependencies = %+v, want same receipt as nil dependencies %+v", equivalent, original)
	}
	if err := Revalidate(emptyDependencies, original, currentFor(emptyDependencies, original)); err != nil {
		t.Fatalf("Revalidate() rejected empty dependencies against the nil-dependency review: %v", err)
	}
}

func TestReviewRejectsInvalidUTF8BeforeFingerprinting(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	current := currentFor(plan, review)
	fields := map[string]func(*Plan) *string{
		"plan ID":            func(p *Plan) *string { return &p.ID },
		"tenant ID":          func(p *Plan) *string { return &p.TenantID },
		"source digest":      func(p *Plan) *string { return &p.SourceSHA256 },
		"parser version":     func(p *Plan) *string { return &p.ParserVersion },
		"destination ID":     func(p *Plan) *string { return &p.DestinationID },
		"inventory revision": func(p *Plan) *string { return &p.InventoryRevision },
		"action ref":         func(p *Plan) *string { return &p.Actions[1].Ref },
		"action kind":        func(p *Plan) *string { return &p.Actions[0].Kind },
		"object ref":         func(p *Plan) *string { return &p.Actions[0].ObjectRef },
		"expected revision":  func(p *Plan) *string { return &p.Actions[0].ExpectedRevision },
		"dependency ref":     func(p *Plan) *string { return &p.Actions[1].DependsOn[0] },
	}
	for name, field := range fields {
		t.Run(name, func(t *testing.T) {
			plan := samplePlan()
			value := field(&plan)
			prefix := (*value)[:len(*value)-1]
			// Both bytes would encode as the same JSON replacement character.
			for _, suffix := range []string{"\xfe", "\xff"} {
				*value = prefix + suffix
				got, err := RecordReview(plan, review.PrincipalID, review.PolicyRevision)
				if !errors.Is(err, ErrInvalidPlan) || got != (Review{}) {
					t.Errorf("RecordReview() with byte %x returned (%+v, %v), want empty review and ErrInvalidPlan", suffix, got, err)
				}
				if err := Revalidate(plan, review, current); !errors.Is(err, ErrInvalidPlan) {
					t.Errorf("Revalidate() with byte %x returned %v, want ErrInvalidPlan", suffix, err)
				}
			}
		})
	}
}

func TestRecordReviewDoesNotReorderCallerSlices(t *testing.T) {
	plan := samplePlan()
	plan.Actions[0], plan.Actions[1] = plan.Actions[1], plan.Actions[0]
	plan.Actions = append(plan.Actions, Action{
		Ref: "step-3", Kind: "create_db", ObjectRef: "db-opaque-1", DependsOn: []string{"step-2", "step-1"},
	})
	before := append([]Action(nil), plan.Actions...)
	for i := range before {
		before[i].DependsOn = append([]string(nil), plan.Actions[i].DependsOn...)
	}

	if _, err := RecordReview(plan, "operator-opaque-1", "policy-3"); err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != len(before) {
		t.Fatalf("RecordReview() changed action count from %d to %d", len(before), len(plan.Actions))
	}
	for i := range before {
		if plan.Actions[i].Ref != before[i].Ref {
			t.Errorf("RecordReview() reordered action %d: got %q, want %q", i, plan.Actions[i].Ref, before[i].Ref)
		}
		if len(plan.Actions[i].DependsOn) != len(before[i].DependsOn) {
			t.Errorf("RecordReview() changed dependencies for action %q", before[i].Ref)
			continue
		}
		for j := range before[i].DependsOn {
			if plan.Actions[i].DependsOn[j] != before[i].DependsOn[j] {
				t.Errorf("RecordReview() reordered dependencies for action %q", before[i].Ref)
				break
			}
		}
	}
}

func TestRecordReviewRejectsAmbiguousPlan(t *testing.T) {
	tests := map[string]func(*Plan){
		"malformed digest":             func(p *Plan) { p.SourceSHA256 = "not-a-digest" },
		"uppercase digest":             func(p *Plan) { p.SourceSHA256 = strings.ToUpper(p.SourceSHA256) },
		"short valid hex digest":       func(p *Plan) { p.SourceSHA256 = p.SourceSHA256[:62] },
		"no actions":                   func(p *Plan) { p.Actions = nil },
		"blank action ref":             func(p *Plan) { p.Actions[0].Ref = " " },
		"blank action kind":            func(p *Plan) { p.Actions[0].Kind = "\t" },
		"blank action object ref":      func(p *Plan) { p.Actions[0].ObjectRef = " " },
		"duplicate action ref":         func(p *Plan) { p.Actions[1].Ref = p.Actions[0].Ref },
		"unknown dependency":           func(p *Plan) { p.Actions[1].DependsOn = []string{"missing"} },
		"self dependency":              func(p *Plan) { p.Actions[0].DependsOn = []string{"step-1"} },
		"duplicate dependency":         func(p *Plan) { p.Actions[1].DependsOn = []string{"step-1", "step-1"} },
		"dependency cycle":             func(p *Plan) { p.Actions[0].DependsOn = []string{"step-2"} },
		"missing destination revision": func(p *Plan) { p.InventoryRevision = " " },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			plan := samplePlan()
			mutate(&plan)
			if _, err := RecordReview(plan, "operator-opaque-1", "policy-3"); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("RecordReview() error = %v, want ErrInvalidPlan", err)
			}
		})
	}
}

func TestRecordReviewRejectsThreeActionDependencyCycle(t *testing.T) {
	plan := samplePlan()
	plan.Actions[0].DependsOn = []string{"step-3"}
	plan.Actions = append(plan.Actions, Action{
		Ref:       "step-3",
		Kind:      "create_db",
		ObjectRef: "db-opaque-1",
		DependsOn: []string{"step-2"},
	})

	_, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if !errors.Is(err, ErrInvalidPlan) || !strings.Contains(err.Error(), "action dependencies contain a cycle") {
		t.Fatalf("RecordReview() error = %v, want cycle-specific ErrInvalidPlan", err)
	}
}

func TestReviewRejectsCycleInDisconnectedComponent(t *testing.T) {
	cyclic := samplePlan()
	// The original two actions form a separate acyclic component.
	cyclic.Actions = append(cyclic.Actions,
		Action{Ref: "step-3", Kind: "create_db", ObjectRef: "db-opaque-1", DependsOn: []string{"step-4"}},
		Action{Ref: "step-4", Kind: "create_db_user", ObjectRef: "user-opaque-1", DependsOn: []string{"step-3"}},
	)
	got, err := RecordReview(cyclic, "operator-opaque-1", "policy-3")
	if !errors.Is(err, ErrInvalidPlan) || got != (Review{}) {
		t.Errorf("RecordReview() with disconnected cycle returned (%+v, %v), want empty review and ErrInvalidPlan", got, err)
	}

	repaired := cyclic
	repaired.Actions = append([]Action(nil), cyclic.Actions...)
	repaired.Actions[2].DependsOn = nil // Remove step-3's dependency on step-4.
	receipt, err := RecordReview(repaired, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatalf("RecordReview() after removing one cycle edge: %v", err)
	}
	current := currentFor(repaired, receipt)
	if err := Revalidate(repaired, receipt, current); err != nil {
		t.Fatalf("Revalidate() after removing one cycle edge: %v", err)
	}
	if err := Revalidate(cyclic, receipt, current); !errors.Is(err, ErrInvalidPlan) {
		t.Errorf("Revalidate() with disconnected cycle = %v, want ErrInvalidPlan", err)
	}
}

func TestRevalidateRejectsInconsistentReviewSnapshot(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		mutate func(*Review)
		want   error
	}{
		"migration id":       {mutate: func(r *Review) { r.MigrationID = "other-migration" }, want: ErrPlanChanged},
		"plan digest":        {mutate: func(r *Review) { r.PlanSHA256 = "different" }, want: ErrPlanChanged},
		"action set digest":  {mutate: func(r *Review) { r.ActionSetSHA256 = "different" }, want: ErrPlanChanged},
		"tenant":             {mutate: func(r *Review) { r.TenantID = "other-tenant" }, want: ErrPlanChanged},
		"destination":        {mutate: func(r *Review) { r.DestinationID = "other-host" }, want: ErrPlanChanged},
		"inventory revision": {mutate: func(r *Review) { r.InventoryRevision = "revision-8" }, want: ErrPlanChanged},
		"policy revision":    {mutate: func(r *Review) { r.PolicyRevision = "policy-4" }, want: ErrPolicyChanged},
		"principal":          {mutate: func(r *Review) { r.PrincipalID = "other-operator" }, want: ErrAuthorityChanged},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			inconsistent := review
			test.mutate(&inconsistent)
			if err := Revalidate(plan, inconsistent, currentFor(plan, review)); !errors.Is(err, test.want) {
				t.Fatalf("Revalidate() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestRecordReviewRejectsBlankScope(t *testing.T) {
	plan := samplePlan()
	if _, err := RecordReview(plan, " ", "policy-3"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("RecordReview() with blank principal error = %v, want ErrInvalidPlan", err)
	}
	if _, err := RecordReview(plan, "operator-opaque-1", "\t"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("RecordReview() with blank policy revision error = %v, want ErrInvalidPlan", err)
	}
}

func TestRevalidateRejectsMatchingBlankScope(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, principal, policy string
		want                    error
	}{
		{"empty principal", "", review.PolicyRevision, ErrAuthorityChanged},
		{"whitespace principal", " \t", review.PolicyRevision, ErrAuthorityChanged},
		{"empty policy revision", review.PrincipalID, "", ErrPolicyChanged},
		{"whitespace policy revision", review.PrincipalID, "\t ", ErrPolicyChanged},
	} {
		t.Run(test.name, func(t *testing.T) {
			receipt := review
			receipt.PrincipalID = test.principal
			receipt.PolicyRevision = test.policy
			if err := Revalidate(plan, receipt, currentFor(plan, receipt)); !errors.Is(err, test.want) {
				t.Fatalf("Revalidate() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestRecordReviewRejectsMissingRequiredPlanFields(t *testing.T) {
	tests := map[string]func(*Plan){
		"migration id":       func(p *Plan) { p.ID = " " },
		"tenant id":          func(p *Plan) { p.TenantID = "\t" },
		"parser version":     func(p *Plan) { p.ParserVersion = " " },
		"destination id":     func(p *Plan) { p.DestinationID = "\t" },
		"inventory revision": func(p *Plan) { p.InventoryRevision = " " },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			plan := samplePlan()
			mutate(&plan)
			if _, err := RecordReview(plan, "operator-opaque-1", "policy-3"); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("RecordReview() error = %v, want ErrInvalidPlan", err)
			}
		})
	}
}

func TestRevalidateRejectsIncompleteAuthorizationResult(t *testing.T) {
	plan := samplePlan()
	review, err := RecordReview(plan, "operator-opaque-1", "policy-3")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		mutate func(*ExecutionContext)
		want   error
	}{
		"missing principal": {
			mutate: func(c *ExecutionContext) { c.Authorization.PrincipalID = " " },
			want:   ErrAuthorityChanged,
		},
		"missing tenant binding": {
			mutate: func(c *ExecutionContext) { c.Authorization.TenantID = " " },
			want:   ErrAuthorityChanged,
		},
		"missing destination binding": {
			mutate: func(c *ExecutionContext) { c.Authorization.DestinationID = " " },
			want:   ErrAuthorityChanged,
		},
		"missing action binding": {
			mutate: func(c *ExecutionContext) { c.Authorization.ActionSetSHA256 = "" },
			want:   ErrAuthorityChanged,
		},
		"missing policy revision": {
			mutate: func(c *ExecutionContext) { c.Authorization.PolicyRevision = "" },
			want:   ErrPolicyChanged,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			current := currentFor(plan, review)
			test.mutate(&current)
			if err := Revalidate(plan, review, current); !errors.Is(err, test.want) {
				t.Fatalf("Revalidate() error = %v, want %v", err, test.want)
			}
		})
	}
}
