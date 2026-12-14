/*
Copyright 2020 The Kubernetes Authors.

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

//nolint:dupl // test duplications are fine
package anago_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/bom/pkg/bom"
	"sigs.k8s.io/bom/pkg/spdx"
	"sigs.k8s.io/release-sdk/git"

	"k8s.io/release/pkg/anago"
	"k8s.io/release/pkg/anago/anagofakes"
	"k8s.io/release/pkg/build"
	"k8s.io/release/pkg/release"
)

func generateTestingStageState(params *testStateParameters) *anago.StageState {
	state := anago.DefaultStageState()
	if params.versionsTag != nil {
		state.SetVersions(release.NewReleaseVersions("", *params.versionsTag, "", "", ""))
	}

	if params.createReleaseBranch != nil {
		state.SetCreateReleaseBranch(*params.createReleaseBranch)
	}

	return state
}

func TestInitLogFileStage(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // ToFile fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.ToFileReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		sut.SetState(
			generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.InitLogFile()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestCheckPrerequisitesStage(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // CheckPrerequisites fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.CheckPrerequisitesReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		sut.SetState(
			generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.CheckPrerequisites()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestCheckReleaseBranchStateStage(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // BranchNeedsCreation fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.BranchNeedsCreationReturns(false, err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		sut.SetState(
			generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.CheckReleaseBranchState()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestGenerateReleaseVersionStage(t *testing.T) {
	for _, tc := range []struct {
		prepare             func(*anagofakes.FakeStageImpl)
		createReleaseBranch bool
		shouldError         bool
	}{
		{ // success
			createReleaseBranch: true,
			prepare:             func(*anagofakes.FakeStageImpl) {},
			shouldError:         false,
		},
		{ // PrepareWorkspaceStage fails
			createReleaseBranch: true,
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateReleaseVersionReturns(nil, err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		createReleaseBranch := tc.createReleaseBranch
		sut.SetState(
			generateTestingStageState(&testStateParameters{
				createReleaseBranch: &createReleaseBranch,
			}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.GenerateReleaseVersion()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestPrepareWorkspaceStage(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // PrepareWorkspaceStage fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PrepareWorkspaceStageReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		sut.SetState(
			generateTestingStageState(&testStateParameters{}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.PrepareWorkspace()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestTagRepository(t *testing.T) {
	newRCVersions := release.NewReleaseVersions(
		"v1.20.0-rc.0", "", "v1.20.0-rc.0", "", "v1.21.0-alpha.0",
	)
	newBetaVersions := release.NewReleaseVersions(
		"v1.20.0-beta.1", "", "", "v1.20.0-beta.1", "",
	)

	for _, tc := range []struct {
		prepare             func(*anagofakes.FakeStageImpl)
		versions            *release.Versions
		releaseBranch       string
		createReleaseBranch bool
		shouldError         bool
	}{
		{ // success new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CurrentBranchReturnsOnCall(0, "release-1.20", nil)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         false,
		},
		{ // failure on CommitEmpty new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CurrentBranchReturnsOnCall(0, "release-1.20", nil)
				mock.CommitEmptyReturns(err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // failure on CurrentBranch new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CurrentBranchReturnsOnCall(0, "release-1.20", nil)
				mock.CurrentBranchReturns("", err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // failure on Checkout new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CurrentBranchReturnsOnCall(0, "release-1.20", nil)
				mock.CheckoutReturns(err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // tag exists but resolving the expected commit fails, new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("existingcommit123", nil) // Tag exists
				mock.RevParseReturns("", err)                     // But RevParse fails to resolve expected commit
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // failure on OpenRepo new rc creating release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.OpenRepoReturns(nil, err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // success new rc checking out release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         false,
		},
		{ // failure on Checkout new rc checking out release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CheckoutReturns(err)
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // tag exists but resolving the expected commit fails, new rc checking out release branch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("existingcommit456", nil) // Tag exists
				mock.RevParseReturns("", err)                     // But RevParse fails to resolve expected commit
			},
			versions:            newRCVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         true,
		},
		{ // success new beta
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
			},
			versions:      newBetaVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   false,
		},
		{ // new beta failure on Tag
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.TagReturns(err)
			},
			versions:      newBetaVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
		{ // new beta failure on CurrentBranch
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CurrentBranchReturns("", err)
			},
			versions:      newBetaVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
		{ // new beta failure on Checkout
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("", err)
				mock.CheckoutReturns(err)
			},
			versions:      newBetaVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
		{ // idempotent: single tag exists and points to correct commit, should skip
			prepare: func(mock *anagofakes.FakeStageImpl) {
				// Tag exists and returns a commit SHA
				mock.RevParseTagReturns("1234567890abcdef", nil)
				// RevParse resolves the expected commit to the same SHA
				mock.RevParseReturns("1234567890abcdef", nil)
			},
			versions:      newBetaVersions, // Only has one version: v1.20.0-beta.1
			releaseBranch: git.DefaultBranch,
			shouldError:   false,
		},
	} {
		opts := anago.DefaultStageOptions()
		opts.BuildVersion = "v1.20.0-beta.1.358+4628c605aadb9b"
		opts.ReleaseBranch = tc.releaseBranch
		state := anago.DefaultState()
		err := opts.Validate(state)
		require.NoError(t, err)

		sut := anago.NewDefaultStage(opts)

		state.SetVersions(tc.versions)
		state.SetCreateReleaseBranch(tc.createReleaseBranch)
		sut.SetState(&anago.StageState{State: state})

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err = sut.TagRepository()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestBuild(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // MakeCross fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.MakeCrossReturns(err)
			},
			shouldError: true,
		},
		{ // DockerHubLogin fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.DockerHubLoginReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		sut.SetState(
			generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.Build()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestGenerateChangelog(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // GenerateChangelog fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateChangelogReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)

		etag := ""
		sut.SetState(generateTestingStageState(&testStateParameters{
			versionsTag: &etag,
		}))

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.GenerateChangelog()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestStageArtifacts(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // ClearStageDirectory fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.ClearStageDirectoryReturns(err)
			},
			shouldError: true,
		},
		{ // StageLocalSourceTree fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.StageLocalSourceTreeReturns(err)
			},
			shouldError: true,
		},
		{ // StageLocalArtifacts fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.StageLocalArtifactsReturns(err)
			},
			shouldError: true,
		},
		{ // PushReleaseArtifacts fails on first
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PushReleaseArtifactsReturns(err)
			},
			shouldError: true,
		},
		{ // PushReleaseArtifacts fails on second
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PushReleaseArtifactsReturnsOnCall(1, err)
			},
			shouldError: true,
		},
		{ // PushContainerImages fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PushContainerImagesReturns(err)
			},
			shouldError: true,
		},
		{ // DeleteLocalSourceTarball fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.DeleteLocalSourceTarballReturns(err)
			},
			shouldError: true,
		},
		{ // GenerateAttestation fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateAttestationReturns(nil, err)
			},
			shouldError: true,
		},
		{ // PushAttestation fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PushAttestationReturns(err)
			},
			shouldError: true,
		},
		{ // GetProvenanceSubjects fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GetProvenanceSubjectsReturns(nil, err)
			},
			shouldError: true,
		},
		{ // GetOutputDirSubjects fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GetOutputDirSubjectsReturns(nil, err)
			},
			shouldError: true,
		},
		{ // GetImageSubjects fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GetImageSubjectsReturns(nil, err)
			},
			shouldError: true,
		},
		{ // no container images to attest
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
			},
			shouldError: true,
		},
		{ // PushImageAttestation fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.PushImageAttestationReturns(err)
			},
			shouldError: true,
		},
		{ // WriteVersionArtifactsBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.WriteVersionArtifactsBOMReturns(err)
			},
			shouldError: true,
		},
		{ // an image of the artifacts SBOM was not pushed
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateVersionArtifactsBOMReturns(imageSBOM(t, "kube-proxy-amd64"), nil)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		mock := &anagofakes.FakeStageImpl{}
		mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
		mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
		mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
		mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{testImageSubject}, nil)
		mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
		mock.GenerateVersionArtifactsBOMReturns(imageSBOM(t, "kube-apiserver-amd64"), nil)
		tc.prepare(mock)
		sut.SetImpl(mock)

		sut.SetState(
			generateTestingStageState(
				&testStateParameters{versionsTag: &testVersionTag},
			),
		)

		// Staging writes the artifacts SBOMs generated before
		require.NoError(t, sut.GenerateBillOfMaterials())

		err := sut.StageArtifacts()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

// testImageSubject is a pushed image as GetImageSubjects returns it.
var testImageSubject = &intoto.ResourceDescriptor{
	Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64",
	Digest: map[string]string{"sha256": strings.Repeat("b", 64)},
}

// imageSBOM returns an artifacts SBOM with the image package of the
// repository, as bom generates it from the image archive: with a digest that
// no registry serves.
func imageSBOM(t *testing.T, repository string) *anago.ArtifactsBOM {
	t.Helper()

	doc := spdx.NewDocument()
	pkg := spdx.NewPackage()
	pkg.Name = "registry.k8s.io/" + repository + ":v1.38.0"
	pkg.BuildID(pkg.Name)
	pkg.Checksum = map[string]string{"SHA256": strings.Repeat("a", 64)}
	pkg.ExternalRefs = []spdx.ExternalRef{{
		Category: spdx.CatPackageManager,
		Type:     spdx.ExtRefTypePurl,
		Locator: "pkg:oci/" + repository + "@sha256%3A" + strings.Repeat("a", 64) +
			"?arch=amd64&repository_url=registry.k8s.io%2F" + repository + "&tag=v1.38.0",
	}}
	require.NoError(t, doc.AddPackage(pkg))

	return &anago.ArtifactsBOM{Doc: doc}
}

func TestStageArtifactsWritesSBOMAfterPush(t *testing.T) {
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{testImageSubject}, nil)
	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(imageSBOM(t, "kube-apiserver-amd64"), nil)

	var steps []string

	mock.PushContainerImagesCalls(func(*build.Options) error {
		steps = append(steps, "push images")

		return nil
	})
	mock.WriteVersionArtifactsBOMCalls(func(*anago.ArtifactsBOM, string) error {
		steps = append(steps, "write SBOM")

		return nil
	})
	mock.StageLocalArtifactsCalls(func(*build.Options) error {
		steps = append(steps, "stage artifacts")

		return nil
	})
	sut.SetImpl(mock)
	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))

	require.NoError(t, sut.GenerateBillOfMaterials())
	require.NoError(t, sut.StageArtifacts())

	// The SBOM records the digests of the pushed images, and the staged
	// artifacts include it, with their checksums
	require.Equal(t, []string{"push images", "write SBOM", "stage artifacts"}, steps)

	sbom, version := mock.WriteVersionArtifactsBOMArgsForCall(0)
	require.Equal(t, testVersionTag, version)
	require.Len(t, sbom.Doc.Packages, 1)

	for _, pkg := range sbom.Doc.Packages {
		require.Equal(t, strings.Repeat("b", 64), pkg.Checksum["SHA256"])
		require.Contains(t, pkg.ExternalRefs[0].Locator, "@sha256%3A"+strings.Repeat("b", 64)+"?")
	}
}

func TestStageArtifactsClearsStageDirectoryFirst(t *testing.T) {
	opts := anago.DefaultStageOptions()
	opts.BuildVersion = "v1.38.0-beta.0.899+9f140ee0061e18"
	sut := anago.NewDefaultStage(opts)
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{testImageSubject}, nil)
	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(imageSBOM(t, "kube-apiserver-amd64"), nil)

	var steps []string

	mock.ClearStageDirectoryCalls(func(string, string) error {
		steps = append(steps, "clear")

		return nil
	})
	mock.StageLocalSourceTreeCalls(func(*build.Options, string, string) error {
		steps = append(steps, "stage source tree")

		return nil
	})
	mock.PushReleaseArtifactsCalls(func(*build.Options, string, string) error {
		steps = append(steps, "push")

		return nil
	})
	sut.SetImpl(mock)
	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))

	require.NoError(t, sut.GenerateBillOfMaterials())
	require.NoError(t, sut.StageArtifacts())

	// The stage directory of the build version gets cleared once, before
	// anything is written to it
	require.Equal(t, 1, mock.ClearStageDirectoryCallCount())
	bucket, buildVersion := mock.ClearStageDirectoryArgsForCall(0)
	require.Equal(t, opts.Bucket(), bucket)
	require.Equal(t, opts.BuildVersion, buildVersion)
	require.Equal(t, "clear", steps[0])
	require.Contains(t, steps, "stage source tree")
	require.Contains(t, steps, "push")
}

func TestStageArtifactsStopsWhenClearingFails(t *testing.T) {
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.ClearStageDirectoryReturns(err)
	sut.SetImpl(mock)
	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))

	require.ErrorIs(t, sut.StageArtifacts(), err)

	// Nothing gets staged into a directory that wasn't cleared
	require.Zero(t, mock.StageLocalSourceTreeCallCount())
	require.Zero(t, mock.PushContainerImagesCallCount())
	require.Zero(t, mock.PushReleaseArtifactsCallCount())
}

func TestStageArtifactsWithoutArtifactsSBOM(t *testing.T) {
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{testImageSubject}, nil)
	sut.SetImpl(mock)
	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))

	require.ErrorContains(t, sut.StageArtifacts(), "no artifacts SBOM")
	require.Zero(t, mock.StageLocalArtifactsCallCount())
}

func TestStageArtifactsImageAttestation(t *testing.T) {
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateAttestationReturns(&intoto.Statement{
		Type:          intoto.StatementTypeUri,
		PredicateType: "https://slsa.dev/provenance/v1",
	}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{{Name: "gs://bucket/sources.tar.gz"}}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{{
		Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
		Digest: map[string]string{"sha256": "abc"},
	}}, nil)
	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
	sut.SetImpl(mock)
	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))

	require.NoError(t, sut.GenerateBillOfMaterials())
	require.NoError(t, sut.StageArtifacts())

	// The images of each version are attested in one statement, with the
	// predicate of the artifacts and only the images as subjects
	require.Equal(t, 1, mock.PushImageAttestationCallCount())
	imageStatement, _ := mock.PushImageAttestationArgsForCall(0)
	require.Equal(t, "https://slsa.dev/provenance/v1", imageStatement.GetPredicateType())
	require.Len(t, imageStatement.GetSubject(), mock.GetImageSubjectsCallCount())

	for _, subject := range imageStatement.GetSubject() {
		require.Equal(t, "gcr.io/k8s-staging-kubernetes/kube-apiserver", subject.GetName())
	}

	registry, _, _ := mock.GetImageSubjectsArgsForCall(0)
	require.Equal(t, anago.DefaultStageOptions().ContainerRegistry(), registry)

	artifactStatement, _ := mock.PushAttestationArgsForCall(0)
	for _, subject := range artifactStatement.GetSubject() {
		require.NotEqual(t, "gcr.io/k8s-staging-kubernetes/kube-apiserver", subject.GetName())
	}

	// Both statements record the same end of the build
	finishedOn := func(s *intoto.Statement) string {
		return s.GetPredicate().GetFields()["runDetails"].GetStructValue().
			GetFields()["metadata"].GetStructValue().GetFields()["finishedOn"].GetStringValue()
	}
	require.NotEmpty(t, finishedOn(artifactStatement))
	require.Equal(t, finishedOn(artifactStatement), finishedOn(imageStatement))
}

func TestScanVulnerabilities(t *testing.T) {
	for _, tc := range []struct {
		prepare func(*anagofakes.FakeStageImpl)
	}{
		{ // success
			prepare: func(*anagofakes.FakeStageImpl) {},
		},
		{ // ListBinaries fails; report it after staging finishes
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.ListBinariesReturns(nil, err)
			},
		},
		{ // ScanVulnerabilities fails, the stage must not fail
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.ScanVulnerabilitiesReturns(nil, err)
			},
		},
		{ // no built binaries, the stage must not fail
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.ListBinariesReturns(nil, nil)
			},
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		mock := &anagofakes.FakeStageImpl{}
		mock.ListBinariesReturns([]struct{ Path, Platform, Arch string }{
			{Path: "/build/client/linux-amd64/kubernetes/client/bin/kubectl", Platform: "linux", Arch: "amd64"},
			{Path: "/build/client/darwin-arm64/kubernetes/client/bin/kubectl", Platform: "darwin", Arch: "arm64"},
			{Path: "/build/client/linux-amd64/kubernetes/client/bin/kubectl-convert", Platform: "linux", Arch: "amd64"},
		}, nil)
		tc.prepare(mock)
		sut.SetImpl(mock)

		sut.SetState(
			generateTestingStageState(
				&testStateParameters{versionsTag: &testVersionTag},
			),
		)

		require.NoError(t, sut.ScanVulnerabilities())
	}

	// The scans of the binaries are kept in DefaultStage, with the binary
	// paths and target platforms passed through for platform-specific scans.
	opts := anago.DefaultStageOptions()
	sut := anago.NewDefaultStage(opts)
	mock := &anagofakes.FakeStageImpl{}
	scans := map[string][]byte{"kubectl": []byte(`{}`)}

	binaries := []struct{ Path, Platform, Arch string }{
		{Path: "/build/client/linux-amd64/kubernetes/client/bin/kubectl", Platform: "linux", Arch: "amd64"},
		{Path: "/build/client/darwin-arm64/kubernetes/client/bin/kubectl", Platform: "darwin", Arch: "arm64"},
	}
	mock.ListBinariesReturns(binaries, nil)
	mock.ScanVulnerabilitiesReturns(scans, nil)
	sut.SetImpl(mock)

	state := generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag})
	sut.SetState(state)

	require.NoError(t, sut.ScanVulnerabilities())
	require.Equal(t, 1, mock.ScanVulnerabilitiesCallCount())
	require.Equal(t, binaries, mock.ScanVulnerabilitiesArgsForCall(0))
	require.Equal(t, scans, sut.GetVEXScans())
}

func TestScanVulnerabilitiesContinuesAfterListingError(t *testing.T) {
	versions := release.NewReleaseVersions("v1.20.0-rc.0", "", "v1.20.0-rc.0", "", "v1.21.0-alpha.0")
	state := anago.DefaultStageState()
	state.SetVersions(versions)

	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.ListBinariesReturnsOnCall(0, nil, err)

	binaries := []struct{ Path, Platform, Arch string }{
		{Path: "/build/client/linux-amd64/kubernetes/client/bin/kubectl", Platform: "linux", Arch: "amd64"},
		{Path: "/build/client/windows-amd64/kubernetes/client/bin/kubectl.exe", Platform: "windows", Arch: "amd64"},
	}
	mock.ListBinariesReturnsOnCall(1, binaries, nil)
	mock.ScanVulnerabilitiesReturns(map[string][]byte{"kubectl": []byte(`{}`)}, nil)
	sut.SetImpl(mock)
	sut.SetState(state)

	require.NoError(t, sut.ScanVulnerabilities())
	require.Equal(t, 2, mock.ListBinariesCallCount())
	require.Equal(t, binaries, mock.ScanVulnerabilitiesArgsForCall(0))
	require.NotEmpty(t, sut.GetVEXScans())

	// A listing error does not prevent the other version's scan or the
	// usual artifact staging, and it does not fail the release.
	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
	require.NoError(t, sut.GenerateBillOfMaterials())
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{{
		Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
		Digest: map[string]string{"sha256": strings.Repeat("a", 64)},
	}}, nil)
	require.NoError(t, sut.StageArtifacts())
	require.Equal(t, 2, mock.AddVEXDocumentsCallCount())
	require.Equal(t, 2, mock.AddImageVEXDocumentsCallCount())
	require.Equal(t, 1, mock.PushAttestationCallCount())
	require.Equal(t, 1, mock.PushImageAttestationCallCount())
}

func TestScanVulnerabilitiesDiscardsPartialScanOnError(t *testing.T) {
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.ListBinariesReturns([]struct{ Path, Platform, Arch string }{
		{Path: "/build/client/linux-amd64/kubernetes/client/bin/kubectl", Platform: "linux", Arch: "amd64"},
	}, nil)
	mock.ScanVulnerabilitiesReturns(map[string][]byte{"kubectl": []byte(`{}`)}, err)
	sut.SetImpl(mock)

	state := generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag})
	sut.SetState(state)

	require.NoError(t, sut.ScanVulnerabilities())
	require.Empty(t, sut.GetVEXScans())

	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
	require.NoError(t, sut.GenerateBillOfMaterials())
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{{
		Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
		Digest: map[string]string{"sha256": strings.Repeat("a", 64)},
	}}, nil)
	require.NoError(t, sut.StageArtifacts())
	require.Zero(t, mock.AddVEXDocumentsCallCount())
	require.Zero(t, mock.AddImageVEXDocumentsCallCount())
}

func TestStageArtifactsVEX(t *testing.T) {
	for _, tc := range []struct {
		prepare func(*anagofakes.FakeStageImpl)
	}{
		{ // success
			prepare: func(*anagofakes.FakeStageImpl) {},
		},
		{ // AddVEXDocuments fails; log and continue
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.AddVEXDocumentsReturns(err)
			},
		},
		{ // AddImageVEXDocuments fails; log and continue
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.AddImageVEXDocumentsReturns(err)
			},
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		mock := &anagofakes.FakeStageImpl{}
		mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
		mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
		mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)

		imageSubjects := []*intoto.ResourceDescriptor{{
			Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
			Digest: map[string]string{"sha256": "abc"},
		}}
		mock.GetImageSubjectsReturns(imageSubjects, nil)
		tc.prepare(mock)
		sut.SetImpl(mock)

		state := generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag})
		scans := map[string][]byte{"kube-apiserver": []byte(`{}`)}

		sut.SetState(state)
		mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
		mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
		require.NoError(t, sut.GenerateBillOfMaterials())
		sut.SetVEXScans(scans)

		require.NoError(t, sut.StageArtifacts())

		// Both VEX staging methods use the same scans and version.
		require.Equal(t, 1, mock.AddVEXDocumentsCallCount())
		gotScans, gotVersion, binaryStageDir := mock.AddVEXDocumentsArgsForCall(0)
		require.Equal(t, scans, gotScans)
		require.Equal(t, testVersionTag, gotVersion)
		require.Equal(t, 1, mock.PushAttestationCallCount())
		require.Equal(t, 1, mock.PushImageAttestationCallCount())

		require.Equal(t, 1, mock.AddImageVEXDocumentsCallCount())
		gotScans, gotSubjects, gotVersion, imageStageDir := mock.AddImageVEXDocumentsArgsForCall(0)
		require.Equal(t, scans, gotScans)
		require.Equal(t, imageSubjects, gotSubjects)
		require.Equal(t, testVersionTag, gotVersion)

		// Images are pushed and their digests collected before staging.
		// Each kind of VEX must be written before its directory is uploaded.
		order := mock.CallOrder()
		require.Less(t, slices.Index(order, "PushContainerImages"), slices.Index(order, "GetImageSubjects"))
		require.Less(t, slices.Index(order, "GetImageSubjects"), slices.Index(order, "StageLocalArtifacts"))
		require.Less(t, slices.Index(order, "StageLocalArtifacts"), slices.Index(order, "AddVEXDocuments"))
		require.Less(t, slices.Index(order, "StageLocalArtifacts"), slices.Index(order, "AddImageVEXDocuments"))
		firstPush := slices.Index(order, "PushReleaseArtifacts")
		secondPush := firstPush + 1 + slices.Index(order[firstPush+1:], "PushReleaseArtifacts")
		require.Less(t, slices.Index(order, "AddVEXDocuments"), firstPush)
		require.Less(t, slices.Index(order, "AddImageVEXDocuments"), secondPush)
		require.Less(t, secondPush, slices.Index(order, "GetOutputDirSubjects"))

		require.Equal(t, 2, mock.PushReleaseArtifactsCallCount())
		pushOptions, source, destination := mock.PushReleaseArtifactsArgsForCall(0)
		require.Equal(t, filepath.Join(pushOptions.BuildDir, release.GCSStagePath, testVersionTag), source)
		require.Equal(t, source, binaryStageDir)
		require.Equal(t, filepath.Join(opts.Bucket(), release.StagePath, opts.BuildVersion, testVersionTag, release.GCSStagePath, testVersionTag), destination)
		_, source, destination = mock.PushReleaseArtifactsArgsForCall(1)
		require.Equal(t, filepath.Join(pushOptions.BuildDir, release.ImagesPath), source)
		require.Equal(t, source, imageStageDir)
		require.Equal(t, filepath.Join(opts.Bucket(), release.StagePath, opts.BuildVersion, testVersionTag, release.ImagesPath), destination)
	}
}

func TestStageArtifactsWithoutVEXScans(t *testing.T) {
	// Without vulnerability scans, e.g. when every scan failed, no VEX
	// documents are staged.
	sut := anago.NewDefaultStage(anago.DefaultStageOptions())
	mock := &anagofakes.FakeStageImpl{}
	mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
	mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
	mock.GenerateAttestationReturns(&intoto.Statement{}, nil)
	mock.GetProvenanceSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetOutputDirSubjectsReturns([]*intoto.ResourceDescriptor{}, nil)
	mock.GetImageSubjectsReturns([]*intoto.ResourceDescriptor{{
		Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
		Digest: map[string]string{"sha256": strings.Repeat("a", 64)},
	}}, nil)
	sut.SetImpl(mock)

	sut.SetState(generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}))
	require.NoError(t, sut.GenerateBillOfMaterials())

	require.NoError(t, sut.StageArtifacts())
	require.Equal(t, 0, mock.AddVEXDocumentsCallCount())
	require.Equal(t, 0, mock.AddImageVEXDocumentsCallCount())
}

func TestSubmitStageImpl(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // Submit fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.SubmitReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.Submit(false)
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestGenerateBillOfMaterials(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{
			// GoModDownload fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GoModDownloadReturns(err)
			},
			shouldError: true,
		},
		{
			// OpenRepo fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.OpenRepoReturns(nil, err)
			},
			shouldError: true,
		},
		{
			// Checkout fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.CheckoutReturns(err)
			},
			shouldError: true,
		},
		{
			// GenerateSourceTreeBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(nil, err)
			},
			shouldError: true,
		},
		{
			// GenerateVersionArtifactsBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.GenerateVersionArtifactsBOMReturns(nil, err)
			},
			shouldError: true,
		},
		{
			// WriteSourceBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.GenerateVersionArtifactsBOMReturns(nil, err)
			},
			shouldError: true,
		},
		{
			// WriteSourceBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
				mock.WriteSourceBOMReturns(err)
			},
			shouldError: true,
		},
		{
			// success
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
				mock.WriteSourceBOMReturns(nil)
			},
			shouldError: false,
		},
		// Functions called inside of GenerateVersionArtifactsBOM
		{
			// buildBaseArtifactsSBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.WriteSourceBOMReturns(nil)
				mock.BuildBaseArtifactsSBOMReturns(&spdx.Document{}, err)
			},
			shouldError: false,
		},
		{
			// AddTarfilesToSBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.WriteSourceBOMReturns(nil)
				mock.BuildBaseArtifactsSBOMReturns(&spdx.Document{}, nil)
				mock.AddTarfilesToSBOMReturns(err)
				mock.AddBinariesToSBOMReturns(nil)
			},
			shouldError: false,
		},
		{
			// AddBinariesToSBOM fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.GenerateSourceTreeBOMReturns(&spdx.Document{}, nil)
				mock.WriteSourceBOMReturns(nil)
				mock.BuildBaseArtifactsSBOMReturns(&spdx.Document{}, nil)
				mock.AddTarfilesToSBOMReturns(nil)
				mock.AddBinariesToSBOMReturns(err)
			},
			shouldError: false,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		sut.SetState(
			generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.GenerateBillOfMaterials()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestGenerateBillOfMaterialsChecksOutReleaseBranch(t *testing.T) {
	opts := anago.DefaultStageOptions()
	opts.ReleaseBranch = "release-1.38"
	sut := anago.NewDefaultStage(opts)
	sut.SetState(
		generateTestingStageState(&testStateParameters{versionsTag: &testVersionTag}),
	)

	mock := &anagofakes.FakeStageImpl{}

	var steps []string

	mock.CheckoutCalls(func(_ *git.Repo, rev string, _ ...string) error {
		steps = append(steps, "checkout "+rev)

		return nil
	})
	mock.GenerateSourceTreeBOMCalls(func(*bom.GenerateOptions) (*spdx.Document, error) {
		steps = append(steps, "generate source SBOM")

		return &spdx.Document{}, nil
	})
	mock.GenerateVersionArtifactsBOMReturns(&anago.ArtifactsBOM{Doc: &spdx.Document{}}, nil)
	sut.SetImpl(mock)

	require.NoError(t, sut.GenerateBillOfMaterials())
	require.Equal(t, []string{"checkout release-1.38", "generate source SBOM"}, steps)
}

func TestTagRepositoryIdempotent(t *testing.T) {
	// Test with single version to isolate the issue
	singleVersions := release.NewReleaseVersions(
		"v1.20.0-beta.1", "", "", "v1.20.0-beta.1", "",
	)
	rcReleaseBranchVersions := release.NewReleaseVersions(
		"v1.20.0-rc.0", "", "v1.20.0-rc.0", "", "",
	)

	for _, tc := range []struct {
		name                string
		prepare             func(*anagofakes.FakeStageImpl)
		versions            *release.Versions
		releaseBranch       string
		createReleaseBranch bool
		shouldError         bool
	}{
		{
			name: "tag exists and points to correct commit - should skip",
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("1234567890abcdef", nil)
				mock.RevParseReturns("1234567890abcdef", nil)
			},
			versions:      singleVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   false,
		},
		{
			name: "tag exists but points to wrong commit - should error",
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("wrongcommit1234567890abcdef", nil)
				mock.RevParseReturns("1234567890abcdef", nil)
			},
			versions:      singleVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
		{
			name: "tag exists but RevParse fails - should error",
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("1234567890abcdef", nil)
				mock.RevParseReturns("", err)
			},
			versions:      singleVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
		{
			name: "release branch tag on empty commit above build commit - should skip",
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("emptyReleaseCommit", nil) // tag on empty release commit
				mock.RevParseReturns("buildVersionCommit", nil)    // expected and tag parent both = build commit
			},
			versions:            rcReleaseBranchVersions,
			releaseBranch:       "release-1.20",
			createReleaseBranch: true,
			shouldError:         false,
		},
		{
			name: "default branch tag points to child of build commit - should error",
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.RevParseTagReturns("childOfBuildCommit", nil)
				mock.RevParseReturns("buildVersionCommit", nil) // parent would match, but not a release branch
			},
			versions:      singleVersions,
			releaseBranch: git.DefaultBranch,
			shouldError:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := anago.DefaultStageOptions()
			opts.BuildVersion = "v1.20.0-beta.1.358+4628c605aadb9b"
			opts.ReleaseBranch = tc.releaseBranch
			state := anago.DefaultState()
			err := opts.Validate(state)
			require.NoError(t, err)

			sut := anago.NewDefaultStage(opts)

			state.SetVersions(tc.versions)
			state.SetCreateReleaseBranch(tc.createReleaseBranch)
			sut.SetState(&anago.StageState{State: state})

			mock := &anagofakes.FakeStageImpl{}
			tc.prepare(mock)
			sut.SetImpl(mock)

			err = sut.TagRepository()
			if tc.shouldError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestVerifyArtifactsImpl(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeStageImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeStageImpl) {},
			shouldError: false,
		},
		{ // VerifyArtifacts fails
			prepare: func(mock *anagofakes.FakeStageImpl) {
				mock.VerifyArtifactsReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultStageOptions()
		sut := anago.NewDefaultStage(opts)
		mock := &anagofakes.FakeStageImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)
		sut.SetState(
			generateTestingStageState(
				&testStateParameters{versionsTag: &testVersionTag},
			),
		)

		err := sut.VerifyArtifacts()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}
