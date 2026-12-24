// Copyright 2026 Matthew Holt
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
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// DNSPersist01Options controls publication of a draft-ietf-acme-dns-persist-04
// record. The same value can be used as [Challenge.Payload] or returned by a
// Payloader. Only ancestorDomain is sent to the CA.
//
// EXPERIMENTAL: The draft and this API are subject to change.
type DNSPersist01Options struct {
	// IssuerDomainName must be one of the advertised issuerDomainNames.
	IssuerDomainName string `json:"-"`

	// AncestorDomain selects a proper parent domain for validation. Leave
	// it empty to use the authorization identifier, including for IPs.
	AncestorDomain string `json:"ancestorDomain,omitempty"`

	// Wildcard authorizes wildcard and subdomain issuance. This policy is
	// automatically included for wildcard and ancestor validation.
	Wildcard bool `json:"-"`

	// PersistUntil limits the record's lifetime. Zero means no expiry.
	PersistUntil time.Time `json:"-"`

	// OmitDomain allows reuse across domains at the cost of making records
	// correlatable. It is independent of wildcard authorization.
	OmitDomain bool `json:"-"`
}

// DNSPersist01TXTRecord returns the TXT owner and value for a dns-persist-01
// challenge (draft-ietf-acme-dns-persist-04 §§4–7). For pre-provisioning, set
// Identifier and copy IssuerDomainNames from the directory metadata. Call
// [Client.VerifyAccount] before delegating publication to another party.
//
// EXPERIMENTAL: The draft and this API are subject to change.
func (c Challenge) DNSPersist01TXTRecord(a Account, opts DNSPersist01Options) (name, value string, err error) {
	if err := c.validateDNSPersistIssuers(nil); err != nil {
		return "", "", err
	}
	if !slices.Contains(c.IssuerDomainNames, opts.IssuerDomainName) {
		return "", "", fmt.Errorf("issuer %q was not advertised", opts.IssuerDomainName)
	}

	name, domain, err := c.dnsPersistDomain(opts.AncestorDomain)
	if err != nil {
		return "", "", err
	}
	if opts.OmitDomain {
		domain = "*"
	}
	digest, err := DNSPersist01AccountDigest(a, domain)
	if err != nil {
		return "", "", err
	}
	value = opts.IssuerDomainName + "; accountdigest=" + digest
	if c.Identifier.Type == "dns" && (c.Wildcard || c.SubdomainAuthAllowed || opts.Wildcard || opts.AncestorDomain != "") {
		value += "; policy=wildcard"
	}
	if !opts.PersistUntil.IsZero() {
		if opts.PersistUntil.Unix() < 0 {
			return "", "", fmt.Errorf("persistUntil precedes the Unix epoch")
		}
		value += fmt.Sprintf("; persistUntil=%d", opts.PersistUntil.Unix())
	}
	return name, value, nil
}

// DNSPersist01TXTRecordName returns the TXT record name for the authorization
// identifier. It returns an empty string for an invalid IP address.
func (c Challenge) DNSPersist01TXTRecordName() string {
	if c.Identifier.Type == "ip" {
		name, _, _ := c.dnsPersistDomain("")
		return name
	}
	return "_validation-persist." + c.Identifier.Value
}

// DNSPersist01TXTRecordValue constructs the legacy draft-00 accounturi record.
// Use [Challenge.DNSPersist01TXTRecord] for draft-04. The formats cannot be
// combined in the same record.
func (c Challenge) DNSPersist01TXTRecordValue(a Account, issuerDomainName string, wildcard bool) string {
	value := issuerDomainName + "; accounturi=" + a.Location
	if wildcard {
		value += "; policy=wildcard"
	}
	return value
}

// DNSPersist01AccountDigest computes the domain-scoped or domain-omitted
// ("*") accountdigest parameter value for a dns-persist-01 TXT record:
//
//	sha-256/<base64url(SHA-256(len || domain || keyThumbprint || account.Location))>
//
// domain is the domain being validated (or "*" for the domain-omitted opt-out
// form, or the reverse zone name for an IP identifier).
// draft-ietf-acme-dns-persist-04 §§4.1, 12.2
func DNSPersist01AccountDigest(a Account, domain string) (string, error) {
	if !validAccountURL(a.Location) {
		return "", fmt.Errorf("invalid ACME account URL")
	}
	if a.PrivateKey == nil {
		return "", fmt.Errorf("missing account private key")
	}
	thumbprint, err := a.Thumbprint()
	if err != nil {
		return "", fmt.Errorf("computing account JWK thumbprint: %w", err)
	}
	if domain != "*" {
		domain, err = normalizeDNSPersistDomain(domain)
		if err != nil {
			return "", err
		}
	}

	h := sha256.New()
	h.Write([]byte{byte(len(domain))})
	h.Write([]byte(domain))
	h.Write([]byte(thumbprint))
	h.Write([]byte(a.Location))

	digest := base64.RawURLEncoding.EncodeToString(h.Sum(nil))
	return "sha-256/" + digest, nil
}

// dnsPersistDomain returns the record owner and the domain bound into the
// digest. For an ancestor, both must refer to the same parent (§6.2).
func (c Challenge) dnsPersistDomain(ancestor string) (owner, domain string, err error) {
	switch c.Identifier.Type {
	case "ip":
		if ancestor != "" {
			return "", "", fmt.Errorf("ancestorDomain cannot be used with IP identifiers")
		}
		domain, err = ipReverseZoneName(c.Identifier.Value)
		if err != nil {
			return "", "", err
		}
		return "_ip-validation-persist." + domain, domain, nil
	case "dns":
		domain, err = normalizeDNSPersistDomain(c.Identifier.Value)
		if err != nil {
			return "", "", err
		}
	default:
		return "", "", fmt.Errorf("unsupported dns-persist-01 identifier type %q", c.Identifier.Type)
	}
	if ancestor != "" {
		if !validDNSPersistDomain(ancestor) || !strings.HasSuffix(domain, "."+ancestor) {
			return "", "", fmt.Errorf("invalid ancestorDomain %q for %q", ancestor, domain)
		}
		suffix, _ := publicsuffix.PublicSuffix(domain)
		if len(ancestor) <= len(suffix) {
			return "", "", fmt.Errorf("ancestorDomain %q is at or above the public suffix %q", ancestor, suffix)
		}
		domain = ancestor
	}
	owner = "_validation-persist." + domain
	if len(owner) > 253 {
		return "", "", fmt.Errorf("dns-persist-01 record name exceeds 253 octets")
	}
	return owner, domain, nil
}

// Only lowercase ASCII and remove one root dot. Unicode mapping would
// change the digest input (draft-ietf-acme-dns-persist-04 §12.2).
func normalizeDNSPersistDomain(domain string) (string, error) {
	if strings.IndexFunc(domain, func(r rune) bool { return r > 127 }) >= 0 {
		return "", fmt.Errorf("non-ASCII domain %q", domain)
	}
	canon := strings.ToLower(strings.TrimSuffix(domain, "."))
	if !validDNSPersistDomain(canon) {
		return "", fmt.Errorf("invalid domain %q", domain)
	}
	return canon, nil
}

func validDNSPersistDomain(domain string) bool {
	if domain == "" || len(domain) > 253 || strings.HasSuffix(domain, ".") {
		return false
	}
	ascii, err := idna.Registration.ToASCII(domain)
	return err == nil && ascii == domain
}

func decodeIssuerNames(raw json.RawMessage) []string {
	var names []string
	if raw == nil || json.Unmarshal(raw, &names) != nil || !validDNSPersistIssuers(names) {
		return nil
	}
	return names
}

func validDNSPersistIssuers(names []string) bool {
	if len(names) == 0 || len(names) > 10 {
		return false
	}
	for _, name := range names {
		if !validDNSPersistDomain(name) {
			return false
		}
	}
	return true
}

// When available, directory issuers must be a subset of the challenge
// issuers, which in turn must be a subset of the CAA identities (§3.2).
func (c Challenge) validateDNSPersistIssuers(meta *DirectoryMeta) error {
	if !validDNSPersistIssuers(c.IssuerDomainNames) {
		return fmt.Errorf("invalid dns-persist-01 issuerDomainNames")
	}
	if meta == nil {
		return nil
	}
	if validDNSPersistIssuers(meta.IssuerDomainNames) {
		for _, issuer := range meta.IssuerDomainNames {
			if !slices.Contains(c.IssuerDomainNames, issuer) {
				return fmt.Errorf("dns-persist-01 challenge omits directory issuer %q", issuer)
			}
		}
	}
	if len(meta.CAAIdentities) > 0 {
		identities := make(map[string]bool)
		for _, identity := range meta.CAAIdentities {
			name, err := normalizeDNSPersistDomain(identity)
			if err != nil {
				return nil // malformed caaIdentities makes this comparison unavailable
			}
			identities[name] = true
		}
		for _, issuer := range c.IssuerDomainNames {
			if !identities[issuer] {
				return fmt.Errorf("dns-persist-01 issuer %q missing from caaIdentities", issuer)
			}
		}
	}
	return nil
}

// Check the payload even for a custom Payloader or a pre-provisioned
// record where the solver never called DNSPersist01TXTRecord.
func (c Challenge) dnsPersistPayload(meta *DirectoryMeta) (json.RawMessage, error) {
	if err := c.validateDNSPersistIssuers(meta); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(c.Payload)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, fmt.Errorf("dns-persist-01 response must be a JSON object")
	}
	var ancestor string
	if value, ok := fields["ancestorDomain"]; ok {
		if json.Unmarshal(value, &ancestor) != nil || ancestor == "" {
			return nil, fmt.Errorf("invalid dns-persist-01 ancestorDomain")
		}
	}
	if _, _, err := c.dnsPersistDomain(ancestor); err != nil {
		return nil, err
	}
	return raw, nil
}

func ipReverseZoneName(ipStr string) (string, error) {
	addr, err := netip.ParseAddr(ipStr)
	if err != nil || addr.Zone() != "" {
		return "", fmt.Errorf("invalid IP identifier %q", ipStr)
	}
	if addr.Is4() {
		b := addr.As4()
		return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", b[3], b[2], b[1], b[0]), nil
	}
	b := addr.As16()
	var sb strings.Builder
	for i := len(b) - 1; i >= 0; i-- {
		fmt.Fprintf(&sb, "%x.%x.", b[i]&0x0f, b[i]>>4)
	}
	sb.WriteString("ip6.arpa")
	return sb.String(), nil
}
