package supportbundle

import (
	"encoding/json"
	"strings"
	"testing"
)

func completeFacts() Facts {
	return Facts{
		OSRelease: "ID=ubuntu\nVERSION_ID=\"24.04\"\n", GOOS: "linux", Arch: "amd64",
		MemoryKnown: true, MemAvailableKB: 2 * 1024 * 1024,
		DiskKnown: true, DiskAvailableBytes: 12 * 1024 * 1024 * 1024,
		PortsKnown: true,
	}
}

func TestBuildRetainsOnlyApprovedFactsAndIsDeterministic(t *testing.T) {
	facts := completeFacts()
	facts.OSRelease += "PRETTY_NAME=private-hostname\nSECRET=private-token\n"
	first, err := json.Marshal(Build(facts))
	if err != nil {
		t.Fatal(err)
	}
	second, _ := json.Marshal(Build(facts))
	if string(first) != string(second) || len(first) > 4096 {
		t.Fatal("support export must be deterministic and bounded")
	}
	for _, forbidden := range []string{"private-hostname", "private-token", "PRETTY_NAME", "SECRET", "MemAvailableKB", "2147483648", "12884901888"} {
		if strings.Contains(string(first), forbidden) {
			t.Fatal("support export included non-allowlisted input")
		}
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(first, &object); err != nil || len(object) != 5 {
		t.Fatal("unexpected top-level export schema")
	}
	for _, key := range []string{"schema_version", "notice", "collection", "platform", "diagnostics"} {
		if _, exists := object[key]; !exists {
			t.Fatal("missing expected schema field")
		}
	}
	bundle := Build(facts)
	if bundle.SchemaVersion != 1 || bundle.Notice != Notice || bundle.Collection.Status != "complete" || bundle.Collection.Code != "facts_collected" ||
		bundle.Platform != (Platform{OS: "linux", Arch: "amd64", Distribution: "ubuntu", Version: "24.04"}) ||
		bundle.Diagnostics != (Diagnostics{OS: "lab_candidate", Memory: "adequate", Disk: "adequate", WebPorts: "not_seen"}) {
		t.Fatal("unexpected normalised support facts")
	}
}

func TestBuildDoesNotExportInjectedIdentifiersOrEnvironment(t *testing.T) {
	const sentinel = "credential-canary-never-export"
	t.Setenv("TONG_DEV_TOKEN", sentinel)
	facts := completeFacts()
	facts.OSRelease = "ID=" + sentinel + "\nVERSION_ID=" + sentinel + "\nNAME=" + sentinel + "\n"
	facts.GOOS, facts.Arch = sentinel, sentinel
	encoded, err := json.Marshal(Build(facts))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), sentinel) {
		t.Fatal("credential canary escaped the support allowlist")
	}
	if Build(facts).Platform != (Platform{OS: "other", Arch: "other", Distribution: "other", Version: "other"}) {
		t.Fatal("unrecognised strings must become static other markers")
	}
}

func TestDistributionPairsMalformedAndOversizeFacts(t *testing.T) {
	const prefix = "ID=ubuntu\nVERSION_ID=24.04\n#"
	atLimit := prefix + strings.Repeat("x", 64*1024-len(prefix))
	for _, test := range []struct {
		name, raw, distribution, version, status string
	}{
		{"debian", "ID='debian'\nVERSION_ID=12", "debian", "12", "lab_candidate"},
		{"quoted Ubuntu and unrelated quote", "PRETTY_NAME=private-token's Linux\nID=\"ubuntu\"\nVERSION_ID='24.04'", "ubuntu", "24.04", "lab_candidate"},
		{"literal quote inside quoted value", "ID=\"vendor's-linux\"\nVERSION_ID=12", "other", "other", "outside_lab_targets"},
		{"unsupported version", "ID=ubuntu\nVERSION_ID=private-token", "ubuntu", "other", "outside_lab_targets"},
		{"crossed version", "ID=debian\nVERSION_ID=24.04", "debian", "other", "outside_lab_targets"},
		{"unrecognised", "ID=private-token\nVERSION_ID=12", "other", "other", "outside_lab_targets"},
		{"missing", "", "unknown", "unknown", "unknown"},
		{"malformed", "ID=ubuntu", "unknown", "unknown", "unknown"},
		{"empty quoted ID", "ID=\"\"\nVERSION_ID=12\nPRETTY_NAME=private-token", "unknown", "unknown", "unknown"},
		{"empty quoted version", "ID=debian\nVERSION_ID=''\nPRETTY_NAME=private-token", "unknown", "unknown", "unknown"},
		{"duplicate", "ID=ubuntu\nID=debian\nVERSION_ID=12", "unknown", "unknown", "unknown"},
		{"duplicate version", "ID=debian\nVERSION_ID='12'\nVERSION_ID=12", "unknown", "unknown", "unknown"},
		{"unclosed quote", "ID=ubuntu\nVERSION_ID=\"24.04", "unknown", "unknown", "unknown"},
		{"trailing ID quote", "ID=ubuntu'\nVERSION_ID=24.04", "unknown", "unknown", "unknown"},
		{"trailing version quote", "ID=debian\nVERSION_ID=12\"", "unknown", "unknown", "unknown"},
		{"embedded ID quote", "ID=ub'untu\nVERSION_ID=24.04", "unknown", "unknown", "unknown"},
		{"embedded version quote", "ID=debian\nVERSION_ID=1\"2", "unknown", "unknown", "unknown"},
		{"adjacent quoted fragments", "ID='ubu''ntu'\nVERSION_ID=24.04", "unknown", "unknown", "unknown"},
		{"extra closing delimiter", "ID=debian\nVERSION_ID=\"12\"\"", "unknown", "unknown", "unknown"},
		{"text after quoted value", "ID=ubuntu\nVERSION_ID=\"24.04\"private-token", "unknown", "unknown", "unknown"},
		{"mismatched delimiters", "ID='ubuntu\"\nVERSION_ID=24.04", "unknown", "unknown", "unknown"},
		{"at size limit", atLimit, "ubuntu", "24.04", "lab_candidate"},
		{"oversize", atLimit + "x", "unknown", "unknown", "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := completeFacts()
			facts.OSRelease = test.raw
			bundle := Build(facts)
			if bundle.Platform.Distribution != test.distribution || bundle.Platform.Version != test.version || bundle.Diagnostics.OS != test.status {
				t.Errorf("distribution, version, OS diagnostic = %q, %q, %q, want %q, %q, %q",
					bundle.Platform.Distribution, bundle.Platform.Version, bundle.Diagnostics.OS,
					test.distribution, test.version, test.status)
			}
			wantCollection := Collection{Status: "complete", Code: "facts_collected"}
			if test.status == "unknown" {
				wantCollection = Collection{Status: "partial", Code: "facts_incomplete"}
			}
			if bundle.Collection != wantCollection {
				t.Errorf("collection = %#v, want %#v", bundle.Collection, wantCollection)
			}
			encoded, err := json.Marshal(bundle)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "private-token") {
				t.Error("support export included non-allowlisted OS metadata")
			}
		})
	}
}

func TestBuildKeepsUnknownAndPartialFactsDistinctFromAdequate(t *testing.T) {
	unknown := Build(Facts{})
	if unknown.Collection != (Collection{Status: "partial", Code: "facts_incomplete"}) ||
		unknown.Diagnostics != (Diagnostics{OS: "unknown", Memory: "unknown", Disk: "unknown", WebPorts: "unknown"}) {
		t.Fatal("unknown host facts must not look adequate")
	}
	facts := completeFacts()
	facts.CollectionFailed = true
	facts.MemoryKnown = false
	facts.MemAvailableKB = 99 * 1024 * 1024 // ignored while unknown
	facts.DiskAvailableBytes = 1
	facts.TCP443Listening = true
	bundle := Build(facts)
	if bundle.Collection.Status != "partial" || bundle.Diagnostics.Memory != "unknown" || bundle.Diagnostics.Disk != "low" || bundle.Diagnostics.WebPorts != "in_use" {
		t.Fatal("partial known readings must survive without inventing missing facts")
	}
	facts.MemoryKnown = true
	facts.MemAvailableKB = 1
	facts.PortsKnown = false
	bundle = Build(facts)
	if bundle.Diagnostics.Memory != "low" || bundle.Diagnostics.WebPorts != "unknown" {
		t.Fatal("unknown port collection must not claim absence of a listener")
	}
}

func TestBuildMarksFailedCollectionPartialWithKnownFacts(t *testing.T) {
	facts := completeFacts()
	facts.CollectionFailed = true
	bundle := Build(facts)

	if bundle.Collection != (Collection{Status: "partial", Code: "facts_incomplete"}) {
		t.Fatalf("collection = %#v, want partial facts_incomplete", bundle.Collection)
	}
	if bundle.Platform != (Platform{OS: "linux", Arch: "amd64", Distribution: "ubuntu", Version: "24.04"}) {
		t.Fatalf("known platform facts changed after collection failure: %#v", bundle.Platform)
	}
	if bundle.Diagnostics != (Diagnostics{OS: "lab_candidate", Memory: "adequate", Disk: "adequate", WebPorts: "not_seen"}) {
		t.Fatalf("known diagnostic classifications changed after collection failure: %#v", bundle.Diagnostics)
	}
}

// These checks pin current diagnostic classifications; they do not certify a supported host profile.
func TestBuildClassifiesCurrentMemoryAndDiskBoundaries(t *testing.T) {
	const memoryBoundaryKB uint64 = 1024 * 1024
	const diskBoundaryBytes uint64 = 8 * 1024 * 1024 * 1024

	tests := []struct {
		name           string
		memoryKnown    bool
		memoryKB       uint64
		diskKnown      bool
		diskBytes      uint64
		wantMemory     string
		wantDisk       string
		wantCollection Collection
	}{
		{
			name:        "below current boundaries",
			memoryKnown: true, memoryKB: memoryBoundaryKB - 1,
			diskKnown: true, diskBytes: diskBoundaryBytes - 1,
			wantMemory: "low", wantDisk: "low",
			wantCollection: Collection{Status: "complete", Code: "facts_collected"},
		},
		{
			name:        "at current boundaries",
			memoryKnown: true, memoryKB: memoryBoundaryKB,
			diskKnown: true, diskBytes: diskBoundaryBytes,
			wantMemory: "adequate", wantDisk: "adequate",
			wantCollection: Collection{Status: "complete", Code: "facts_collected"},
		},
		{
			name:        "unknown memory ignores supplied value",
			memoryKnown: false, memoryKB: memoryBoundaryKB * 2,
			diskKnown: true, diskBytes: diskBoundaryBytes,
			wantMemory: "unknown", wantDisk: "adequate",
			wantCollection: Collection{Status: "partial", Code: "facts_incomplete"},
		},
		{
			name:        "unknown disk ignores supplied value",
			memoryKnown: true, memoryKB: memoryBoundaryKB,
			diskKnown: false, diskBytes: diskBoundaryBytes * 2,
			wantMemory: "adequate", wantDisk: "unknown",
			wantCollection: Collection{Status: "partial", Code: "facts_incomplete"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facts := completeFacts()
			facts.MemoryKnown = test.memoryKnown
			facts.MemAvailableKB = test.memoryKB
			facts.DiskKnown = test.diskKnown
			facts.DiskAvailableBytes = test.diskBytes

			bundle := Build(facts)
			if bundle.Diagnostics.Memory != test.wantMemory || bundle.Diagnostics.Disk != test.wantDisk {
				t.Fatalf("diagnostics = memory %q, disk %q; want %q, %q",
					bundle.Diagnostics.Memory, bundle.Diagnostics.Disk, test.wantMemory, test.wantDisk)
			}
			if bundle.Collection != test.wantCollection {
				t.Fatalf("collection = %#v; want %#v", bundle.Collection, test.wantCollection)
			}
		})
	}
}

func TestBuildReportsWebPortsOnlyWhenObservationIsKnown(t *testing.T) {
	tests := []struct {
		name           string
		known          bool
		tcp80          bool
		tcp443         bool
		wantStatus     string
		wantCollection Collection
	}{
		{name: "known clear", known: true, wantStatus: "not_seen", wantCollection: Collection{Status: "complete", Code: "facts_collected"}},
		{name: "known HTTP listener", known: true, tcp80: true, wantStatus: "in_use", wantCollection: Collection{Status: "complete", Code: "facts_collected"}},
		{name: "known HTTPS listener", known: true, tcp443: true, wantStatus: "in_use", wantCollection: Collection{Status: "complete", Code: "facts_collected"}},
		{name: "unknown despite HTTP value", tcp80: true, wantStatus: "unknown", wantCollection: Collection{Status: "partial", Code: "facts_incomplete"}},
		{name: "unknown despite HTTPS value", tcp443: true, wantStatus: "unknown", wantCollection: Collection{Status: "partial", Code: "facts_incomplete"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facts := completeFacts()
			facts.PortsKnown = test.known
			facts.TCP80Listening = test.tcp80
			facts.TCP443Listening = test.tcp443

			bundle := Build(facts)
			if bundle.Diagnostics.WebPorts != test.wantStatus || bundle.Collection != test.wantCollection {
				t.Fatalf("web ports = %q, collection = %#v; want %q, %#v",
					bundle.Diagnostics.WebPorts, bundle.Collection, test.wantStatus, test.wantCollection)
			}
		})
	}
}

func TestBuildDoesNotCertifyOtherRuntimeTargets(t *testing.T) {
	for _, change := range []func(*Facts){
		func(f *Facts) { f.Arch = "arm64" },
		func(f *Facts) { f.GOOS = "darwin" },
	} {
		facts := completeFacts()
		change(&facts)
		if Build(facts).Diagnostics.OS != "outside_lab_targets" {
			t.Fatal("other runtime targets must not become lab candidates")
		}
	}
}
