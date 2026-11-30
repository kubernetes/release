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

package anago

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClearStageDirectoryRefusesBuildVersions(t *testing.T) {
	t.Parallel()

	// The build version names the directory that gets removed recursively,
	// so these must fail before anything touches the bucket.
	for _, buildVersion := range []string{"", ".", "..", "../x", "v1.38.0/..", "*", "v1.38.0-beta.0.?", "v1.38.0[0]"} {
		require.ErrorContains(t,
			(&defaultStageImpl{}).ClearStageDirectory("bucket", buildVersion),
			"refusing to clear", "build version %q", buildVersion,
		)
	}
}
