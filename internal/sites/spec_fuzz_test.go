package sites

import (
	"errors"
	"path"
	"strings"
	"testing"
)

const (
	domainFuzzInputLimit   = 1024
	domainFuzzAliasesLimit = 2048
	domainFuzzRootLimit    = 256
	domainFuzzTenantID     = "tenant-fuzz"
	domainFuzzSiteID       = "site-fuzz"
	domainFuzzDocumentRoot = "sites/site-fuzz/public"
)

func FuzzNormalizeDomain(f *testing.F) {
	seeds := normalizeDomainFuzzSeeds()
	for _, seed := range seeds {
		f.Add(seed.input)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > domainFuzzInputLimit {
			return
		}

		got, err := NormalizeDomain(input)
		for _, seed := range seeds {
			if input != seed.input {
				continue
			}
			if seed.wantValid && err != nil {
				t.Fatalf("valid %s seed rejected: got %q, err %v", seed.name, got, err)
			}
			if !seed.wantValid && (!errors.Is(err, ErrInvalidDomain) || got != "") {
				t.Fatalf("invalid %s seed accepted: got %q, err %v", seed.name, got, err)
			}
			break
		}
		if err != nil {
			return
		}
		for i := 0; i < len(input); i++ {
			if input[i] > 0x7f {
				t.Fatalf("accepted non-ASCII input %q as %q", input, got)
			}
		}
		assertFuzzCanonicalDomain(t, got)
	})
}

func FuzzSiteSpecValidate(f *testing.F) {
	seeds := siteSpecFuzzSeeds()
	for _, seed := range seeds {
		f.Add(seed.primary, seed.aliases, seed.documentRoot)
	}
	f.Fuzz(func(t *testing.T, primary, rawAliases, documentRoot string) {
		if len(primary) > domainFuzzInputLimit ||
			len(rawAliases) > domainFuzzAliasesLimit ||
			len(documentRoot) > domainFuzzRootLimit {
			return
		}

		var aliases []string
		if rawAliases != "" {
			aliases = strings.Split(rawAliases, ",")
		}
		input := SiteSpec{
			TenantID:      domainFuzzTenantID,
			SiteID:        domainFuzzSiteID,
			PrimaryDomain: primary,
			Aliases:       aliases,
			DocumentRoot:  documentRoot,
		}
		got, err := input.Validate()
		for _, seed := range seeds {
			if primary != seed.primary || rawAliases != seed.aliases || documentRoot != seed.documentRoot {
				continue
			}
			if seed.wantValid && err != nil {
				t.Fatalf("valid %s seed rejected: %v", seed.name, err)
			}
			if !seed.wantValid && !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("invalid %s seed accepted: %#v", seed.name, got)
			}
			break
		}
		if err != nil {
			if !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("validation error = %v, want ErrInvalidSpec", err)
			}
			if got.TenantID != "" || got.SiteID != "" || got.PrimaryDomain != "" ||
				got.Aliases != nil || got.DocumentRoot != "" {
				t.Fatalf("failed validation returned a non-zero spec: %#v", got)
			}
			return
		}

		if got.TenantID != input.TenantID || got.SiteID != input.SiteID {
			t.Fatalf("accepted spec identifiers changed: tenant=%q site=%q", got.TenantID, got.SiteID)
		}
		wantPrimary, primaryErr := NormalizeDomain(input.PrimaryDomain)
		if primaryErr != nil || got.PrimaryDomain != wantPrimary {
			t.Fatalf("accepted primary domain = %q, want normalized %q (normalization error %v)", got.PrimaryDomain, wantPrimary, primaryErr)
		}
		assertFuzzCanonicalDomain(t, got.PrimaryDomain)
		if len(got.Aliases) > MaxAliases {
			t.Fatalf("accepted spec has %d aliases, max is %d", len(got.Aliases), MaxAliases)
		}
		if len(got.Aliases) != len(aliases) {
			t.Fatalf("accepted spec has %d aliases, want %d", len(got.Aliases), len(aliases))
		}
		seen := map[string]struct{}{got.PrimaryDomain: {}}
		for index, alias := range got.Aliases {
			wantAlias, aliasErr := NormalizeDomain(aliases[index])
			if aliasErr != nil || alias != wantAlias {
				t.Fatalf("accepted alias %d = %q, want normalized %q (normalization error %v)", index, alias, wantAlias, aliasErr)
			}
			assertFuzzCanonicalDomain(t, alias)
			if _, exists := seen[alias]; exists {
				t.Fatalf("accepted spec contains duplicate normalized domain %q", alias)
			}
			seen[alias] = struct{}{}
		}

		if got.DocumentRoot != input.DocumentRoot || got.DocumentRoot != domainFuzzDocumentRoot ||
			path.IsAbs(got.DocumentRoot) || path.Clean(got.DocumentRoot) != got.DocumentRoot ||
			strings.Contains(got.DocumentRoot, `\`) {
			t.Fatalf("accepted spec has unsafe document root %q", got.DocumentRoot)
		}
	})
}

type domainFuzzSeed struct {
	name      string
	input     string
	wantValid bool
}

func normalizeDomainFuzzSeeds() []domainFuzzSeed {
	return []domainFuzzSeed{
		{name: "valid ASCII", input: "example.test", wantValid: true},
		{name: "case variant", input: "Example.COM", wantValid: true},
		{name: "single trailing dot", input: "www.Example.com.", wantValid: true},
		{name: "ASCII punycode", input: "xn--bcher-kva.example", wantValid: true},
		{name: "empty label", input: "example..com"},
		{name: "leading hyphen", input: "-bad.example"},
		{name: "trailing hyphen", input: "bad-.example"},
		{name: "separator", input: "example/com"},
		{name: "multiple trailing dots", input: "example.com.."},
		{name: "IPv4 address", input: "127.0.0.1"},
		{name: "IPv6 address", input: "2001:db8::1"},
		{name: "Unicode label", input: "bücher.example"},
		{name: "Unicode character", input: "éxample.com"},
		{name: "Kelvin sign folds to k", input: "\u212A.example"},
		{name: "dotted capital I folds to i", input: "\u0130.example."},
	}
}

type siteSpecFuzzSeed struct {
	name         string
	primary      string
	aliases      string
	documentRoot string
	wantValid    bool
}

func siteSpecFuzzSeeds() []siteSpecFuzzSeed {
	seeds := make([]siteSpecFuzzSeed, 0, len(normalizeDomainFuzzSeeds())+7)
	for _, seed := range normalizeDomainFuzzSeeds() {
		seeds = append(seeds, siteSpecFuzzSeed{
			name:         seed.name,
			primary:      seed.input,
			documentRoot: domainFuzzDocumentRoot,
			wantValid:    seed.wantValid,
		})
	}
	return append(seeds,
		siteSpecFuzzSeed{
			name:         "normalized aliases",
			primary:      "Example.COM.",
			aliases:      "WWW.Example.com,cdn.example.com",
			documentRoot: domainFuzzDocumentRoot,
			wantValid:    true,
		},
		siteSpecFuzzSeed{
			name:         "primary repeated as alias",
			primary:      "example.test",
			aliases:      "EXAMPLE.test.",
			documentRoot: domainFuzzDocumentRoot,
		},
		siteSpecFuzzSeed{
			name:         "duplicate normalized aliases",
			primary:      "example.test",
			aliases:      "alias.example.test,ALIAS.example.test.",
			documentRoot: domainFuzzDocumentRoot,
		},
		siteSpecFuzzSeed{
			name:         "malformed alias",
			primary:      "example.test",
			aliases:      "bad..example",
			documentRoot: domainFuzzDocumentRoot,
		},
		siteSpecFuzzSeed{
			name:         "path traversal root",
			primary:      "example.test",
			documentRoot: "../outside",
		},
		siteSpecFuzzSeed{
			name:         "absolute root",
			primary:      "example.test",
			documentRoot: "/srv/site/public",
		},
		siteSpecFuzzSeed{
			name:         "backslash root",
			primary:      "example.test",
			documentRoot: `sites\site-fuzz\public`,
		},
	)
}

func assertFuzzCanonicalDomain(t *testing.T, domain string) {
	t.Helper()
	if domain == "" || len(domain) > 253 || strings.HasSuffix(domain, ".") {
		t.Fatalf("normalized domain has invalid shape: %q", domain)
	}
	for index := 0; index < len(domain); index++ {
		if domain[index] > 0x7f {
			t.Fatalf("normalized domain is not ASCII: %q", domain)
		}
	}
	if domain != strings.ToLower(domain) {
		t.Fatalf("normalized domain is not lower-case: %q", domain)
	}
	got, err := NormalizeDomain(domain)
	if err != nil || got != domain {
		t.Fatalf("normalization is not idempotent for %q: got %q, err %v", domain, got, err)
	}
}
