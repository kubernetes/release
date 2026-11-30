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

import "google.golang.org/api/cloudbuild/v1"

// The stage build of the signing build tests, shared by the internal and
// the external ones.
const (
	FixtureBuildID          = "54ef86d9-5a89-4e0e-a008-10904a0f5a34"
	FixtureBuildVersion     = "v1.38.0-beta.0.899+9f140ee0061e18"
	FixtureVersion          = "v1.38.0-beta.1"
	FixtureKrelCommit       = "9c79ae380875188f191f7d30ee01389772a10f3d"
	FixtureK8sCommit        = "9f140ee0061e181fa296a4257dda0044a63f1f6c"
	FixtureDigestA          = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	FixtureDigestB          = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	FixtureDigestC          = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	FixtureStageTrigger     = "11111111-1111-1111-1111-111111111111"
	FixtureMockStageTrigger = "22222222-2222-2222-2222-222222222222"
)

// FixtureStageBuild returns the Cloud Build record of a nomock stage build.
func FixtureStageBuild() *cloudbuild.Build {
	return &cloudbuild.Build{
		Id:             FixtureBuildID,
		ProjectId:      "k8s-release",
		BuildTriggerId: FixtureStageTrigger,
		ServiceAccount: "projects/k8s-release/serviceAccounts/" + StageServiceAccount,
		Status:         "SUCCESS",
		Tags:           []string{"nomock", "STAGE", "1.38.0-beta.1"},
		StartTime:      "2026-11-25T15:56:49.360329688Z",
		FinishTime:     "2026-11-25T16:26:50.339390Z",
		Substitutions: map[string]string{
			"_BUILDVERSION":   FixtureBuildVersion,
			"_STAGE_BUCKET":   "gs://" + ProductionBucket,
			"_STAGE_REGISTRY": GCRIOPathStaging,
			"_TYPE":           "beta",
			"_RELEASE_BRANCH": "master",
			"_NOMOCK":         "--nomock",
			"_TOOL_ORG":       "kubernetes",
			"_TOOL_REPO":      "release",
			"_TOOL_REF":       FixtureKrelCommit,
			"_GCP_USER_TAG":   "someone-at-example-com",
			"_K8S_ORG":        "kubernetes",
			"_K8S_REPO":       "kubernetes",
			"_K8S_REF":        "HEAD",
		},
		Steps: []*cloudbuild.BuildStep{
			{Name: "gcr.io/cloud-builders/git", Args: []string{"clone", "https://github.com/kubernetes/release"}},
			{Name: "gcr.io/k8s-staging-releng/k8s-cloud-builder:v1.38.0", Args: []string{"bin/krel", "stage", "--nomock"}},
			{Name: "gcr.io/k8s-staging-releng/k8s-cloud-builder:v1.38.0", Args: []string{"bin/krel", "sign"}},
		},
		Results: &cloudbuild.Results{
			BuildStepImages: []string{"sha256:" + FixtureDigestA, "sha256:" + FixtureDigestB, "sha256:" + FixtureDigestB},
		},
		SourceProvenance: &cloudbuild.SourceProvenance{
			ResolvedGitSource: &cloudbuild.GitSource{
				Url: "https://github.com/kubernetes/kubernetes", Revision: FixtureK8sCommit,
			},
		},
	}
}
