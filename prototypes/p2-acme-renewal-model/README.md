# P2 ACME renewal selection model (synthetic only)

This standalone Python-standard-library model captures a proposed safety
invariant from [issue #150](https://github.com/parmtech/Tong-Panel/issues/150):
a failed or unresolved renewal does not replace the prior known-good
certificate reference, and a replacement candidate is selected only when
synthetic tenant/site identity, requested DNS names, and injected chain,
hostname, and key-match observations all agree.

The inputs are immutable strings, tuples, enums, and booleans. No certificate,
private key, account credential, CA request, DNS query, filesystem state, host
installation, serving state, scheduler, or retry loop exists in this model.
The verification booleans are test-fixture observations; this code does not
perform certificate validation. DNS names are compared as exact strings in an
order-independent set; no DNS case, wildcard, or other canonicalization is
provided. Exact-set equality is only this fixture's proposed predicate; the
production SAN inclusion/equality rule, name parsing, IDNA handling, and
wildcard policy remain undecided under issue #150. The model defines no identifier format,
renewal interval, retry budget, CA profile, authorization, key custody, or
activation/install procedure.

This is an acceptance-preparation fixture, not renewal implementation,
production behavior, owner/security approval, or P2 acceptance. Issue #150
remains design-only and the real certificate operation is gated by recorded
P0/P1 decisions and the certificate operation/key-custody contract.

Run the focused standard-library tests from this directory:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s . -p 'test_*.py' -v
```
