// Copyright 2020 Matthew Holt
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package acme

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/crypto/cryptobyte"
)

// Certificate represents a certificate chain, which we usually refer
// to as "a certificate" because in practice an end-entity certificate
// is seldom useful/practical without a chain. This structure can be
// JSON-encoded and stored alongside the certificate chain to preserve
// potentially-useful metadata.
type Certificate struct {
	// The certificate resource URL as provisioned by
	// the ACME server. Some ACME servers may split
	// the chain into multiple URLs that are Linked
	// together, in which case this URL represents the
	// starting point.
	URL string `json:"url"`

	// The PEM-encoded certificate chain, end-entity first.
	// It is excluded from JSON marshalling since the
	// chain is usually stored in its own file.
	ChainPEM []byte `json:"-"`

	// TrustAnchorID is the binary trust anchor ID advertised for this
	// chain (DER RELATIVE-OID contents, without tag or length).
	TrustAnchorID []byte `json:"trust_anchor_id,omitempty"`

	// TrustAnchorGroups contains the binary trust anchor ID patterns for
	// this chain, without their length prefixes. These properties describe
	// path selection, not evidence that the chain is trusted.
	TrustAnchorGroups [][]byte `json:"trust_anchor_groups,omitempty"`

	// OptionalAlternates lists additional chain URLs that may only become
	// available later, e.g. landmark-relative Merkle Tree Certificates.
	// Use [Client.GetCertificateChain] with the issuing account to fetch
	// them separately, without delaying deployment of the initial chain.
	OptionalAlternates []string `json:"optional_alternates,omitempty"`

	// For convenience, the directory URL of the ACME CA that
	// issued this certificate. This field is not part of the
	// ACME spec, but it can be useful to save this along with
	// the certificate for restoring a lost ACME client config.
	CA string `json:"ca,omitempty"`

	// The location of the account that obtained the certificate.
	// This field is not part of the ACME spec, but it can be
	// useful for management; for example, ARI recommends that
	// servers enforce that the same account be used to indicate
	// a replacement as was used to obtain the original cert.
	// This field is set even when ARI is not enabled, for
	// reference/troubleshooting purposes.
	Account string `json:"account,omitempty"`

	// When to renew the certificate, and related info, as
	// prescribed by ARI.
	RenewalInfo *RenewalInfo `json:"renewal_info,omitempty"`
}

// CertificatePendingError indicates that the CA accepted a request for a
// certificate but the chain is not yet available (HTTP 202).
type CertificatePendingError struct {
	URL string
	// RetryAfter is the earliest suggested time to request the URL again.
	// It is zero if the CA provided no usable Retry-After header.
	RetryAfter time.Time
}

func (e *CertificatePendingError) Error() string {
	return fmt.Sprintf("certificate at %s is not yet available", e.URL)
}

const (
	pemChain               = "application/pem-certificate-chain"
	pemChainWithProperties = "application/pem-certificate-chain-with-properties"
)

// GetCertificateChain downloads the chain at certURL and its ordinary
// alternates after an order is finalized. Optional alternates are returned
// as URLs only. Requesting one before it is available returns a
// *[CertificatePendingError] without waiting or polling.
//
// "To download the issued certificate, the client simply sends a POST-
// as-GET request to the certificate URL."
//
// "The server MAY provide one or more link relation header fields
// [RFC8288] with relation 'alternate'.  Each such field SHOULD express
// an alternative certificate chain starting with the same end-entity
// certificate.  This can be used to express paths to various trust
// anchors.  Clients can fetch these alternates and use their own
// heuristics to decide which is optimal." §7.4.2
func (c *Client) GetCertificateChain(ctx context.Context, account Account, certURL string) ([]Certificate, error) {
	if err := c.provision(ctx); err != nil {
		return nil, err
	}

	var chains []Certificate

	addChain := func(certURL string) (*http.Response, error) {
		// can't pool this buffer; bytes escape scope
		buf := new(bytes.Buffer)

		resp, err := c.httpPostJWS(ctx, account.PrivateKey, account.Location, certURL, nil, buf, pemChainWithProperties, pemChain)
		// An optional alternate may not exist yet. Check the status before
		// interpreting any response body (draft-ietf-plants-merkle-tree-certs §9).
		if resp != nil && resp.StatusCode == http.StatusAccepted {
			retry, _ := retryAfterTime(resp)
			return resp, &CertificatePendingError{URL: certURL, RetryAfter: retry}
		}
		if err != nil {
			return resp, err
		}

		certChain := Certificate{
			URL:      certURL,
			CA:       c.Directory,
			Account:  account.Location,
			ChainPEM: buf.Bytes(),
		}
		switch contentType := parseMediaType(resp); contentType {
		case pemChain:
		case pemChainWithProperties:
			if err := certChain.parseProperties(); err != nil {
				return resp, fmt.Errorf("certificate properties: %w", err)
			}
		default:
			return resp, fmt.Errorf("unrecognized Content-Type from server: %s", contentType)
		}
		for _, link := range extractLinks(resp, "acme-optional-alternate") {
			if u, err := resp.Request.URL.Parse(link); err == nil {
				certChain.OptionalAlternates = append(certChain.OptionalAlternates, u.String())
			}
		}

		// attach renewal information, if applicable (RFC 9773)
		if c.dir.RenewalInfo != "" {
			certDERBlock, _ := pem.Decode(certChain.ChainPEM)
			if certDERBlock != nil && certDERBlock.Type == "CERTIFICATE" {
				leafCert, err := x509.ParseCertificate(certDERBlock.Bytes)
				if err != nil {
					return resp, fmt.Errorf("invalid first PEM block of chain: %v", err)
				}
				ari, err := c.GetRenewalInfo(ctx, leafCert)
				if err != nil && c.Logger != nil {
					c.Logger.LogAttrs(ctx, slog.LevelError, "failed getting renewal information",
						slog.Any("error", err))
				}
				certChain.RenewalInfo = &ari
			}
		}

		chains = append(chains, certChain)

		// "For formats that can only express a single certificate, the server SHOULD
		// provide one or more "Link: rel="up"" header fields pointing to an
		// issuer or issuers so that ACME clients can build a certificate chain
		// as defined in TLS (see Section 4.4.2 of [RFC8446])." (end of §7.4.2)
		// A chain is already complete, even if the server also links to the issuer.
		var allUp []string
		if bytes.Count(certChain.ChainPEM, []byte("-----BEGIN CERTIFICATE-----")) < 2 {
			allUp = extractLinks(resp, "up")
		}
		for _, upURL := range allUp {
			upCerts, err := c.GetCertificateChain(ctx, account, upURL)
			if err != nil {
				return resp, fmt.Errorf("retrieving next certificate in chain: %s: %w", upURL, err)
			}
			for _, upCert := range upCerts {
				chains[len(chains)-1].ChainPEM = append(chains[len(chains)-1].ChainPEM, upCert.ChainPEM...)
			}
		}

		return resp, nil
	}

	// always add preferred/first certificate chain
	resp, err := addChain(certURL)
	if err != nil {
		return chains, err
	}

	// "The server MAY provide one or more link relation header fields
	// [RFC8288] with relation 'alternate'.  Each such field SHOULD express
	// an alternative certificate chain starting with the same end-entity
	// certificate.  This can be used to express paths to various trust
	// anchors.  Clients can fetch these alternates and use their own
	// heuristics to decide which is optimal." §7.4.2
	alternates := extractLinks(resp, "alternate")
	for _, altURL := range alternates {
		lenBefore := len(chains)
		if _, err := addChain(altURL); err != nil {
			chains = chains[:lenBefore]
			if c.Logger != nil {
				c.Logger.LogAttrs(ctx, slog.LevelWarn, "skipping unavailable alternate certificate chain",
					slog.String("url", altURL),
					slog.Any("error", err))
			}
			continue
		}
	}

	return chains, nil
}

// parseProperties separates the TLS CertificatePropertyList from the
// certificate-only PEM consumed by callers and ARI (draft-ietf-tls-trust-anchor-ids §7).
func (cert *Certificate) parseProperties() error {
	// allow empty lines around certificates
	const newlines = "\r\n"
	block, rest := pem.Decode(cert.ChainPEM)
	rest = bytes.TrimLeft(rest, newlines)
	if block == nil || block.Type != "CERTIFICATE PROPERTIES" || len(block.Headers) != 0 ||
		!bytes.HasPrefix(cert.ChainPEM, []byte("-----BEGIN CERTIFICATE PROPERTIES-----")) {
		return fmt.Errorf("missing leading CERTIFICATE PROPERTIES block")
	}
	if len(rest) == 0 {
		return fmt.Errorf("missing certificate after properties")
	}
	for chain := rest; len(chain) > 0; {
		certBlock, tail := pem.Decode(chain)
		if certBlock == nil || certBlock.Type != "CERTIFICATE" || len(certBlock.Headers) != 0 ||
			!bytes.HasPrefix(chain, []byte("-----BEGIN CERTIFICATE-----")) {
			return fmt.Errorf("expected certificate PEM after properties")
		}
		chain = bytes.TrimLeft(tail, newlines)
	}
	cert.ChainPEM = rest
	raw := cryptobyte.String(block.Bytes)
	var list cryptobyte.String
	if !raw.ReadUint16LengthPrefixed(&list) || !raw.Empty() {
		return fmt.Errorf("invalid property list length")
	}
	previous := -1
	for !list.Empty() {
		var typ uint16
		var value cryptobyte.String
		if !list.ReadUint16(&typ) || !list.ReadUint16LengthPrefixed(&value) {
			return fmt.Errorf("truncated property")
		}
		if int(typ) <= previous {
			return fmt.Errorf("property types must be strictly increasing")
		}
		previous = int(typ)
		// Ignore unrecognized properties.
		switch typ {
		case 0: // trust_anchor_id
			if !validTrustAnchorID(value) {
				return fmt.Errorf("invalid trust anchor ID")
			}
			cert.TrustAnchorID = value
		case 1: // trust_anchor_groups
			var patterns cryptobyte.String
			if !value.ReadUint16LengthPrefixed(&patterns) || !value.Empty() || patterns.Empty() {
				return fmt.Errorf("invalid trust anchor group list")
			}
			for !patterns.Empty() {
				var pattern cryptobyte.String
				if !patterns.ReadUint8LengthPrefixed(&pattern) {
					return fmt.Errorf("truncated trust anchor group pattern")
				}
				cert.TrustAnchorGroups = append(cert.TrustAnchorGroups, pattern)
			}
		}
	}
	return nil
}

// Trust anchor IDs are DER RELATIVE-OID contents. Check the base-128
// component boundaries without imposing an integer size limit (§4).
func validTrustAnchorID(id []byte) bool {
	if len(id) == 0 || len(id) > 32 {
		return false
	}
	start := true
	for _, b := range id {
		if start && b == 0x80 {
			return false
		}
		start = b&0x80 == 0
	}
	return start
}

// RevokeCertificate revokes the given certificate. If the certificate key is not
// provided, then the account key is used instead. See §7.6.
func (c *Client) RevokeCertificate(ctx context.Context, account Account, cert *x509.Certificate, certKey crypto.Signer, reason int) error {
	if err := c.provision(ctx); err != nil {
		return err
	}

	body := struct {
		Certificate string `json:"certificate"`
		Reason      int    `json:"reason"`
	}{
		Certificate: base64.RawURLEncoding.EncodeToString(cert.Raw),
		Reason:      reason,
	}

	// The account key is the documented default. Without this the nil signer
	// reaches jwsEncodeJSON, which calls key.Public() on it and panics.
	if certKey == nil {
		certKey = account.PrivateKey
	}
	if certKey == nil {
		return fmt.Errorf("no key to sign the revocation request with: neither a certificate key nor an account key was provided")
	}

	// "Revocation requests are different from other ACME requests in that
	// they can be signed with either an account key pair or the key pair in
	// the certificate." §7.6
	kid := ""
	// A signer may be non-comparable or wrap the same key in another instance.
	if pub, ok := certKey.Public().(interface{ Equal(crypto.PublicKey) bool }); ok && account.PrivateKey != nil && pub.Equal(account.PrivateKey.Public()) {
		kid = account.Location
	}

	_, err := c.httpPostJWS(ctx, certKey, kid, c.dir.RevokeCert, body, nil)
	return err
}

// Reasons for revoking a certificate, as defined
// by RFC 5280 §5.3.1.
// https://tools.ietf.org/html/rfc5280#section-5.3.1
const (
	ReasonUnspecified          = iota // 0
	ReasonKeyCompromise               // 1
	ReasonCACompromise                // 2
	ReasonAffiliationChanged          // 3
	ReasonSuperseded                  // 4
	ReasonCessationOfOperation        // 5
	ReasonCertificateHold             // 6
	_                                 // 7 (unused)
	ReasonRemoveFromCRL               // 8
	ReasonPrivilegeWithdrawn          // 9
	ReasonAACompromise                // 10
)
