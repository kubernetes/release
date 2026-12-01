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
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/release/pkg/anago"
	"k8s.io/release/pkg/anago/anagofakes"
	"k8s.io/release/pkg/release"
)

func generateTestingReleaseState(params *testStateParameters) *anago.ReleaseState {
	state := anago.DefaultReleaseState()
	if params.versionsTag != nil {
		state.SetVersions(release.NewReleaseVersions(*params.versionsTag, *params.versionsTag, "", "", ""))
	}

	if params.createReleaseBranch != nil {
		state.SetCreateReleaseBranch(*params.createReleaseBranch)
	}

	return state
}

func TestInitLogFileRelease(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // ToFile fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.ToFileReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)

		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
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

func TestCheckPrerequisitesRelease(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // CheckPrerequisites fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckPrerequisitesReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)

		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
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

func TestCheckReleaseBranchStateRelease(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // BranchNeedsCreation fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.BranchNeedsCreationReturns(false, err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)

		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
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

func TestGenerateReleaseVersionRelease(t *testing.T) {
	for _, tc := range []struct {
		prepare             func(*anagofakes.FakeReleaseImpl)
		createReleaseBranch bool
		shouldError         bool
	}{
		{ // success
			createReleaseBranch: true,
			prepare:             func(*anagofakes.FakeReleaseImpl) {},
			shouldError:         false,
		},
		{ // PrepareWorkspaceRelease fails
			createReleaseBranch: true,
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.GenerateReleaseVersionReturns(nil, err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()

		sut := anago.NewDefaultRelease(opts)
		createReleaseBranch := tc.createReleaseBranch
		sut.SetState(
			generateTestingReleaseState(&testStateParameters{
				createReleaseBranch: &createReleaseBranch,
			}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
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

func TestPushArtifacts(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // SignProvenance fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.SignProvenanceReturns(err)
			},
			shouldError: true,
		},
		{ // CheckReleaseBucket fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckReleaseBucketReturns(err)
			},
			shouldError: true,
		},
		{ // CopyStagedFromGCSReturns fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CopyStagedFromGCSReturns(err)
			},
			shouldError: true,
		},
		// TODO: bypassing this for now due to the fail in the promotion process
		// that sign the images. We will release the Feb/2023 patch releases without full
		// signatures but we will sign those in a near future in a deatached process
		// revert this change when the patches are out
		// { // ValidateImages fails
		// 	prepare: func(mock *anagofakes.FakeReleaseImpl) {
		// 		mock.ValidateImagesReturns(err)
		// 	},
		// 	shouldError: true,
		// },
		{ // PusblishVersion fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PublishVersionReturns(err)
			},
			shouldError: true,
		},
		{ // NormalizePath fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.NormalizePathReturns("", err)
			},
			shouldError: true,
		},
		{ // CopyToRemote fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CopyToRemoteReturns(err)
			},
			shouldError: true,
		},
		{ // PublishReleaseNotesIndex fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PublishReleaseNotesIndexReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()

		sut := anago.NewDefaultRelease(opts)

		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.PushArtifacts()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestPushArtifactsSignsProvenanceFirst(t *testing.T) {
	opts := anago.DefaultReleaseOptions()
	opts.NoMock = true
	opts.SigningAccount = "krel-staging@k8s-releng-prod.iam.gserviceaccount.com"
	sut := anago.NewDefaultRelease(opts)
	sut.SetState(
		generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
	)

	mock := &anagofakes.FakeReleaseImpl{}
	mock.SignProvenanceReturns(err)
	sut.SetImpl(mock)

	// A signing failure publishes nothing
	require.Error(t, sut.PushArtifacts())
	require.Equal(t, 1, mock.SignProvenanceCallCount())

	// Official releases require the final provenance, signed as the account
	// of the options
	account, _, required := mock.SignProvenanceArgsForCall(0)
	require.Equal(t, opts.SigningAccount, account)
	require.True(t, required)
	require.Zero(t, mock.CopyStagedFromGCSCallCount())
	require.Zero(t, mock.PublishVersionCallCount())
	require.Zero(t, mock.CopyToRemoteCallCount())
}

func TestPushArtifactsPublishesSigningBuildProvenance(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	t.Setenv("TMPDIR", t.TempDir())

	sut := anago.NewDefaultRelease(anago.DefaultReleaseOptions())
	sut.SetState(
		generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
	)

	destinations := func(mock *anagofakes.FakeReleaseImpl) []string {
		res := make([]string, 0, mock.CopyToRemoteCallCount())

		for i := range mock.CopyToRemoteCallCount() {
			_, _, to := mock.CopyToRemoteArgsForCall(i)
			res = append(res, to)
		}

		return res
	}

	// Without a verified provenance of the signing build, only the one of
	// level 1 gets published
	mock := &anagofakes.FakeReleaseImpl{}
	mock.NormalizePathReturns("gs://bucket/release", nil)
	sut.SetImpl(mock)
	require.NoError(t, sut.PushArtifacts())
	require.Contains(t, destinations(mock), "gs://bucket/release/"+testVersionTag+"/provenance.json")
	require.NotContains(t, destinations(mock), "gs://bucket/release/"+testVersionTag+"/provenance-v2.json")

	// With one, it gets published next to it
	require.NoError(t, os.WriteFile(release.SigningBuildFinalProvenancePath(testVersionTag), []byte("{}"), 0o600))

	mock = &anagofakes.FakeReleaseImpl{}
	mock.NormalizePathReturns("gs://bucket/release", nil)
	sut.SetImpl(mock)
	require.NoError(t, sut.PushArtifacts())
	require.Contains(t, destinations(mock), "gs://bucket/release/"+testVersionTag+"/provenance.json")
	require.Contains(t, destinations(mock), "gs://bucket/release/"+testVersionTag+"/provenance-v2.json")

	for i := range mock.CopyToRemoteCallCount() {
		_, from, to := mock.CopyToRemoteArgsForCall(i)
		if strings.HasSuffix(to, "/provenance-v2.json") {
			require.Equal(t, release.SigningBuildFinalProvenancePath(testVersionTag), from)
		}
	}
}

func TestCheckProvenanceRemovesStaleSigningBuildProvenance(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	t.Setenv("TMPDIR", t.TempDir())

	stale := release.SigningBuildFinalProvenancePath(testVersionTag)
	require.NoError(t, os.WriteFile(stale, []byte("{}"), 0o600))

	// Also when a mock release goes on without checking the provenance
	t.Setenv("K8S_ORG", "someone")

	sut := anago.NewDefaultRelease(anago.DefaultReleaseOptions())
	sut.SetState(
		generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
	)

	mock := &anagofakes.FakeReleaseImpl{}
	mock.CheckStageProvenanceReturns(err)
	sut.SetImpl(mock)

	require.NoError(t, sut.CheckProvenance())
	require.NoFileExists(t, stale)
}

func TestCheckProvenanceMockFailsOnSigningBuildProvenance(t *testing.T) {
	// Mock releases from forks go on when the stage provenance doesn't
	// verify, but not when the provenance of the signing build doesn't,
	// even if it's not a sigstore bundle.
	t.Setenv("K8S_ORG", "someone")

	sut := anago.NewDefaultRelease(anago.DefaultReleaseOptions())
	sut.SetState(
		generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
	)

	mock := &anagofakes.FakeReleaseImpl{}
	mock.CheckStageProvenanceReturns(
		fmt.Errorf("checking: %w", &release.SigningBuildProvenanceError{Err: release.ErrStageProvenanceUnsigned}),
	)
	sut.SetImpl(mock)

	require.Error(t, sut.CheckProvenance())
}

func TestPrepareWorkspaceRelease(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // PrepareWorkspaceRelease fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PrepareWorkspaceReleaseReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)
		mock := &anagofakes.FakeReleaseImpl{}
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

func TestSubmitReleaseImpl(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // Submit fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.SubmitReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)
		mock := &anagofakes.FakeReleaseImpl{}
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

func TestCreateAnnouncement(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // Create announcement fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CreateAnnouncementReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)
		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.CreateAnnouncement()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestPushGitObjects(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // Pushing list of branches fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PushBranchesReturns(err)
			},
			shouldError: true,
		},
		{ // Pushing list of tags fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PushTagsReturns(err)
			},
			shouldError: true,
		},
		{ // Pushing the main branch fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.PushMainBranchReturns(err)
			},
			shouldError: true,
		},
		{ // Creating the git pusher object fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.NewGitPusherReturns(nil, err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)
		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.PushGitObjects()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestUpdateGitHubPage(t *testing.T) {
	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // Pushing list of branches fails
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.UpdateGitHubPageReturns(err)
			},
			shouldError: true,
		},
	} {
		opts := anago.DefaultReleaseOptions()
		sut := anago.NewDefaultRelease(opts)
		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.UpdateGitHubPage()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestCheckProvenance(t *testing.T) {
	unsigned := fmt.Errorf("verifying staging provenance file: %w", release.ErrStageProvenanceUnsigned)

	for _, tc := range []struct {
		prepare     func(*anagofakes.FakeReleaseImpl)
		nomock      bool
		fork        bool
		shouldError bool
	}{
		{ // success
			prepare:     func(*anagofakes.FakeReleaseImpl) {},
			shouldError: false,
		},
		{ // Signed provenance does not verify in a mock release
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckStageProvenanceReturns(err)
			},
			shouldError: true,
		},
		{ // Unsigned provenance in a mock release
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckStageProvenanceReturns(unsigned)
			},
			shouldError: false,
		},
		{ // Provenance does not check in a mock release from a fork
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckStageProvenanceReturns(err)
			},
			fork:        true,
			shouldError: false,
		},
		{ // Provenance does not check in an official release
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckStageProvenanceReturns(err)
			},
			nomock:      true,
			shouldError: true,
		},
		{ // Unsigned provenance in an official release
			prepare: func(mock *anagofakes.FakeReleaseImpl) {
				mock.CheckStageProvenanceReturns(unsigned)
			},
			nomock:      true,
			shouldError: true,
		},
	} {
		if tc.fork {
			t.Setenv("K8S_ORG", "someone")
		} else {
			t.Setenv("K8S_ORG", release.DefaultK8sOrg)
		}

		opts := anago.DefaultReleaseOptions()
		opts.NoMock = tc.nomock
		sut := anago.NewDefaultRelease(opts)
		sut.SetState(
			generateTestingReleaseState(&testStateParameters{versionsTag: &testVersionTag}),
		)

		mock := &anagofakes.FakeReleaseImpl{}
		tc.prepare(mock)
		sut.SetImpl(mock)

		err := sut.CheckProvenance()
		if tc.shouldError {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}
