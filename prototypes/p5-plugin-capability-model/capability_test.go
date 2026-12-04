package capabilitymodel

import "testing"

func TestAllowsRequiresExactEnabledGrant(t *testing.T) {
	grant := Grant{
		Enabled:    true,
		PluginID:   "plugin.example",
		InstallID:  "install-7",
		TenantID:   "tenant-a",
		ResourceID: "site-3",
		Capability: "site.read",
	}
	request := Request{
		PluginID:   "plugin.example",
		InstallID:  "install-7",
		TenantID:   "tenant-a",
		ResourceID: "site-3",
		Capability: "site.read",
	}
	paddedInstall := grant
	paddedInstall.InstallID = " install-7 "
	patternCapabilityGrant := grant
	patternCapabilityGrant.Capability = "site.*"
	patternCapabilityRequest := request
	patternCapabilityRequest.Capability = "site.*"
	tests := []struct {
		name    string
		grant   Grant
		request Request
		want    bool
	}{
		{name: "exact enabled scope", grant: grant, request: request, want: true},
		{name: "exact padded installation", grant: paddedInstall, request: setRequestInstall(request, " install-7 "), want: true},
		{name: "different installation padding", grant: paddedInstall, request: request},
		{name: "disabled grant", grant: setEnabled(grant, false), request: request},
		{name: "wrong plugin", grant: grant, request: setRequestPlugin(request, "plugin.other")},
		{name: "wrong installation", grant: grant, request: setRequestInstall(request, "install-8")},
		{name: "wrong tenant", grant: grant, request: setRequestTenant(request, "tenant-b")},
		{name: "wrong resource", grant: grant, request: setRequestResource(request, "site-4")},
		{name: "wrong capability", grant: grant, request: setRequestCapability(request, "site.write")},
		{name: "pattern-like capability is not a wildcard", grant: patternCapabilityGrant, request: request},
		{name: "pattern-like capability matches only literally", grant: patternCapabilityGrant, request: patternCapabilityRequest, want: true},
		{name: "empty grant tenant", grant: setGrantTenant(grant, ""), request: request},
		{name: "empty request resource", grant: grant, request: setRequestResource(request, "")},
		{name: "wildcard grant tenant", grant: setGrantTenant(grant, "*"), request: request},
		{name: "wildcard request capability", grant: grant, request: setRequestCapability(request, "*")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Allows(tt.grant, tt.request); got != tt.want {
				t.Fatalf("Allows(%+v, %+v) = %t, want %t", tt.grant, tt.request, got, tt.want)
			}
		})
	}
}

func TestAllowsDeniesMatchingInvalidBindings(t *testing.T) {
	valid := Request{PluginID: "p", InstallID: "i", TenantID: "t", ResourceID: "r", Capability: "c"}
	for _, invalid := range []struct{ name, value string }{
		{"empty", ""},
		{"whitespace only", " \t"},
		{"Unicode whitespace only", "\u00a0\u2003"},
		{"wildcard", "*"},
	} {
		bindings := []struct {
			name    string
			request Request
		}{
			{"plugin", setRequestPlugin(valid, invalid.value)},
			{"installation", setRequestInstall(valid, invalid.value)},
			{"tenant", setRequestTenant(valid, invalid.value)},
			{"resource", setRequestResource(valid, invalid.value)},
			{"capability", setRequestCapability(valid, invalid.value)},
		}
		for _, binding := range bindings {
			t.Run(binding.name+"/"+invalid.name, func(t *testing.T) {
				request := binding.request
				grant := Grant{
					Enabled:    true,
					PluginID:   request.PluginID,
					InstallID:  request.InstallID,
					TenantID:   request.TenantID,
					ResourceID: request.ResourceID,
					Capability: request.Capability,
				}
				if Allows(grant, request) {
					t.Fatalf("allowed matching %s binding %q", binding.name, invalid.value)
				}
			})
		}
	}
}

func TestDisableRevokesEveryRequestForGrant(t *testing.T) {
	grant := Grant{Enabled: true, PluginID: "p", InstallID: "i", TenantID: "t", ResourceID: "r", Capability: "c"}
	request := Request{PluginID: "p", InstallID: "i", TenantID: "t", ResourceID: "r", Capability: "c"}
	if !Allows(grant, request) {
		t.Fatal("control request must be allowed before disable")
	}
	grant.Enabled = false
	for n := 0; n < 100; n++ {
		if Allows(grant, request) {
			t.Fatalf("request %d remained authorized after disable", n)
		}
	}
}

func TestDisableLeavesOtherPluginInstallationAuthorized(t *testing.T) {
	grantA := Grant{
		Enabled: true, PluginID: "plugin-a", InstallID: "install-a",
		TenantID: "tenant", ResourceID: "site", Capability: "site.read",
	}
	grantB := grantA
	grantB.PluginID, grantB.InstallID = "plugin-b", "install-b"
	requestA := Request{
		PluginID: grantA.PluginID, InstallID: grantA.InstallID,
		TenantID: grantA.TenantID, ResourceID: grantA.ResourceID, Capability: grantA.Capability,
	}
	requestB := requestA
	requestB.PluginID, requestB.InstallID = grantB.PluginID, grantB.InstallID

	checkAccess := func(grant Grant, request Request, want bool) {
		t.Helper()
		if got := Allows(grant, request); got != want {
			t.Fatalf("grant %s (enabled=%t), request %s: Allows() = %t, want %t",
				grant.InstallID, grant.Enabled, request.InstallID, got, want)
		}
	}
	checkAccess(grantA, requestA, true)
	checkAccess(grantB, requestB, true)
	checkAccess(grantA, requestB, false)
	checkAccess(grantB, requestA, false)

	grantA.Enabled = false
	checkAccess(grantA, requestA, false)
	checkAccess(grantB, requestB, true)
	checkAccess(grantA, requestA, false)
	checkAccess(grantA, requestB, false)
	checkAccess(grantB, requestA, false)
}

func TestDisableLeavesSiblingInstallationOfSamePluginAuthorized(t *testing.T) {
	grantA := Grant{
		Enabled: true, PluginID: "plugin", InstallID: "install-a",
		TenantID: "tenant", ResourceID: "site", Capability: "site.read",
	}
	grantB := grantA
	grantB.InstallID = "install-b"
	requestA := Request{
		PluginID: grantA.PluginID, InstallID: grantA.InstallID,
		TenantID: grantA.TenantID, ResourceID: grantA.ResourceID, Capability: grantA.Capability,
	}
	requestB := requestA
	requestB.InstallID = grantB.InstallID

	checkAccess := func(grant Grant, request Request, want bool) {
		t.Helper()
		if got := Allows(grant, request); got != want {
			t.Fatalf("grant %s (enabled=%t), request %s: Allows() = %t, want %t",
				grant.InstallID, grant.Enabled, request.InstallID, got, want)
		}
	}
	checkAccess(grantA, requestA, true)
	checkAccess(grantB, requestB, true)
	checkAccess(grantA, requestB, false)
	checkAccess(grantB, requestA, false)

	grantA.Enabled = false
	checkAccess(grantA, requestA, false)
	checkAccess(grantB, requestB, true)
	checkAccess(grantA, requestB, false)
	checkAccess(grantB, requestA, false)
}

func setEnabled(grant Grant, enabled bool) Grant      { grant.Enabled = enabled; return grant }
func setGrantTenant(grant Grant, tenant string) Grant { grant.TenantID = tenant; return grant }
func setRequestPlugin(request Request, plugin string) Request {
	request.PluginID = plugin
	return request
}
func setRequestInstall(request Request, install string) Request {
	request.InstallID = install
	return request
}
func setRequestTenant(request Request, tenant string) Request {
	request.TenantID = tenant
	return request
}
func setRequestResource(request Request, resource string) Request {
	request.ResourceID = resource
	return request
}
func setRequestCapability(request Request, capability string) Request {
	request.Capability = capability
	return request
}
