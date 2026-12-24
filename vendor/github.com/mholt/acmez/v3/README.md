acmez - ACME client library for Go
==================================

[![godoc](https://pkg.go.dev/badge/github.com/mholt/acmez/v3)](https://pkg.go.dev/github.com/mholt/acmez/v3)

ACMEz ("ack-measy" or "acme-zee", whichever you prefer) is a fully-compliant [RFC 8555](https://tools.ietf.org/html/rfc8555) (ACME) implementation in pure Go. It is lightweight, has an elegant Go API, and its retry logic is highly robust against external errors. ACMEz is suitable for large-scale enterprise deployments. It also supports common IETF-standardized ACME extensions.

**NOTE:** This module is for _getting_ certificates, not _managing_ certificates. Most users probably want certificate _management_ (keeping certificates renewed) rather than to interface directly with ACME. Developers who want to use certificates in their long-running Go programs should use [CertMagic](https://github.com/caddyserver/certmagic) instead; or, if their program is not written in Go, [Caddy](https://caddyserver.com/) can be used to manage certificates (even without running an HTTP or TLS server if needed).

This module has two primary packages:

- **`acmez`** is a high-level wrapper for getting certificates. It implements the ACME order flow described in RFC 8555 including challenge solving using pluggable solvers.
- **`acme`** is a low-level RFC 8555 implementation that provides the fundamental ACME operations, mainly useful if you have advanced or niche requirements.

In other words, the `acmez` package is **porcelain** while the `acme` package is **plumbing** (to use git's terminology).


## Features

- Simple, elegant Go API
- Thoroughly documented with spec citations
- Robust to external errors
- Structured error values ("problems" as defined in RFC 7807)
- Smart retries (resilient against network and server hiccups)
- Challenge plasticity (randomized challenges, and will retry others if one fails)
- Context cancellation (suitable for high-frequency config changes or reloads)
- Highly flexible and customizable
- External Account Binding (EAB) support
- ML-DSA account and certificate keys with Go 1.27 or later
- Tested with numerous ACME CAs (more than just Let's Encrypt)
- Implements niche aspects of RFC 8555 (such as alt cert chains and account key rollover)
- Efficient solving of large SAN lists (e.g. for slow DNS record propagation)
- Utility functions for solving challenges
	- Device attestation challenges ([draft-acme-device-attest-02](https://datatracker.ietf.org/doc/draft-acme-device-attest/))
	- [RFC 8737](https://www.rfc-editor.org/rfc/rfc8737.html) (tls-alpn-01 challenge)
	- [RFC 8823](https://www.rfc-editor.org/rfc/rfc8823.html) (email-reply-00 challenge; S/MIME)
	- DNS Labeled With ACME Account ID Challenge ([draft-ietf-acme-dns-account-label-01](https://datatracker.ietf.org/doc/draft-ietf-acme-dns-account-label/01/))
	- Persistent DNS validation ([draft-ietf-acme-dns-persist-04](https://datatracker.ietf.org/doc/html/draft-ietf-acme-dns-persist-04))
- ACME Renewal Information (ARI) support ([RFC 9773](https://datatracker.ietf.org/doc/html/rfc9773))
- ACME profiles ([draft-aaron-acme-profiles](https://datatracker.ietf.org/doc/draft-aaron-acme-profiles/))


## Install

```
go get github.com/mholt/acmez/v3
```


## Examples

See the [`examples` folder](https://github.com/mholt/acmez/tree/master/examples) for tutorials on how to use either package. **Most users should follow the [porcelain guide](https://github.com/mholt/acmez/blob/master/examples/porcelain/main.go) to get started.**


### Post-quantum signatures

With Go 1.27 or later, ACMEz supports ML-DSA-44, ML-DSA-65, and ML-DSA-87 from `crypto/mldsa`. The CA decides which algorithms it accepts for accounts and certificates independently. Use separate keys for the two roles.

For example, generate an account key with `key, err := mldsa.GenerateKey(mldsa.MLDSA44())`. After checking the error, set `acme.Account.PrivateKey` to the key before registration, or pass it to `client.AccountKeyRollover` for an existing account. ACMEz uses [RFC 9964](https://www.rfc-editor.org/rfc/rfc9964.html) for these signatures. If the CA returns `badSignatureAlgorithm`, check `acme.Problem.Algorithms` for the algorithms it advertised. ACMEz leaves the choice to you.

For an ML-DSA certificate, pass a dedicated certificate key to `client.ObtainCertificateForSANs` or `acmez.NewCSR`. Check the CA's profile requirements before ordering.

### Certificate properties and optional alternates

To request a profile such as `mtcshortlived`, check `dir.Meta != nil` and look up the profile in `dir.Meta.Profiles` after calling `client.GetDirectory(ctx)`. Set `acmez.OrderParameters.Profile` to the profile name and pass the parameters to `client.ObtainCertificate`.

Certificate downloads accept ordinary PEM chains and the [certificate properties format](https://www.ietf.org/archive/id/draft-ietf-tls-trust-anchor-ids-08.html#section-7). Each `acme.Certificate` keeps the certificates in `ChainPEM` and exposes the binary `TrustAnchorID` and `TrustAnchorGroups` separately. These values help a TLS server select a path. They do not establish trust.

Deploy the preferred chain without waiting for [optional alternates](https://www.ietf.org/archive/id/draft-ietf-plants-merkle-tree-certs-09.html#section-9.1). To fetch one later, call `client.GetCertificateChain(ctx, account, url)` with a URL from `cert.OptionalAlternates` and the original ACME account. If the CA returns HTTP 202, use `errors.As` to extract a `*acme.CertificatePendingError` and schedule another fetch at `RetryAfter`. Use your own backoff if the time is zero.


## Challenge solvers

The `acmez` package is "bring-your-own-solver." It provides helper utilities for http-01, dns-01, and tls-alpn-01 challenges, but does not actually solve them for you. You must write or use an implementation of [`acmez.Solver`](https://pkg.go.dev/github.com/mholt/acmez/v3#Solver) in order to get certificates. How this is done depends on your environment/situation.

However, you can find [a general-purpose dns-01 solver in CertMagic](https://pkg.go.dev/github.com/caddyserver/certmagic#DNS01Solver), which uses [libdns](https://github.com/libdns) packages to integrate with numerous DNS providers. You can use it like this:

```go
// minimal example using Cloudflare
solver := &certmagic.DNS01Solver{
	DNSManager: certmagic.DNSManager{
		DNSProvider: &cloudflare.Provider{APIToken: "topsecret"},
	},
}
client := acmez.Client{
	ChallengeSolvers: map[string]acmez.Solver{
		acme.ChallengeTypeDNS01: solver,
	},
	// ...
}
```

For tls-alpn-01, look for [`acmez.ACMETLS1Protocol`](https://pkg.go.dev/github.com/mholt/acmez/v3#ACMETLS1Protocol) in the ClientHello's ALPN extension. Serve the certificate from [`acmez.TLSALPN01ChallengeCert`](https://pkg.go.dev/github.com/mholt/acmez/v3#TLSALPN01ChallengeCert) for the matching challenge handshake. It generates a fresh ECDSA P-384 key. To supply your own dedicated challenge key, use [`acmez.TLSALPN01ChallengeCertWithSigner`](https://pkg.go.dev/github.com/mholt/acmez/v3#TLSALPN01ChallengeCertWithSigner). For ML-DSA, both Go 1.27 or later and a CA validator that supports ML-DSA over TLS 1.3 are needed.



### Persistent DNS validation

Support for [dns-persist-01 draft 04](https://datatracker.ietf.org/doc/html/draft-ietf-acme-dns-persist-04) is experimental. In your solver's `Present` method, choose an issuer from `challenge.IssuerDomainNames` and compute the TXT record with the registered account.

```go
opts := acme.DNSPersist01Options{IssuerDomainName: issuer}
name, value, err := challenge.DNSPersist01TXTRecord(account, opts)
if err != nil {
	return err
}
return publishTXT(ctx, name, value)
```

For pre-provisioning, create an `acme.Challenge` with the target `Identifier` and the issuer names from `dir.Meta.IssuerDomainNames` when available. **Before delegating publication**, call `client.VerifyAccount(ctx, account)` with the current key and stop on error. Send only the record to the publisher over an authenticated channel. Leave persistent records in place during `CleanUp` and remove them when withdrawing authorization.

The digest binds the account URL, account key, and domain. Before account key rollover, publish a second record using a copy of the account with the new key. Keep the old record until the new record has propagated and rollover succeeds. The legacy `DNSPersist01TXTRecordValue` helper produces a draft 00 `accounturi` record that must be kept separate.

Wildcard, subordinate-name, and ancestor validation add `policy=wildcard`, which also authorizes issuance for subdomains. To select a parent record, set `opts.AncestorDomain` and return the same options from your solver's `Payload` method. With the low-level API, set `challenge.Payload = opts` before calling `InitiateChallenge`. Only `ancestorDomain` is sent to the CA.


## History

In 2014, the ISRG was finishing the development of its automated CA infrastructure: the first of its kind to become publicly-trusted, under the name Let's Encrypt, which used a young protocol called ACME to automate domain validation and certificate issuance.

Meanwhile, a project called [Caddy](https://caddyserver.com) was being developed which would be the first and only web server to use HTTPS _automatically and by default_. To make that possible, another project called lego was commissioned by the Caddy project to become of the first-ever ACME client libraries, and the first client written in Go. It was made by Sebastian Erhart (xenolf), and on day 1 of Let's Encrypt's public beta, Caddy used lego to obtain its first certificate automatically at startup, making Caddy and lego the first-ever integrated ACME client.

Since then, Caddy has seen use in production longer than any other ACME client integration, and is well-known for being one of the most robust and reliable HTTPS implementations available today.

A few years later, Caddy's novel auto-HTTPS logic was extracted into a library called [CertMagic](https://github.com/caddyserver/certmagic) to be usable by any Go program. Caddy would continue to use CertMagic, which implemented the certificate _automation and management_ logic on top of the low-level certificate _obtain_ logic that lego provided.

Soon thereafter, the lego project shifted maintainership and the goals and vision of the project diverged from those of Caddy's use case of managing tens of thousands of certificates per instance. Eventually, [the original Caddy author announced work on a new ACME client library in Go](https://github.com/caddyserver/certmagic/issues/71) that satisfied Caddy's harsh requirements for large-scale enterprise deployments, lean builds, and simple API. This work exceeded expectations and finally came to fruition in 2020 as ACMEz. It is much more lightweight with zero core dependencies, has a simple and elegant code base, and is thoroughly documented and easy to build upon.

> [!NOTE]
> This is not an official repository of the [Caddy Web Server](https://github.com/caddyserver) organization.

---

(c) 2020 Matthew Holt
