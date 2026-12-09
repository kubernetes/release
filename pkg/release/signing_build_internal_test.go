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
	"encoding/base64"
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

	deps := resolvedDependencies(build, "")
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

	deps := resolvedDependencies(build, "")
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes@HEAD", deps[0].GetUri())
	require.Empty(t, deps[0].GetDigest())

	// With Kubernetes as its source, the commit is recorded.
	build.SourceProvenance.ResolvedGitSource.Url = "https://github.com/kubernetes/kubernetes.git"

	deps = resolvedDependencies(build, "")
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

// withCommitStep returns the fixture stage build without a Cloud Build
// source and with a first step that recorded output, base64 encoded like the
// Cloud Build API returns it.
func withCommitStep(output string) *cloudbuild.Build {
	build := FixtureStageBuild()
	build.SourceProvenance = nil
	build.Steps = append([]*cloudbuild.BuildStep{{
		Id:     StageCommitStepID,
		Name:   "gcr.io/cloud-builders/git",
		Script: "git clone https://github.com/kubernetes/kubernetes /tmp/k && git -C /tmp/k rev-parse HEAD >$BUILDER_OUTPUT/output",
		Status: "SUCCESS",
	}}, build.Steps...)
	build.Results.BuildStepImages = append([]string{"sha256:" + FixtureDigestC}, build.Results.BuildStepImages...)
	build.Results.BuildStepOutputs = []string{base64.StdEncoding.EncodeToString([]byte(output)), "", "", ""}

	return build
}

func TestStageKubernetesCommit(t *testing.T) {
	t.Parallel()

	// The commit the first step recorded is the Kubernetes dependency.
	stage, err := parseStageBuild(withCommitStep(FixtureK8sCommit+"\n"), FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)
	require.Equal(t, FixtureK8sCommit, stage.k8sCommit)

	deps := resolvedDependencies(withCommitStep(FixtureK8sCommit), stage.k8sCommit)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes", deps[0].GetUri())
	require.Equal(t, map[string]string{"gitCommit": FixtureK8sCommit}, deps[0].GetDigest())

	// Without the step, there is no recorded commit, also when a later step
	// has the ID.
	stage, err = parseStageBuild(FixtureStageBuild(), FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)
	require.Empty(t, stage.k8sCommit)

	later := withCommitStep(FixtureK8sCommit)
	later.Steps[0], later.Steps[1] = later.Steps[1], later.Steps[0]
	later.Steps[1].Id = StageCommitStepID
	stage, err = parseStageBuild(later, FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)
	require.Empty(t, stage.k8sCommit)

	// A fork, whose branch tip krel stage builds, keeps only the ref.
	fork := withCommitStep(FixtureK8sCommit)
	fork.Substitutions["_K8S_ORG"] = "someone"
	stage, err = parseStageBuild(fork, FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)
	require.Empty(t, stage.k8sCommit)
	require.Equal(t, "git+https://github.com/someone/kubernetes@HEAD", resolvedDependencies(fork, stage.k8sCommit)[0].GetUri())

	// A custom Kubernetes ref, which krel stage merges, keeps the ref instead.
	custom := withCommitStep(FixtureK8sCommit)
	custom.Substitutions["_K8S_REF"] = "refs/pull/1/head"
	deps = resolvedDependencies(custom, FixtureK8sCommit)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes@refs/pull/1/head", deps[0].GetUri())
	require.Empty(t, deps[0].GetDigest())

	// A kubernetes/release source, the repository of the trigger config, is
	// not a record of the Kubernetes commit.
	releaseSource := withCommitStep(FixtureK8sCommit)
	releaseSource.SourceProvenance = &cloudbuild.SourceProvenance{ResolvedGitSource: &cloudbuild.GitSource{
		Url: "https://github.com/kubernetes/release", Revision: FixtureKrelCommit,
	}}
	stage, err = parseStageBuild(releaseSource, FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)
	require.Equal(t, FixtureK8sCommit, stage.k8sCommit)

	// The provenance records how the steps ran.
	predicate, err := signingBuildPredicate(releaseSource, stage)
	require.NoError(t, err)

	steps := predicate.GetFields()["buildDefinition"].GetStructValue().GetFields()["externalParameters"].GetStructValue().
		GetFields()["steps"].GetListValue().GetValues()
	require.Equal(t, StageCommitStepID, steps[0].GetStructValue().GetFields()["id"].GetStringValue())
	require.NotNil(t, steps[1].GetStructValue().GetFields()["waitFor"].GetListValue())
	require.Contains(t, steps[1].GetStructValue().GetFields(), "script")

	// Steps that wait for the first one through others are fine.
	chained := withCommitStep(FixtureK8sCommit)
	chained.Steps[1].Id = "clone"
	chained.Steps[1].WaitFor = []string{StageCommitStepID}
	chained.Steps[2].WaitFor = []string{"clone"}
	_, err = parseStageBuild(chained, FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		build func() *cloudbuild.Build
		err   string
	}{
		"no output": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Results.BuildStepOutputs = nil

				return b
			},
			err: "recorded no commit",
		},
		"empty output": {
			build: func() *cloudbuild.Build { return withCommitStep("") },
			err:   "recorded no commit",
		},
		"failed step": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[0].Status = "FAILURE"

				return b
			},
			err: "not SUCCESS",
		},
		"step started with the build": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[2].WaitFor = []string{"-"}

				return b
			},
			err: "step 2 doesn't wait",
		},
		"step started with the build next to an ID": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[1].WaitFor = []string{"-", StageCommitStepID}

				return b
			},
			err: "step 1 doesn't wait",
		},
		"step waiting for a later step": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[2].Id = "later"
				b.Steps[1].WaitFor = []string{"later"}

				return b
			},
			err: "step 1 doesn't wait",
		},
		"step waiting for an unknown step": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[1].WaitFor = []string{"unknown"}

				return b
			},
			err: "step 1 doesn't wait",
		},
		"step waiting for another step only": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Steps[1].Id = "clone"
				b.Steps[1].WaitFor = []string{"-"}
				b.Steps[2].WaitFor = []string{"clone"}

				return b
			},
			err: "step 1 doesn't wait",
		},
		"source at another commit": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.SourceProvenance = FixtureStageBuild().SourceProvenance
				b.SourceProvenance.ResolvedGitSource.Revision = strings.Repeat("b", 40)

				return b
			},
			err: "its Kubernetes source is at",
		},
		"output not base64": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Results.BuildStepOutputs[0] = "not base64!"

				return b
			},
			err: "decoding the output",
		},
		"short commit": {
			build: func() *cloudbuild.Build { return withCommitStep("9f140ee0061e18") },
			err:   "not a full commit",
		},
		"another commit than the build version": {
			build: func() *cloudbuild.Build { return withCommitStep(strings.Repeat("a", 40)) },
			err:   "not the one of build version",
		},
		"build version without a commit": {
			build: func() *cloudbuild.Build {
				b := withCommitStep(FixtureK8sCommit)
				b.Substitutions["_BUILDVERSION"] = "v1.38.0-beta.0"

				return b
			},
			err: "not the one of build version",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := parseStageBuild(tc.build(), FixtureStageTrigger, StageServiceAccount)
			require.ErrorContains(t, err, tc.err)
		})
	}
}
