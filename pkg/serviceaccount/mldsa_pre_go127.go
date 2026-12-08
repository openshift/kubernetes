//go:build !go1.27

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

package serviceaccount

import (
	"crypto"
	"errors"

	jose "github.com/go-jose/go-jose/v4"
)

// Go versions before 1.27 have no crypto/mldsa, so no key is ML-DSA and the
// functions below are unreachable.
// Each function here has a counterpart in mldsa_go127.go.

var errMLDSAUnsupported = errors.New("ML-DSA keys require a build with Go 1.27 or later")

func isMLDSAPrivateKey(interface{}) bool { return false }

func isMLDSAPublicKey(crypto.PublicKey) bool { return false }

func signerFromMLDSAPrivateKey(interface{}) (jose.Signer, error) { return nil, errMLDSAUnsupported }

func algorithmFromMLDSAPublicKey(crypto.PublicKey) (jose.SignatureAlgorithm, error) {
	return "", errMLDSAUnsupported
}
