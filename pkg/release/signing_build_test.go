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

package release_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	slsa "github.com/in-toto/attestation/go/predicates/provenance/v1"
	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/cloudbuild/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"k8s.io/release/pkg/release"
	"k8s.io/release/pkg/release/releasefakes"
)

const (
	sbBuildID      = release.FixtureBuildID
	sbBuildVersion = release.FixtureBuildVersion
	sbVersion      = release.FixtureVersion
	sbBucket       = release.ProductionBucket
	sbRegistry     = release.GCRIOPathStaging
	sbKrelCommit   = release.FixtureKrelCommit
	sbK8sCommit    = release.FixtureK8sCommit
	sbDigestA      = release.FixtureDigestA
	sbDigestB      = release.FixtureDigestB
	sbDigestC      = release.FixtureDigestC
	sbTrigger      = release.FixtureStageTrigger
	sbMockTrigger  = release.FixtureMockStageTrigger

	// sbOtherVersion is a second version of a stage, as at branch creation.
	sbOtherVersion = "v1.39.0-alpha.0"
)

func sbStagePath(rest string) string {
	return sbStagePathIn(sbBucket, rest)
}

func sbStagePathIn(bucket, rest string) string {
	return "gs://" + path.Join(bucket, release.StagePath, sbBuildVersion, rest)
}

func sbKubectl(bucket, version string) string {
	return sbStagePathIn(bucket, version+"/"+release.GCSStagePath+"/"+version+"/bin/linux/amd64/kubectl")
}

func sbSubject(name, digest string) *intoto.ResourceDescriptor {
	return &intoto.ResourceDescriptor{Name: name, Digest: map[string]string{"sha256": digest}}
}

// signingBuildTest is a signing build of a stage with one staged release
// file and one image per version. Its fakes act like the bucket and the
// signer: written bundles land in objects, and the bundles signed verify to
// their statements through verified.
type signingBuildTest struct {
	sut      *release.SigningBuild
	opts     *release.SigningBuildOptions
	mock     *releasefakes.FakeSigningBuildImpl
	objects  map[string][]byte
	verified map[string][]byte

	// writtenAt and uploadedAt are when the staged files and images were
	// written, by gs:// path and digest. updatedAt is when the metadata of a
	// staged file changed last, if not when it was written.
	writtenAt  map[string]time.Time
	updatedAt  map[string]time.Time
	uploadedAt map[string]time.Time

	// imageDigests are the digests of the staged image of each version.
	imageDigests map[string]string

	// signed counts the bundles signed, calls logs the calls that publish,
	// in their order.
	signed int
	calls  []string
}

func newSigningBuildTest(t *testing.T, build *cloudbuild.Build, versions ...string) *signingBuildTest {
	t.Helper()

	if len(versions) == 0 {
		versions = []string{sbVersion}
	}

	scratch := t.TempDir()
	bucket := strings.TrimPrefix(build.Substitutions["_STAGE_BUCKET"], "gs://")
	stagePath := func(rest string) string { return sbStagePathIn(bucket, rest) }
	st := &signingBuildTest{
		mock:         &releasefakes.FakeSigningBuildImpl{},
		objects:      map[string][]byte{},
		verified:     map[string][]byte{},
		updatedAt:    map[string]time.Time{},
		imageDigests: map[string]string{},
	}

	st.opts = release.DefaultSigningBuildOptions()
	st.opts.BuildID = sbBuildID
	st.opts.StageTriggerID = sbTrigger
	st.opts.MockStageTriggerID = sbMockTrigger
	st.opts.ScratchDirectory = scratch
	st.opts.OutputDirectory = filepath.Join(scratch, "out")

	// Everything was written while the stage build ran.
	during := time.Date(2026, 11, 25, 16, 20, 26, 0, time.UTC)
	st.writtenAt = map[string]time.Time{stagePath(release.SourcesTar): during}
	st.uploadedAt = map[string]time.Time{}
	files := make([]*intoto.ResourceDescriptor, 0, 1+3*len(versions))
	files = append(files, sbSubject(stagePath(release.SourcesTar), sbDigestC))

	for i, version := range versions {
		kubectl := sbKubectl(bucket, version)
		files = append(files,
			// Written by the release after the stage, so neither attested
			// nor checked.
			sbSubject(kubectl+".sig", sbDigestB),
			sbSubject(kubectl+".cert", sbDigestB),
			sbSubject(kubectl, sbDigestA),
		)
		st.writtenAt[kubectl] = during

		st.imageDigests[version] = []string{sbDigestB, sbDigestC}[i]
		st.uploadedAt["sha256:"+st.imageDigests[version]] = during
	}

	st.mock.GetBuildReturns(build, nil)
	st.mock.DownloadStageCalls(func(_, dir string) error {
		for _, version := range versions {
			if err := os.MkdirAll(filepath.Join(dir, sbBuildVersion, version, release.GCSStagePath), 0o750); err != nil {
				return err
			}
		}

		return nil
	})
	st.mock.FileSubjectsReturns(files, nil)
	st.mock.ImageSubjectsCalls(func(registry, version, _ string) ([]*intoto.ResourceDescriptor, error) {
		return []*intoto.ResourceDescriptor{sbSubject(registry+"/kube-apiserver-amd64", st.imageDigests[version])}, nil
	})
	st.mock.FinalSubjectsCalls(func(_, bucket, version string) ([]*intoto.ResourceDescriptor, error) {
		return []*intoto.ResourceDescriptor{
			sbSubject("gs://"+bucket+"/release/"+version+"/bin/linux/amd64/kubectl", sbDigestA),
		}, nil
	})
	st.mock.StagedObjectsCalls(func(_ context.Context, gcsPath string) (map[string]release.StagedObject, error) {
		require.Equal(t, stagePath("")+"/", gcsPath)

		objects := map[string]release.StagedObject{}

		for name, at := range st.writtenAt {
			updated, ok := st.updatedAt[name]
			if !ok {
				updated = at
			}

			objects[name] = release.StagedObject{Created: at, Updated: updated}
		}

		return objects, nil
	})
	st.mock.ImageUploadsCalls(func(context.Context, string) (map[string]time.Time, error) {
		return st.uploadedAt, nil
	})
	st.mock.ReadObjectCalls(func(gcsPath string) ([]byte, error) {
		data, ok := st.objects[gcsPath]
		if !ok {
			return nil, os.ErrNotExist
		}

		return data, nil
	})
	st.mock.VerifyProvenanceCalls(func(data []byte, _, _ string) ([]byte, error) {
		payload, ok := st.verified[string(data)]
		if !ok {
			return nil, errors.New("does not verify")
		}

		return payload, nil
	})
	st.mock.SignCalls(func(_ string, paths []string) (map[string][]byte, error) {
		st.calls = append(st.calls, "sign")
		bundles := map[string][]byte{}

		for _, p := range paths {
			payload, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}

			st.signed++
			bundle := fmt.Sprintf("bundle %d of %s", st.signed, filepath.Base(p))
			st.verified[bundle] = payload
			bundles[p] = []byte(bundle)
		}

		return bundles, nil
	})
	st.mock.AttachCalls(func(_, gcsPath string, _ []byte) (int, error) {
		st.calls = append(st.calls, "attach "+gcsPath)

		return 1, nil
	})
	st.mock.WriteObjectCalls(func(gcsPath string, data []byte) error {
		st.calls = append(st.calls, "write "+gcsPath)
		st.objects[gcsPath] = data

		return nil
	})

	st.sut = release.NewSigningBuild(st.opts)
	st.sut.SetImpl(st.mock)

	return st
}

func (st *signingBuildTest) finalSubjects(subjects ...*intoto.ResourceDescriptor) {
	st.mock.FinalSubjectsCalls(func(string, string, string) ([]*intoto.ResourceDescriptor, error) {
		return subjects, nil
	})
}

// requireNothingPublished checks that nothing was signed, attached or
// written.
func (st *signingBuildTest) requireNothingPublished(t *testing.T) {
	t.Helper()

	require.Zero(t, st.mock.SignCallCount())
	require.Zero(t, st.mock.AttachCallCount())
	require.Zero(t, st.mock.WriteObjectCallCount())
}

var (
	sbFilesRemote  = sbStagePath(release.SigningBuildProvenanceFilename)
	sbImagesRemote = sbStagePath(release.SigningBuildImageProvenanceFilename)
	sbFinalRemote  = sbStagePath(sbVersion + "/" + release.SigningBuildFinalProvenanceFilename)
)

func TestSigningBuildDryRun(t *testing.T) {
	t.Parallel()

	st := newSigningBuildTest(t, sbStageBuild())
	st.opts.DryRun = true

	// The release SBOM has more digests than the one the signing build
	// computes, so the final provenance names only that one.
	releaseFile := "gs://" + sbBucket + "/release/" + sbVersion + "/bin/linux/amd64/kubectl"
	st.finalSubjects(&intoto.ResourceDescriptor{
		Name: releaseFile, Digest: map[string]string{"sha256": sbDigestA, "sha512": sbDigestB + sbDigestB},
	})

	require.NoError(t, st.sut.Run(t.Context()))
	st.requireNothingPublished(t)
	require.Zero(t, st.mock.ReadObjectCallCount())

	gcsPath, _ := st.mock.DownloadStageArgsForCall(0)
	require.Equal(t, sbStagePath("")+"/", gcsPath)

	out := st.opts.OutputDirectory
	files := sbReadStatement(t, filepath.Join(out, release.SigningBuildProvenanceFilename))
	images := sbReadStatement(t, filepath.Join(out, release.SigningBuildImageProvenanceFilename))
	final := sbReadStatement(t, filepath.Join(out, sbVersion+"-"+release.SigningBuildFinalProvenanceFilename))

	require.Len(t, files.GetSubject(), 2)
	require.Equal(t, []string{sbRegistry + "/kube-apiserver-amd64"}, sbSubjectNames(images))
	require.Equal(t, []string{releaseFile}, sbSubjectNames(final))
	require.Equal(t, map[string]string{"sha256": sbDigestA}, final.GetSubject()[0].GetDigest())

	predicate := &slsa.Provenance{}
	data, err := protojson.Marshal(files.GetPredicate())
	require.NoError(t, err)
	require.NoError(t, protojson.Unmarshal(data, predicate))

	require.Equal(t, release.SigningBuildType, predicate.GetBuildDefinition().GetBuildType())
	require.Equal(t, release.SigningBuildBuilder, predicate.GetRunDetails().GetBuilder().GetId())
	require.Equal(t, sbBuildID, predicate.GetRunDetails().GetMetadata().GetInvocationId())

	external := predicate.GetBuildDefinition().GetExternalParameters().GetFields()
	require.Equal(t, sbBuildVersion, external["buildVersion"].GetStringValue())
	require.True(t, external["nomock"].GetBoolValue())
	require.Len(t, external["steps"].GetListValue().GetValues(), 3)
	require.Equal(t, sbBuildVersion, external["substitutions"].GetStructValue().GetFields()["_BUILDVERSION"].GetStringValue())
	require.NotContains(t, external["substitutions"].GetStructValue().GetFields(), "_GCP_USER_TAG")

	// The Kubernetes source, krel and the step images, once per name and
	// digest.
	deps := predicate.GetBuildDefinition().GetResolvedDependencies()
	require.Len(t, deps, 4)
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes", deps[0].GetUri())
	require.Equal(t, sbK8sCommit, deps[0].GetDigest()["gitCommit"])
	require.Equal(t, "git+https://github.com/kubernetes/release@"+sbKrelCommit, deps[1].GetUri())
	require.Equal(t, sbKrelCommit, deps[1].GetDigest()["gitCommit"])
}

func TestSigningBuildSignsAndKeeps(t *testing.T) {
	t.Parallel()

	st := newSigningBuildTest(t, sbStageBuild())

	// Nothing signed yet: every statement is signed and written, the image
	// one attached.
	require.NoError(t, st.sut.Run(t.Context()))
	require.Equal(t, 1, st.mock.SignCallCount())

	signer, paths := st.mock.SignArgsForCall(0)
	require.Equal(t, release.SigningBuildSigner, signer)
	require.Len(t, paths, 3)

	registry, attached, bundle := st.mock.AttachArgsForCall(0)
	require.Equal(t, sbRegistry, registry)
	require.Equal(t, sbImagesRemote, attached)
	require.Equal(t, st.objects[sbImagesRemote], bundle, "the bundle attached is the one written")
	require.Equal(t, 1, st.mock.AttachCallCount())
	require.ElementsMatch(t, []string{sbFilesRemote, sbImagesRemote, sbFinalRemote}, sbWritten(st.mock))

	// A rerun keeps the bundles, signs and writes nothing, and attaches the
	// image provenance again, which adds nothing to the images.
	written := st.mock.WriteObjectCallCount()

	require.NoError(t, st.sut.Run(t.Context()))
	require.Equal(t, 1, st.mock.SignCallCount())
	require.Equal(t, written, st.mock.WriteObjectCallCount())

	_, attached, bundle = st.mock.AttachArgsForCall(1)
	require.Equal(t, sbImagesRemote, attached)
	require.Equal(t, st.objects[sbImagesRemote], bundle)

	// A bundle that doesn't verify, or holds another statement, is signed
	// and written again, the others are kept.
	delete(st.verified, string(st.objects[sbFilesRemote]))
	st.verified[string(st.objects[sbImagesRemote])] = []byte(`{"_type":"https://in-toto.io/Statement/v1"}`)

	require.NoError(t, st.sut.Run(t.Context()))
	require.Equal(t, 2, st.mock.SignCallCount())

	_, paths = st.mock.SignArgsForCall(1)
	require.Len(t, paths, 2)
	require.ElementsMatch(t, []string{sbFilesRemote, sbImagesRemote}, sbWritten(st.mock)[written:])

	_, _, bundle = st.mock.AttachArgsForCall(2)
	require.Equal(t, st.objects[sbImagesRemote], bundle, "the new bundle is attached")
}

func TestSigningBuildPublishesInOrder(t *testing.T) {
	t.Parallel()

	// It signs, then attaches and only then writes the bundles, so that a
	// bundle in the bucket is attached as well.
	st := newSigningBuildTest(t, sbStageBuild())
	require.NoError(t, st.sut.Run(t.Context()))
	require.Equal(t, "sign", st.calls[0])
	require.Equal(t, "attach "+sbImagesRemote, st.calls[1])
	require.ElementsMatch(t, []string{
		"write " + sbFilesRemote, "write " + sbImagesRemote, "write " + sbFinalRemote,
	}, st.calls[2:])

	for name, tc := range map[string]struct {
		prepare func(*releasefakes.FakeSigningBuildImpl)
		wantErr string
	}{
		"signing fails": {
			prepare: func(m *releasefakes.FakeSigningBuildImpl) {
				m.SignCalls(nil)
				m.SignReturns(nil, errors.New("boom"))
			},
			wantErr: "signing: boom",
		},
		"signing misses a statement": {
			prepare: func(m *releasefakes.FakeSigningBuildImpl) {
				m.SignCalls(nil)
				m.SignReturns(map[string][]byte{}, nil)
			},
			wantErr: "signing gave no bundle",
		},
		"attaching fails": {
			prepare: func(m *releasefakes.FakeSigningBuildImpl) {
				m.AttachCalls(nil)
				m.AttachReturns(0, errors.New("boom"))
			},
			wantErr: "attaching " + sbImagesRemote,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, sbStageBuild())
			tc.prepare(st.mock)

			require.ErrorContains(t, st.sut.Run(t.Context()), tc.wantErr)
			require.Zero(t, st.mock.WriteObjectCallCount(), "no bundle is written that isn't attached")
		})
	}
}

func TestSigningBuildSeveralVersions(t *testing.T) {
	t.Parallel()

	// A stage at branch creation stages two versions: each gets its final
	// provenance, and the image provenance covers the images of both.
	st := newSigningBuildTest(t, sbStageBuild(), sbVersion, sbOtherVersion)
	st.opts.DryRun = true

	require.NoError(t, st.sut.Run(t.Context()))
	require.Equal(t, 2, st.mock.ImageSubjectsCallCount())

	out := st.opts.OutputDirectory
	files := sbReadStatement(t, filepath.Join(out, release.SigningBuildProvenanceFilename))
	images := sbReadStatement(t, filepath.Join(out, release.SigningBuildImageProvenanceFilename))

	require.Len(t, files.GetSubject(), 3)
	require.ElementsMatch(t, []string{sbDigestB, sbDigestC}, []string{
		images.GetSubject()[0].GetDigest()["sha256"], images.GetSubject()[1].GetDigest()["sha256"],
	})

	for _, version := range []string{sbVersion, sbOtherVersion} {
		final := sbReadStatement(t, filepath.Join(out, version+"-"+release.SigningBuildFinalProvenanceFilename))
		require.Equal(t, []string{"gs://" + sbBucket + "/release/" + version + "/bin/linux/amd64/kubectl"}, sbSubjectNames(final))
	}

	// Signed, a final provenance goes into the directory of each version.
	st.opts.DryRun = false
	require.NoError(t, st.sut.Run(t.Context()))
	require.ElementsMatch(t, []string{
		sbFilesRemote, sbImagesRemote, sbFinalRemote,
		sbStagePath(sbOtherVersion + "/" + release.SigningBuildFinalProvenanceFilename),
	}, sbWritten(st.mock))

	// The images of every version are checked.
	st = newSigningBuildTest(t, sbStageBuild(), sbVersion, sbOtherVersion)
	st.uploadedAt["sha256:"+sbDigestC] = time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC)

	require.ErrorContains(t, st.sut.Run(t.Context()), "@sha256:"+sbDigestC+" was uploaded at")
	st.requireNothingPublished(t)
}

func TestSigningBuildScratchDirectory(t *testing.T) {
	t.Parallel()

	// Without a scratch directory, it downloads to a temporary one, which
	// is gone afterwards.
	st := newSigningBuildTest(t, sbStageBuild())
	st.opts.ScratchDirectory = ""

	require.NoError(t, st.sut.Run(t.Context()))

	_, dir := st.mock.DownloadStageArgsForCall(0)
	require.NotEmpty(t, dir)
	require.NoDirExists(t, dir)

	// In a given one, the files of an earlier run are cleared before the
	// download.
	st = newSigningBuildTest(t, sbStageBuild())
	stale := filepath.Join(st.opts.ScratchDirectory, sbBuildVersion, "gone-from-the-bucket")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o750))
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o600))

	require.NoError(t, st.sut.Run(t.Context()))
	require.NoFileExists(t, stale)
	require.DirExists(t, st.opts.ScratchDirectory)
}

// sbStageBuild returns the record of a nomock stage build.
func sbStageBuild() *cloudbuild.Build {
	return release.FixtureStageBuild()
}

// sbMockStageBuild returns the record of a mock stage build.
func sbMockStageBuild() *cloudbuild.Build {
	build := sbStageBuild()
	delete(build.Substitutions, "_NOMOCK")
	build.Steps[1].Args = []string{"bin/krel", "stage", ""}
	build.Substitutions["_STAGE_BUCKET"] = "gs://" + release.TestBucket
	build.Substitutions["_STAGE_REGISTRY"] = release.GCRIOPathMock
	build.BuildTriggerId = sbMockTrigger
	build.ServiceAccount = "projects/k8s-release/serviceAccounts/" + release.MockStageServiceAccount

	return build
}

func TestSigningBuildMockStage(t *testing.T) {
	t.Parallel()

	// The production signer doesn't sign mock stages, even from its trigger
	// and run as its stage account.
	build := sbMockStageBuild()
	build.BuildTriggerId = sbTrigger
	build.ServiceAccount = release.StageServiceAccount

	st := newSigningBuildTest(t, build)
	require.ErrorContains(t, st.sut.Run(t.Context()), "is a mock stage")
	require.Zero(t, st.mock.DownloadStageCallCount())
	st.requireNothingPublished(t)

	// The mock signer does, from the mock stage trigger and run as the mock
	// stage account.
	build.BuildTriggerId = sbMockTrigger
	build.ServiceAccount = release.MockStageServiceAccount
	st.opts.Signer = release.SigningBuildMockSigner
	require.NoError(t, st.sut.Run(t.Context()))

	signer, _ := st.mock.SignArgsForCall(0)
	require.Equal(t, release.SigningBuildMockSigner, signer)

	registry, _, _ := st.mock.AttachArgsForCall(0)
	require.Equal(t, release.GCRIOPathMock, registry)
}

func TestSigningBuildChecksWhoRanTheStage(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		build   func() *cloudbuild.Build
		signer  string
		opts    func(*release.SigningBuildOptions)
		wantErr string
	}{
		"submitted by hand": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.BuildTriggerId = ""

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: "not by the stage trigger " + sbTrigger,
		},
		"another trigger": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.BuildTriggerId = "33333333-3333-3333-3333-333333333333"

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: "not by the stage trigger",
		},
		"mock trigger for the production signer": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.BuildTriggerId = sbMockTrigger

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: "not by the stage trigger " + sbTrigger,
		},
		"production trigger for the mock signer": {
			build: func() *cloudbuild.Build {
				b := sbMockStageBuild()
				b.BuildTriggerId = sbTrigger

				return b
			},
			signer:  release.SigningBuildMockSigner,
			wantErr: "not by the stage trigger " + sbMockTrigger,
		},
		"mock stage account for the production signer": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.ServiceAccount = "projects/k8s-release/serviceAccounts/" + release.MockStageServiceAccount

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: `ran as "` + release.MockStageServiceAccount + `", not as ` + release.StageServiceAccount,
		},
		"production stage account for the mock signer": {
			build: func() *cloudbuild.Build {
				b := sbMockStageBuild()
				b.ServiceAccount = "projects/k8s-release/serviceAccounts/" + release.StageServiceAccount

				return b
			},
			signer:  release.SigningBuildMockSigner,
			wantErr: `ran as "` + release.StageServiceAccount + `", not as ` + release.MockStageServiceAccount,
		},
		"another service account": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.ServiceAccount = "projects/k8s-release/serviceAccounts/304687256732@cloudbuild.gserviceaccount.com"

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: `ran as "304687256732@cloudbuild.gserviceaccount.com"`,
		},
		"default service account": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.ServiceAccount = ""

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: `ran as ""`,
		},
		"no trigger ID set": {
			build:   sbStageBuild,
			signer:  release.SigningBuildSigner,
			opts:    func(o *release.SigningBuildOptions) { o.StageTriggerID = "" },
			wantErr: "no stage trigger ID",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, tc.build())
			st.opts.Signer = tc.signer

			if tc.opts != nil {
				tc.opts(st.opts)
			}

			require.ErrorContains(t, st.sut.Run(t.Context()), tc.wantErr)
			require.Zero(t, st.mock.DownloadStageCallCount())
			st.requireNothingPublished(t)
		})
	}
}

func TestSigningBuildAcceptsBareServiceAccount(t *testing.T) {
	t.Parallel()

	build := sbStageBuild()
	build.ServiceAccount = release.StageServiceAccount

	require.NoError(t, newSigningBuildTest(t, build).sut.Run(t.Context()))
}

func TestSigningBuildPinsSignerLocations(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		build   func() *cloudbuild.Build
		signer  string
		wantErr string
	}{
		"mock stage pushing to the production registry": {
			build: func() *cloudbuild.Build {
				b := sbMockStageBuild()
				b.Substitutions["_STAGE_REGISTRY"] = release.GCRIOPathStaging

				return b
			},
			signer:  release.SigningBuildMockSigner,
			wantErr: "staged to registry " + release.GCRIOPathStaging,
		},
		"nomock stage in the mock bucket": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.Substitutions["_STAGE_BUCKET"] = "gs://" + release.TestBucket

				return b
			},
			signer:  release.SigningBuildSigner,
			wantErr: "staged to bucket " + release.TestBucket,
		},
		"nomock stage for the mock signer": {
			build: func() *cloudbuild.Build {
				b := sbStageBuild()
				b.BuildTriggerId = sbMockTrigger
				b.ServiceAccount = "projects/k8s-release/serviceAccounts/" + release.MockStageServiceAccount

				return b
			},
			signer:  release.SigningBuildMockSigner,
			wantErr: "is a nomock stage",
		},
		// krel stage writes to production with --nomock, whatever the
		// substitutions say.
		"nomock stage with mock locations for the mock signer": {
			build: func() *cloudbuild.Build {
				b := sbMockStageBuild()
				b.Steps[1].Args = []string{"bin/krel", "stage", "--nomock"}

				return b
			},
			signer:  release.SigningBuildMockSigner,
			wantErr: "is a nomock stage",
		},
		"another signer": {
			build:   sbStageBuild,
			signer:  "someone@example.com",
			wantErr: "neither the production nor the mock signer",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, tc.build())
			st.opts.Signer = tc.signer

			require.ErrorContains(t, st.sut.Run(t.Context()), tc.wantErr)
			require.Zero(t, st.mock.DownloadStageCallCount())
			st.requireNothingPublished(t)
		})
	}
}

func TestSigningBuildChecksReleaseFiles(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		subject *intoto.ResourceDescriptor
		wantErr string
	}{
		"digest differs": {
			subject: sbSubject("gs://"+sbBucket+"/release/v1.38.0-beta.1/bin/linux/amd64/kubectl", sbDigestB),
			wantErr: "but the staged file",
		},
		"not staged": {
			subject: sbSubject("gs://"+sbBucket+"/release/v1.38.0-beta.1/bin/linux/amd64/kubeadm", sbDigestA),
			wantErr: "is not staged",
		},
		"elsewhere": {
			subject: sbSubject("gs://other-bucket/release/v1.38.0-beta.1/bin/linux/amd64/kubectl", sbDigestA),
			wantErr: "is not in",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, sbStageBuild())
			st.finalSubjects(tc.subject)

			require.ErrorContains(t, st.sut.Run(t.Context()), tc.wantErr)
			st.requireNothingPublished(t)
		})
	}
}

func TestSigningBuildRejectsTampering(t *testing.T) {
	t.Parallel()

	kubectl := sbKubectl(sbBucket, sbVersion)
	image := "sha256:" + sbDigestB

	// The stage build ran from 15:56:49.36 to 16:26:50.33.
	for name, tc := range map[string]struct {
		prepare func(*signingBuildTest)
		wantErr string
	}{
		"file replaced after the stage": {
			prepare: func(st *signingBuildTest) { st.writtenAt[kubectl] = time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC) },
			wantErr: "outside of the stage build",
		},
		"file metadata changed after the stage": {
			prepare: func(st *signingBuildTest) { st.updatedAt[kubectl] = time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC) },
			wantErr: "updated at 2026-11-25T17:00:00Z, outside of the stage build",
		},
		"file older than the stage": {
			prepare: func(st *signingBuildTest) { st.writtenAt[kubectl] = time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC) },
			wantErr: "outside of the stage build",
		},
		"file not in the bucket": {
			prepare: func(st *signingBuildTest) { delete(st.writtenAt, kubectl) },
			wantErr: "is not in the bucket",
		},
		"tag moved to an image uploaded later": {
			prepare: func(st *signingBuildTest) { st.uploadedAt[image] = time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC) },
			wantErr: "was uploaded at",
		},
		"tag moved to an older image": {
			prepare: func(st *signingBuildTest) { st.uploadedAt[image] = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC) },
			wantErr: "was uploaded at",
		},
		"image not in its repository": {
			prepare: func(st *signingBuildTest) { delete(st.uploadedAt, image) },
			wantErr: "is not in its repository",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, sbStageBuild())
			tc.prepare(st)

			require.ErrorContains(t, st.sut.Run(t.Context()), tc.wantErr)
			st.requireNothingPublished(t)
		})
	}
}

func TestSigningBuildStageWindowSlack(t *testing.T) {
	t.Parallel()

	// A file written in the second the stage build started, or an image
	// uploaded in the second after it finished, is within it.
	st := newSigningBuildTest(t, sbStageBuild())
	st.writtenAt[sbStagePath(release.SourcesTar)] = time.Date(2026, 11, 25, 15, 56, 49, 0, time.UTC)
	st.uploadedAt["sha256:"+sbDigestB] = time.Date(2026, 11, 25, 16, 26, 51, 0, time.UTC)

	require.NoError(t, st.sut.Run(t.Context()))
}

func TestSigningBuildFailures(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(*releasefakes.FakeSigningBuildImpl){
		"get build": func(m *releasefakes.FakeSigningBuildImpl) { m.GetBuildReturns(nil, errors.New("boom")) },
		"download": func(m *releasefakes.FakeSigningBuildImpl) {
			m.DownloadStageCalls(nil)
			m.DownloadStageReturns(errors.New("boom"))
		},
		"file subjects": func(m *releasefakes.FakeSigningBuildImpl) { m.FileSubjectsReturns(nil, errors.New("boom")) },
		"image subjects": func(m *releasefakes.FakeSigningBuildImpl) {
			m.ImageSubjectsCalls(nil)
			m.ImageSubjectsReturns(nil, errors.New("boom"))
		},
		"final subjects": func(m *releasefakes.FakeSigningBuildImpl) {
			m.FinalSubjectsCalls(nil)
			m.FinalSubjectsReturns(nil, errors.New("boom"))
		},
		"read object": func(m *releasefakes.FakeSigningBuildImpl) {
			m.ReadObjectCalls(nil)
			m.ReadObjectReturns(nil, errors.New("boom"))
		},
		"staged objects": func(m *releasefakes.FakeSigningBuildImpl) {
			m.StagedObjectsCalls(nil)
			m.StagedObjectsReturns(nil, errors.New("boom"))
		},
		"image uploads": func(m *releasefakes.FakeSigningBuildImpl) {
			m.ImageUploadsCalls(nil)
			m.ImageUploadsReturns(nil, errors.New("boom"))
		},
		"write object": func(m *releasefakes.FakeSigningBuildImpl) {
			m.WriteObjectCalls(nil)
			m.WriteObjectReturns(errors.New("boom"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSigningBuildTest(t, sbStageBuild())
			prepare(st.mock)

			require.ErrorContains(t, st.sut.Run(t.Context()), "boom")
		})
	}
}

func sbReadStatement(t *testing.T, file string) *intoto.Statement {
	t.Helper()

	data, err := os.ReadFile(file)
	require.NoError(t, err)

	s := &intoto.Statement{}
	require.NoError(t, protojson.Unmarshal(data, s))
	require.NoError(t, s.Validate())

	return s
}

// sbWritten returns the gs:// paths written, in their order.
func sbWritten(mock *releasefakes.FakeSigningBuildImpl) []string {
	res := make([]string, 0, mock.WriteObjectCallCount())
	for i := range mock.WriteObjectCallCount() {
		gcsPath, _ := mock.WriteObjectArgsForCall(i)
		res = append(res, gcsPath)
	}

	return res
}

func sbSubjectNames(s *intoto.Statement) []string {
	res := make([]string, 0, len(s.GetSubject()))
	for _, sub := range s.GetSubject() {
		res = append(res, sub.GetName())
	}

	return res
}
