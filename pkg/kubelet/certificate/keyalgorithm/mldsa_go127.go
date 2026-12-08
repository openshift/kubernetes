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

package keyalgorithm

import (
	"crypto"
	"crypto/mldsa"
	"fmt"

	kubeletconfig "k8s.io/kubernetes/pkg/kubelet/apis/config"
)

// crypto/mldsa is new in Go 1.27. Keeping it behind a build tag lets this
// package build with older toolchains, which cannot generate ML-DSA keys.
// Each function here has a counterpart in mldsa_pre_go127.go.

func generateMLDSAKey(algo kubeletconfig.CertificateKeyAlgorithmType) (crypto.Signer, error) {
	switch algo {
	case kubeletconfig.CertificateKeyAlgorithmMLDSA44:
		return mldsa.GenerateKey(mldsa.MLDSA44())
	case kubeletconfig.CertificateKeyAlgorithmMLDSA65:
		return mldsa.GenerateKey(mldsa.MLDSA65())
	case kubeletconfig.CertificateKeyAlgorithmMLDSA87:
		return mldsa.GenerateKey(mldsa.MLDSA87())
	default:
		return nil, fmt.Errorf("unsupported ML-DSA key algorithm: %s", algo)
	}
}
