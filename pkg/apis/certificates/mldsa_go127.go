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

package certificates

import "crypto/x509"

// x509.MLDSA is new in Go 1.27. Keeping it behind a build tag lets this
// package build with older toolchains, where no request is ML-DSA.
// Each function here has a counterpart in mldsa_pre_go127.go.

// IsMLDSAPublicKeyAlgorithm reports whether alg is ML-DSA.
func IsMLDSAPublicKeyAlgorithm(alg x509.PublicKeyAlgorithm) bool {
	return alg == x509.MLDSA
}
