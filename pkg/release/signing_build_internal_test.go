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
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/cloudbuild/v1"
)

func TestParseStageBuild(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change  func(*cloudbuild.Build)
		wantErr string
	}{
		"stage":         {change: func(*cloudbuild.Build) {}},
		"failed":        {change: func(b *cloudbuild.Build) { b.Status = "FAILURE" }, wantErr: "not SUCCESS"},
		"not tagged":    {change: func(b *cloudbuild.Build) { b.Tags = []string{"nomock"} }, wantErr: "no STAGE tag"},
		"no krel stage": {change: func(b *cloudbuild.Build) { b.Steps = b.Steps[:1] }, wantErr: "krel stage"},
		"no bucket":     {change: func(b *cloudbuild.Build) { b.Substitutions["_STAGE_BUCKET"] = "bucket" }, wantErr: "not a gs:// bucket"},
		"bucket path":   {change: func(b *cloudbuild.Build) { b.Substitutions["_STAGE_BUCKET"] = "gs://a/b" }, wantErr: "not a gs:// bucket"},
		"no version":    {change: func(b *cloudbuild.Build) { delete(b.Substitutions, "_BUILDVERSION") }, wantErr: "_BUILDVERSION"},
		"version path":  {change: func(b *cloudbuild.Build) { b.Substitutions["_BUILDVERSION"] = "../x" }, wantErr: "is not one"},
		"no start time": {change: func(b *cloudbuild.Build) { b.StartTime = "" }, wantErr: "start time"},
		"no trigger":    {change: func(b *cloudbuild.Build) { b.BuildTriggerId = "" }, wantErr: "not by the stage trigger"},
		"other account": {change: func(b *cloudbuild.Build) { b.ServiceAccount = "someone@example.com" }, wantErr: `ran as "someone@example.com"`},
		"no registry":   {change: func(b *cloudbuild.Build) { delete(b.Substitutions, "_STAGE_REGISTRY") }, wantErr: "_STAGE_REGISTRY"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			build := FixtureStageBuild()
			tc.change(build)

			stage, err := parseStageBuild(build, FixtureStageTrigger, StageServiceAccount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			require.Equal(t, &stageBuild{
				buildVersion: FixtureBuildVersion, bucket: ProductionBucket, registry: GCRIOPathStaging,
				releaseType: "beta", releaseBranch: "master", nomock: true,
				started:  time.Date(2026, 11, 25, 15, 56, 49, 360329688, time.UTC),
				finished: time.Date(2026, 11, 25, 16, 26, 50, 339390000, time.UTC),
			}, stage)
		})
	}
}

func TestParseStageBuildMockAccount(t *testing.T) {
	t.Parallel()

	// A mock stage runs as the mock stage account, which is the expected one
	// for the mock signer and not for the production signer.
	build := FixtureStageBuild()
	build.ServiceAccount = "projects/k8s-release/serviceAccounts/" + MockStageServiceAccount

	_, err := parseStageBuild(build, FixtureStageTrigger, MockStageServiceAccount)
	require.NoError(t, err)

	_, err = parseStageBuild(build, FixtureStageTrigger, StageServiceAccount)
	require.ErrorContains(t, err, "not as "+StageServiceAccount)
}

func TestResolvedDependenciesWithoutSource(t *testing.T) {
	t.Parallel()

	// A stage without a git source, like the ones before Kubernetes became
	// their Cloud Build source, and krel from a branch.
	build := FixtureStageBuild()
	build.SourceProvenance = nil
	build.Substitutions["_TOOL_REF"] = "master"

	deps := resolvedDependencies(build)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes@HEAD", deps[0].GetUri())
	require.Empty(t, deps[0].GetDigest())
	require.Equal(t, "git+https://github.com/kubernetes/release@master", deps[1].GetUri())
	require.Empty(t, deps[1].GetDigest())
	require.Len(t, deps, 4)
}

func TestResolvedDependenciesTriggerSource(t *testing.T) {
	t.Parallel()

	// A trigger's source is the repository of its config: it is not the
	// Kubernetes source.
	build := FixtureStageBuild()
	build.SourceProvenance.ResolvedGitSource.Url = "https://github.com/kubernetes/release"

	deps := resolvedDependencies(build)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes@HEAD", deps[0].GetUri())
	require.Empty(t, deps[0].GetDigest())

	// With Kubernetes as its source, the commit is recorded.
	build.SourceProvenance.ResolvedGitSource.Url = "https://github.com/kubernetes/kubernetes.git"

	deps = resolvedDependencies(build)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes", deps[0].GetUri())
	require.Equal(t, FixtureK8sCommit, deps[0].GetDigest()["gitCommit"])
}

func TestStageStepNomock(t *testing.T) {
	t.Parallel()

	stage := func(args ...string) []*cloudbuild.BuildStep {
		return []*cloudbuild.BuildStep{{Args: append([]string{"bin/krel", "stage"}, args...)}}
	}

	require.True(t, stageStepNomock(stage("--submit=false", "--nomock")))
	require.True(t, stageStepNomock(stage("--nomock=true")))
	require.False(t, stageStepNomock(stage("--submit=false", "")))
	require.False(t, stageStepNomock([]*cloudbuild.BuildStep{{Args: []string{"bin/krel", "sign", "--nomock"}}}))
}

func TestFileSubjectsSkipsBundles(t *testing.T) {
	t.Parallel()

	// A rerun downloads the bundles an earlier run wrote into the stage
	// directory, next to the level 1 provenance. The readers must not take
	// them as subjects, which would fail the check of the staged files.
	stageDir := t.TempDir()

	for _, file := range []string{
		SourcesTar,
		ProvenanceFilename,
		SigningBuildProvenanceFilename,
		SigningBuildImageProvenanceFilename,
		FixtureVersion + "/" + SigningBuildFinalProvenanceFilename,
		FixtureVersion + "/" + GCSStagePath + "/" + FixtureVersion + "/bin/linux/amd64/kubectl",
		FixtureVersion + "/" + ImagesPath + "/amd64/kube-apiserver.tar",
	} {
		path := filepath.Join(stageDir, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(file), 0o600))
	}

	subjects, err := (&defaultSigningBuildImpl{}).FileSubjects(ProductionBucket, FixtureBuildVersion, stageDir, []string{FixtureVersion})
	require.NoError(t, err)

	names := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		names = append(names, strings.TrimPrefix(subject.GetName(), "gs://"+ProductionBucket+"/"+StagePath+"/"+FixtureBuildVersion+"/"))
	}

	require.ElementsMatch(t, []string{
		FixtureVersion + "/" + GCSStagePath + "/" + FixtureVersion + "/bin/linux/amd64/kubectl",
		FixtureVersion + "/" + ImagesPath + "/amd64/kube-apiserver.tar",
		SourcesTar,
	}, names)
}

func TestCheckFinalSubjectsKeepsDigests(t *testing.T) {
	t.Parallel()

	stage := &stageBuild{bucket: ProductionBucket, buildVersion: FixtureBuildVersion}
	file := "bin/linux/amd64/kubectl"
	digests := map[string]string{"sha256": FixtureDigestA, "sha512": FixtureDigestB + FixtureDigestB}
	final := []*intoto.ResourceDescriptor{{
		Name:   "gs://" + ProductionBucket + "/release/" + FixtureVersion + "/" + file,
		Digest: maps.Clone(digests),
	}}
	staged := []*intoto.ResourceDescriptor{{
		Name:   stage.gcsPath() + "/" + FixtureVersion + "/" + GCSStagePath + "/" + FixtureVersion + "/" + file,
		Digest: map[string]string{"sha256": FixtureDigestA},
	}}

	// The check leaves the subjects alone, the trimming is separate.
	require.NoError(t, checkFinalSubjects(final, staged, stage, FixtureVersion))
	require.Equal(t, digests, final[0].GetDigest())

	trimmed := sha256Subjects(final)
	require.Equal(t, map[string]string{"sha256": FixtureDigestA}, trimmed[0].GetDigest())
	require.Equal(t, final[0].GetName(), trimmed[0].GetName())
	require.Equal(t, digests, final[0].GetDigest())
}
