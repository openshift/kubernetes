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

package serviceaccount

import (
	"crypto"
	"crypto/mldsa"
	"fmt"

	jose "github.com/go-jose/go-jose/v4"
)

// crypto/mldsa is new in Go 1.27. Keeping it behind a build tag lets this
// package build with older toolchains, where no key is ML-DSA.
// Each function here has a counterpart in mldsa_pre_go127.go.

func isMLDSAPrivateKey(key interface{}) bool {
	_, ok := key.(*mldsa.PrivateKey)
	return ok
}

func isMLDSAPublicKey(key crypto.PublicKey) bool {
	_, ok := key.(*mldsa.PublicKey)
	return ok
}

func signerFromMLDSAPrivateKey(key interface{}) (jose.Signer, error) {
	pk, ok := key.(*mldsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("unexpected key type %T, must be *mldsa.PrivateKey", key)
	}

	keyID, err := keyIDFromPublicKey(pk.PublicKey())
	if err != nil {
		return nil, fmt.Errorf("getting key ID from public key: %w", err)
	}

	alg := ""
	var joseAlg jose.SignatureAlgorithm

	switch pk.PublicKey().Parameters() {
	case mldsa.MLDSA44():
		alg = string(jose.MLDSA44)
		joseAlg = jose.MLDSA44
	case mldsa.MLDSA65():
		alg = string(jose.MLDSA65)
		joseAlg = jose.MLDSA65
	case mldsa.MLDSA87():
		alg = string(jose.MLDSA87)
		joseAlg = jose.MLDSA87
	default:
		return nil, fmt.Errorf("unknown ML-DSA key parameter: %v", pk.PublicKey().Parameters().String())
	}

	privateJWK := &jose.JSONWebKey{
		Algorithm: alg,
		Key:       pk,
		KeyID:     keyID,
		Use:       "sig",
	}

	signer, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: joseAlg,
			Key:       privateJWK,
		},
		nil,
	)

	if err != nil {
		return nil, fmt.Errorf("failed to create signer: %w", err)
	}

	return signer, nil
}

func algorithmFromMLDSAPublicKey(key crypto.PublicKey) (jose.SignatureAlgorithm, error) {
	pk, ok := key.(*mldsa.PublicKey)
	if !ok {
		return "", fmt.Errorf("unexpected key type %T, must be *mldsa.PublicKey", key)
	}
	switch pk.Parameters() {
	case mldsa.MLDSA44():
		return jose.MLDSA44, nil
	case mldsa.MLDSA65():
		return jose.MLDSA65, nil
	case mldsa.MLDSA87():
		return jose.MLDSA87, nil
	default:
		return "", fmt.Errorf("unknown ml-dsa key parameters, must be ML-DSA-44, ML-DSA-65, or ML-DSA-87")
	}
}
