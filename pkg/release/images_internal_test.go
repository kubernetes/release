/*
Copyright 2026 The Kubernetes Authors.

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

package release

import (
	"testing"

	"github.com/stretchr/testify/require"

	"sigs.k8s.io/release-sdk/sign"
)

func TestImageSignerOptions(t *testing.T) {
	t.Parallel()

	// Without a service account, the default identities stay, like for CI
	// builds.
	opts := imageSignerOptions("")
	require.Empty(t, opts.CertIdentity)
	require.Equal(t, sign.Default().CertIdentityRegexp, opts.CertIdentityRegexp)

	// With one, the signer expects exactly that one, also the mock staging
	// signer, which the default identities don't include.
	for _, account := range []string{StagingSigner, MockStagingSigner} {
		opts := imageSignerOptions(account)
		require.Equal(t, account, opts.CertIdentity)
		require.Empty(t, opts.CertIdentityRegexp)
	}
}
