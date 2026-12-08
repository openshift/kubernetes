//go:build go1.27

/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package validation

import (
	"crypto"
	"crypto/mldsa"
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

// crypto/mldsa is new in Go 1.27. Keeping it behind a build tag lets this
// package build with older toolchains, where no key is ML-DSA.
// Each function here has a counterpart in mldsa_pre_go127.go.

// validateMLDSAStubPublicKey reports whether pub is an ML-DSA key, and if so,
// any problems with its parameters.
func validateMLDSAStubPublicKey(pub crypto.PublicKey) (field.ErrorList, bool) {
	pk, ok := pub.(*mldsa.PublicKey)
	if !ok {
		return nil, false
	}
	keyParam := pk.Parameters().String()
	if keyParam != mldsa.MLDSA44().String() && keyParam != mldsa.MLDSA65().String() && keyParam != mldsa.MLDSA87().String() {
		return field.ErrorList{field.Invalid(pkcs10ReqPath, fmt.Sprintf("key parameters %q", keyParam), fmt.Sprintf("ML-DSA keys must have key parameters of %s, %s, or %s", mldsa.MLDSA44().String(), mldsa.MLDSA65().String(), mldsa.MLDSA87().String()))}, true
	}
	return nil, true
}

// mldsaPublicKeyEqual reports whether want is an ML-DSA key, and if so,
// whether got is the same key.
func mldsaPublicKeyEqual(want, got crypto.PublicKey) (equal, isMLDSA bool) {
	pk, ok := want.(*mldsa.PublicKey)
	if !ok {
		return false, false
	}
	return pk.Equal(got), true
}
