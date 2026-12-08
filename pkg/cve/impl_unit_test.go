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

package cve

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/release/pkg/notes"
)

// TestCreateEmptyFileRoundTrip checks that the map template written by
// CreateEmptyFile is read back by the release notes map parser.
func TestCreateEmptyFileRoundTrip(t *testing.T) {
	const cveID = "CVE-2020-8559"

	impl := &defaultClientImplementation{}

	file, err := impl.CreateEmptyFile(cveID, &ClientOptions{})
	require.NoError(t, err)
	require.NoError(t, file.Close())

	t.Cleanup(func() { os.Remove(file.Name()) })

	maps, err := notes.ParseReleaseNotesMap(file.Name())
	require.NoError(t, err)
	require.Len(t, *maps, 1)

	dataMap := (*maps)[0]
	require.Contains(t, dataMap.DataFields, "cve")

	cvedata := CVE{}
	require.NoError(t, cvedata.ReadRawInterface(dataMap.DataFields["cve"]))
	require.Equal(t, cveID, cvedata.ID)
}
