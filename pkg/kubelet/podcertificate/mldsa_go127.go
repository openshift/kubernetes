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

package podcertificate

import (
	"crypto"
	"crypto/mldsa"
	"fmt"
)

// crypto/mldsa is new in Go 1.27. Keeping it behind a build tag lets this
// package build with older toolchains, which cannot generate ML-DSA keys.
// Each function here has a counterpart in mldsa_pre_go127.go.

func generateMLDSAKey(keyType string) (crypto.PrivateKey, error) {
	switch keyType {
	case "MLDSA44":
		return mldsa.GenerateKey(mldsa.MLDSA44())
	case "MLDSA65":
		return mldsa.GenerateKey(mldsa.MLDSA65())
	case "MLDSA87":
		return mldsa.GenerateKey(mldsa.MLDSA87())
	default:
		return nil, fmt.Errorf("unknown ML-DSA key type %q", keyType)
	}
}
