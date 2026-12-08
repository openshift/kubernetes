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

package keyutil

import "testing"

// Go versions before 1.27 cannot parse ML-DSA keys. Make sure they are
// rejected with an error instead of being mistaken for another key type.
func TestMLDSAKeysRejectedBeforeGo127(t *testing.T) {
	const mldsaPrivateKey = `-----BEGIN PRIVATE KEY-----
MDQCAQAwCwYJYIZIAWUDBAMSBCKAINgd6EB5JBi28ztvyFxNM3YCNcldR8MmSO04
zfKOIXsK
-----END PRIVATE KEY-----`
	const mldsaPublicKey = `-----BEGIN PUBLIC KEY-----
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
O1AXlDlT
-----END PUBLIC KEY-----`

	if key, err := ParsePrivateKeyPEM([]byte(mldsaPrivateKey)); err == nil {
		t.Errorf("expected an error parsing an ML-DSA private key, got %T", key)
	}
	if keys, err := ParsePublicKeysPEM([]byte(mldsaPublicKey)); err == nil {
		t.Errorf("expected an error parsing an ML-DSA public key, got %d keys", len(keys))
	}
}
