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

//go:build go1.27

package acme

import (
	"crypto"
	"crypto/mldsa"
)

// mlDSAKey identifies the RFC 9964 parameter set without encoding the
// public key on requests that use a kid.
func mlDSAKey(pub crypto.PublicKey) (string, interface{ Bytes() []byte }) {
	key, ok := pub.(*mldsa.PublicKey)
	if !ok || key == nil || *key == (mldsa.PublicKey{}) {
		return "", nil
	}
	switch key.Parameters() {
	case mldsa.MLDSA44():
		return "ML-DSA-44", key
	case mldsa.MLDSA65():
		return "ML-DSA-65", key
	case mldsa.MLDSA87():
		return "ML-DSA-87", key
	}
	return "", nil
}
