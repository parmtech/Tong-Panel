# Binary SBOMs for the unsigned developer archive

The developer archive workflow produces one CycloneDX 1.6 JSON SBOM for each
Linux amd64, CGO-disabled `tongd` and `tongctl` binary. It installs the external
generator `github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0`
outside the application module and uses its `bin` mode against the exact files
that are archived. This reads Go build metadata without executing either binary.
The generator's `-std` option includes the Go standard library component.
Its environment explicitly matches the binary build target so generated
package-URL qualifiers describe Linux amd64; build properties record CGO disabled.

The archive contains the following artifacts.

- `bin/tongd` with `sbom/tongd.cdx.json`
- `bin/tongctl` with `sbom/tongctl.cdx.json`
- `sbom/tongd-ui-assets.json` with a supplementary inventory of embedded UI files
- the existing licence and explicit unsigned developer-preview warning

`scripts/verify_binary_sbom.py` compares each SBOM with its corresponding binary
before archiving and again after extraction. A missing or mismatched SBOM fails
the package job. The verifier's regression tests run before tool installation.
The existing archive checksum, extracted-binary process smoke, owner bootstrap
and read-only doctor checks continue to run. The SBOMs are distributed inside the
same checksummed developer archive rather than as unrelated loose files.

Verification binds the binary SHA-256 and expected main package, checks target
and toolchain properties, and compares the complete linked module name/version
inventory and module checksums against `go version -m -json`. Go module `h1`
checksums are compared with their hex representation in the generated SBOM;
these are module-content checksums, not hashes of separately distributed library
binaries. Module replacements are rejected by this developer contract. This
verifier enforces the stated inventory contract, not every CycloneDX schema rule.

The CycloneDX inventories cover dependencies represented in Go binary build metadata.
For the supplementary inventory, `scripts/ui_asset_inventory.py` runs
`go list -json ./cmd/tongd` with the build's Go toolchain, Linux amd64 target
and CGO disabled. It uses the production package's `EmbedFiles` entries under
`ui/`. Schema version 1 records each package-relative path, byte count and
lowercase SHA-256 digest in path order. The workflow compares independently
generated copies before and after the build, then checks the extracted copy
against the pre-build file and the source inventory.

`scripts/verify_served_ui_assets.py` starts the extracted daemon with disposable
state on an OS-selected loopback port. It requests `ui/index.html` at `/` and
checks each expected asset for HTTP 200, the allowed media type, identity
encoding, exact body length and SHA-256. Redirects fail the check. The verifier
hashes response bytes without text decoding. It checks the expected paths only.
HTTP responses cannot establish the absence of additional embedded or served
files in an independently supplied binary.

Full source, licence, operating-system package and deployment inventories remain
outside this evidence. Automated licence detection and third-party licence
approval remain open. The checks use CI-built files. The archive is unsigned,
and its checksum and inventories provide no independent authentication of the
binary, build provenance, reproducibility, production support or release approval.
Development builds carry no release version.

The [`cyclonedx-gomod` v1.12.0 documentation](https://github.com/CycloneDX/cyclonedx-gomod/blob/v1.12.0/README.md#bin)
describes binary mode and its limitations. Signing, comprehensive dependency
licence/NOTICE review, full release inventory and the remaining P1 acceptance
gates remain separate work.
