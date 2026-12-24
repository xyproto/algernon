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

package acmez

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"net"
	"time"

	"github.com/mholt/acmez/v3/acme"
	"golang.org/x/net/idna"
)

// TLSALPN01ChallengeCert creates a self-signed certificate with a fresh
// ECDSA P-384 key for the tls-alpn-01 challenge. See RFC 8737 §3.
func TLSALPN01ChallengeCert(challenge acme.Challenge) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return TLSALPN01ChallengeCertWithSigner(challenge, key)
}

// TLSALPN01ChallengeCertWithSigner is like [TLSALPN01ChallengeCert] but
// uses signer for both the self-signed certificate and the TLS handshake.
// Use a dedicated challenge key supported by both crypto/tls and the CA's
// validator. For example, Go 1.27 and later support ML-DSA in TLS 1.3.
func TLSALPN01ChallengeCertWithSigner(challenge acme.Challenge, signer crypto.Signer) (*tls.Certificate, error) {
	if signer == nil {
		return nil, fmt.Errorf("missing tls-alpn-01 signer")
	}
	dnsNames := []string{}
	ipAddresses := []net.IP{}

	// https://www.iana.org/assignments/acme/acme.xhtml#acme-identifier-types
	switch challenge.Identifier.Type {
	case "dns":
		// certificates must encode their SANs as ASCII
		asciiIdentifier, err := idna.ToASCII(challenge.Identifier.Value)
		if err != nil {
			return nil, err
		}
		dnsNames = append(dnsNames, asciiIdentifier)
	case "ip":
		ipIdentifier := net.ParseIP(challenge.Identifier.Value)
		if ipIdentifier == nil {
			return nil, fmt.Errorf("invalid ip identifier: %s", challenge.Identifier.Value)
		}
		ipAddresses = append(ipAddresses, ipIdentifier)
	default:
		return nil, fmt.Errorf("unsupported identifier type: %s", challenge.Identifier.Type)
	}

	keyAuthSum := sha256.Sum256([]byte(challenge.KeyAuthorization))
	keyAuthSumASN1, err := asn1.Marshal(keyAuthSum[:sha256.Size])
	if err != nil {
		return nil, err
	}

	template := x509.Certificate{
		Subject:               pkix.Name{CommonName: "ACME challenge"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(24 * time.Hour * 365),
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddresses,

		// add key authentication digest as the acmeValidation-v1 extension
		// (marked as critical such that it won't be used by non-ACME software).
		// Reference: https://www.rfc-editor.org/rfc/rfc8737.html#section-3
		ExtraExtensions: []pkix.Extension{
			{
				Id:       idPEACMEIdentifierV1,
				Critical: true,
				Value:    keyAuthSumASN1,
			},
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, signer.Public(), signer)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}

	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  signer,
		Leaf:        leaf,
	}, nil
}

// ACMETLS1Protocol is the ALPN value for the TLS-ALPN challenge
// handshake. See RFC 8737 §6.2.
const ACMETLS1Protocol = "acme-tls/1"

// idPEACMEIdentifierV1 is the SMI Security for PKIX Certification Extension OID referencing the ACME extension.
// See RFC 8737 §6.1. https://www.rfc-editor.org/rfc/rfc8737.html#section-6.1
var idPEACMEIdentifierV1 = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 31}
