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
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/cloudbuild/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"sigs.k8s.io/bom/pkg/spdx"
	"sigs.k8s.io/release-sdk/object"
	"sigs.k8s.io/release-utils/hash"
)

func TestSigningBuildSignerFor(t *testing.T) {
	t.Parallel()

	const prefix = "sigstore::https://accounts.google.com::"

	require.Equal(t, prefix+SigningBuildSigner, SigningBuildSignerFor(ProductionBucket))
	require.Equal(t, prefix+SigningBuildSigner, SigningBuildSignerFor("gs://"+ProductionBucket))
	require.Equal(t, prefix+SigningBuildMockSigner, SigningBuildSignerFor(TestBucket))
	require.Equal(t, prefix+SigningBuildMockSigner, SigningBuildSignerFor(""))
}

// signingBuildFixture is a local copy of a stage directory with the
// provenance of the signing build, like CheckSigningBuildProvenance finds it
// after the download.
type signingBuildFixture struct {
	opts       *ProvenanceCheckerOptions
	versions   *Versions
	releaseDir string
	predicate  *structpb.Struct
	stage      []*intoto.ResourceDescriptor
	final      []*intoto.ResourceDescriptor
	level1     *intoto.Statement

	// finalPredicate is the predicate of the final provenance, predicate
	// when nil.
	finalPredicate *structpb.Struct
}

func newSigningBuildFixture(t *testing.T) *signingBuildFixture {
	t.Helper()

	return newSigningBuildFixtureIn(t, ProductionBucket)
}

func newSigningBuildFixtureIn(t *testing.T, bucket string) *signingBuildFixture {
	t.Helper()

	f := &signingBuildFixture{
		opts: &ProvenanceCheckerOptions{
			StageBucket:    bucket,
			StageDirectory: t.TempDir(),
		},
		versions:   NewReleaseVersions(FixtureVersion, "", "", FixtureVersion, ""),
		releaseDir: filepath.Join(FixtureBuildVersion, FixtureVersion, GCSStagePath, FixtureVersion),
	}

	// The release SBOM of the stage with the files of the release, and the
	// staged files themselves.
	doc := spdx.NewDocument()
	doc.Name = "Kubernetes Release " + FixtureVersion
	doc.Namespace = "https://sbom.k8s.io/" + FixtureVersion + "/release"

	for _, name := range []string{"bin/linux/amd64/kubectl", "kubernetes-server-linux-amd64.tar.gz"} {
		local := filepath.Join(f.opts.StageDirectory, f.releaseDir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(local), 0o755))
		require.NoError(t, os.WriteFile(local, []byte(name), 0o600))

		file := spdx.NewFile()
		require.NoError(t, file.ReadSourceFile(local))
		file.Name = name
		file.FileName = name
		require.NoError(t, doc.AddFile(file))

		digest, err := hash.SHA256ForFile(local)
		require.NoError(t, err)

		f.stage = append(f.stage, &intoto.ResourceDescriptor{
			Name:   object.GcsPrefix + filepath.Join(bucket, StagePath, f.releaseDir, name),
			Digest: map[string]string{"sha256": digest},
		})
		f.final = append(f.final, &intoto.ResourceDescriptor{
			Name:   object.GcsPrefix + filepath.Join(bucket, "release", FixtureVersion, name),
			Digest: map[string]string{"sha256": digest},
		})
	}

	require.NoError(t, doc.Write(filepath.Join(f.opts.StageDirectory, f.releaseDir, "kubernetes-release.spdx")))

	// The predicate the signing build writes for the fixture stage build.
	stage, err := parseStageBuild(FixtureStageBuild(), FixtureStageTrigger, StageServiceAccount)
	require.NoError(t, err)

	f.predicate, err = signingBuildPredicate(FixtureStageBuild(), stage)
	require.NoError(t, err)

	// The verified level 1 provenance of the stage, with the bucket prefix
	// stripped from its subjects like processAttestation does.
	level1, err := structpb.NewStruct(map[string]any{
		"runDetails": map[string]any{"metadata": map[string]any{"invocationId": FixtureBuildID}},
	})
	require.NoError(t, err)

	f.level1 = &intoto.Statement{Predicate: level1}
	for _, subject := range f.stage {
		f.level1.Subject = append(f.level1.Subject, &intoto.ResourceDescriptor{
			Name:   strings.TrimPrefix(subject.GetName(), object.GcsPrefix+bucket+"/"+StagePath),
			Digest: subject.GetDigest(),
		})
	}

	return f
}

// write writes the provenance of the signing build with the current subjects.
func (f *signingBuildFixture) write(t *testing.T) {
	t.Helper()

	finalPredicate := f.finalPredicate
	if finalPredicate == nil {
		finalPredicate = f.predicate
	}

	for file, st := range map[string]struct {
		subjects  []*intoto.ResourceDescriptor
		predicate *structpb.Struct
	}{
		filepath.Join(FixtureBuildVersion, SigningBuildProvenanceFilename):                      {f.stage, f.predicate},
		filepath.Join(FixtureBuildVersion, FixtureVersion, SigningBuildFinalProvenanceFilename): {f.final, finalPredicate},
	} {
		data, err := protojson.Marshal(&intoto.Statement{
			Type:          intoto.StatementTypeUri,
			Subject:       st.subjects,
			PredicateType: "https://slsa.dev/provenance/v1",
			Predicate:     st.predicate,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			filepath.Join(f.opts.StageDirectory, file), signedProvenance(t, data, inTotoPayloadType), 0o600,
		))
	}
}

// remote returns a fake download of the provenance of the signing build of
// the fixture, which serves the files as written, and records where they
// went.
func (f *signingBuildFixture) remote(t *testing.T, downloads map[string]string) func(remote, local string) error {
	t.Helper()

	files := map[string][]byte{}

	for _, file := range []string{
		filepath.Join(FixtureBuildVersion, SigningBuildProvenanceFilename),
		filepath.Join(FixtureBuildVersion, FixtureVersion, SigningBuildFinalProvenanceFilename),
	} {
		data, err := os.ReadFile(filepath.Join(f.opts.StageDirectory, file))
		require.NoError(t, err)

		files[filepath.Join(f.opts.StageDirectory, file)] = data
	}

	return func(remote, local string) error {
		data, ok := files[local]
		if !ok {
			return errors.New("no such file")
		}

		downloads[remote] = local

		return os.WriteFile(local, data, 0o600)
	}
}

// verify verifies the fixture as signed by signer.
func (f *signingBuildFixture) verify(t *testing.T, signer string) (map[string][]byte, error) {
	t.Helper()

	return verifySigningBuildProvenance(f.opts, FixtureBuildVersion, f.versions, f.level1, verifiedBy(t, signer))
}

func TestVerifySigningBuildProvenance(t *testing.T) {
	t.Parallel()

	f := newSigningBuildFixture(t)
	f.write(t)

	finals, err := f.verify(t, SigningBuildSignerFor(ProductionBucket))
	require.NoError(t, err)
	require.Len(t, finals, 1)

	// The final provenance gets published as the signing build wrote it.
	written, err := os.ReadFile(filepath.Join(f.opts.StageDirectory, FixtureBuildVersion, FixtureVersion, SigningBuildFinalProvenanceFilename))
	require.NoError(t, err)
	require.Equal(t, written, finals[FixtureVersion])
}

func TestVerifySigningBuildProvenanceMock(t *testing.T) {
	t.Parallel()

	// The mock bucket takes the mock signer, and not the production one.
	f := newSigningBuildFixtureIn(t, TestBucket)
	f.write(t)

	_, err := f.verify(t, SigningBuildSignerFor(TestBucket))
	require.NoError(t, err)

	_, err = f.verify(t, SigningBuildSignerFor(ProductionBucket))
	require.ErrorContains(t, err, "verified signer does not match")
}

func TestVerifySigningBuildProvenanceCustomRef(t *testing.T) {
	t.Parallel()

	// A custom _K8S_REF keeps its ref, and its commit isn't the one the
	// first step recorded, so it isn't checked against the build version.
	f := newSigningBuildFixture(t)
	definition := f.predicate.GetFields()["buildDefinition"].GetStructValue().GetFields()
	definition["externalParameters"].GetStructValue().GetFields()["steps"].GetListValue().
		GetValues()[0].GetStructValue().GetFields()["id"] = structpb.NewStringValue(StageCommitStepID)
	dep := definition["resolvedDependencies"].GetListValue().GetValues()[0].GetStructValue().GetFields()
	dep["uri"] = structpb.NewStringValue("git+https://github.com/kubernetes/kubernetes@" + strings.Repeat("b", 40))
	dep["digest"].GetStructValue().GetFields()["gitCommit"] = structpb.NewStringValue(strings.Repeat("b", 40))

	f.write(t)

	_, err := f.verify(t, SigningBuildSignerFor(ProductionBucket))
	require.NoError(t, err)
}

func TestVerifySigningBuildProvenanceFails(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*signingBuildFixture)
		signer string
		err    string
	}{
		"mock signer for the production bucket": {
			signer: SigningBuildSignerFor(TestBucket),
			err:    "verified signer does not match",
		},
		"staged file with another digest than level 1": {
			change: func(f *signingBuildFixture) { f.stage[0].Digest = map[string]string{"sha256": strings.Repeat("0", 64)} },
			err:    "the stage provenance",
		},
		"staged file not covered": {
			change: func(f *signingBuildFixture) { f.stage = f.stage[1:] },
			err:    "doesn't cover the staged file",
		},
		"no staged files": {
			change: func(f *signingBuildFixture) { f.stage = nil },
			err:    "has no subjects",
		},
		"no stage build in the level 1 provenance": {
			change: func(f *signingBuildFixture) {
				delete(f.level1.GetPredicate().GetFields(), "runDetails")
			},
			err: "is about stage build",
		},
		"kubernetes commit step at another commit than the build version": {
			change: func(f *signingBuildFixture) {
				definition := f.predicate.GetFields()["buildDefinition"].GetStructValue().GetFields()
				definition["externalParameters"].GetStructValue().GetFields()["steps"].GetListValue().
					GetValues()[0].GetStructValue().GetFields()["id"] = structpb.NewStringValue(StageCommitStepID)
				definition["resolvedDependencies"].GetListValue().
					GetValues()[0].GetStructValue().GetFields()["digest"].GetStructValue().
					GetFields()["gitCommit"] = structpb.NewStringValue(strings.Repeat("b", 40))
			},
			err: "not the commit of",
		},
		"another stage build": {
			change: func(f *signingBuildFixture) {
				f.level1.GetPredicate().GetFields()["runDetails"].GetStructValue().GetFields()["metadata"].GetStructValue().
					GetFields()["invocationId"] = structpb.NewStringValue("11111111-2222-3333-4444-555555555555")
			},
			err: "is about stage build",
		},
		"final provenance of another stage build": {
			change: func(f *signingBuildFixture) {
				build := FixtureStageBuild()
				build.Id = "11111111-2222-3333-4444-555555555555"

				stage, err := parseStageBuild(build, FixtureStageTrigger, StageServiceAccount)
				if err == nil {
					f.finalPredicate, err = signingBuildPredicate(build, stage)
				}

				if err != nil {
					panic(err)
				}
			},
			err: "has another predicate",
		},
		"release file missing from the final provenance": {
			change: func(f *signingBuildFixture) { f.final = f.final[:1] },
			err:    "it has 1 of the 2 files of the release",
		},
		"release file listed twice": {
			change: func(f *signingBuildFixture) { f.final[1] = f.final[0] },
			err:    "is listed twice",
		},
		"release file with another digest": {
			change: func(f *signingBuildFixture) { f.final[0].Digest["sha256"] = strings.Repeat("0", 64) },
			err:    "the release SBOM",
		},
		"release file with an unchecked digest": {
			change: func(f *signingBuildFixture) { f.final[0].Digest["sha512"] = strings.Repeat("0", 128) },
			err:    "doesn't have exactly a SHA-256 digest",
		},
		"file outside of the release": {
			change: func(f *signingBuildFixture) {
				f.final[0].Name = object.GcsPrefix + ProductionBucket + "/release/v1.0.0/" + filepath.Base(f.final[0].GetName())
			},
			err: "is not a file of the release",
		},
		"another builder": {
			change: func(f *signingBuildFixture) {
				f.predicate.GetFields()["runDetails"].GetStructValue().GetFields()["builder"] = structpb.NewStructValue(
					&structpb.Struct{Fields: map[string]*structpb.Value{"id": structpb.NewStringValue("https://example.com/builder")}},
				)
			},
			err: "builder-id-trusted",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newSigningBuildFixture(t)
			if tc.change != nil {
				tc.change(f)
			}

			f.write(t)

			signer := tc.signer
			if signer == "" {
				signer = SigningBuildSignerFor(ProductionBucket)
			}

			_, err := f.verify(t, signer)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestVerifySigningBuildProvenanceStagedFileChanged(t *testing.T) {
	t.Parallel()

	// Staged files the level 1 provenance doesn't list get hashed: one that
	// doesn't match the digest of the signing build fails.
	f := newSigningBuildFixture(t)
	f.level1.Subject = f.level1.GetSubject()[:1]
	f.write(t)

	_, err := f.verify(t, SigningBuildSignerFor(ProductionBucket))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(
		filepath.Join(f.opts.StageDirectory, f.releaseDir, "kubernetes-server-linux-amd64.tar.gz"), []byte("changed"), 0o600,
	))

	_, err = f.verify(t, SigningBuildSignerFor(ProductionBucket))
	require.ErrorContains(t, err, "checking the staged files")
}

func TestResolvedDependenciesDefaultKubernetes(t *testing.T) {
	t.Parallel()

	// Without _K8S_ORG and _K8S_REPO, krel stage checks out
	// kubernetes/kubernetes, which comes first, where the verification takes
	// the source from.
	build := FixtureStageBuild()
	build.SourceProvenance = nil
	delete(build.Substitutions, "_K8S_ORG")
	delete(build.Substitutions, "_K8S_REPO")

	deps := resolvedDependencies(build, "")
	require.Equal(t, "git+https://github.com/kubernetes/kubernetes@HEAD", deps[0].GetUri())
}

// waitTest is a ProvenanceChecker whose remote calls are recorded: the
// provenance of the signing build is complete after completeAfter sleeps,
// never when negative.
type waitTest struct {
	pc            *ProvenanceChecker
	build         *cloudbuild.Build
	buildErr      error
	existsErr     error
	completeAfter int
	sleeps        int
	slept         time.Duration
	remotes       []string
}

func newWaitTest(t *testing.T, level1 *intoto.Statement) *waitTest {
	t.Helper()

	stagePath := "gs://" + ProductionBucket + "/stage/" + FixtureBuildVersion

	wt := &waitTest{
		build:         FixtureStageBuild(),
		completeAfter: -1,
		remotes: []string{
			stagePath + "/" + FixtureVersion + "/" + SigningBuildFinalProvenanceFilename,
			stagePath + "/" + SigningBuildProvenanceFilename,
		},
	}
	wt.pc = NewProvenanceChecker(&ProvenanceCheckerOptions{StageBucket: ProductionBucket})
	wt.pc.stage = level1
	wt.pc.signingBuild = &signingBuildDeps{
		getBuild: func(_ context.Context, project, region, id string) (*cloudbuild.Build, error) {
			require.Equal(t, DefaultKubernetesStagingProject, project)
			require.Equal(t, "us-central1", region)
			require.Equal(t, FixtureBuildID, id)

			return wt.build, wt.buildErr
		},
		exists: func(gcsPath string) (bool, error) {
			require.Contains(t, wt.remotes, gcsPath)

			return wt.completeAfter >= 0 && wt.sleeps >= wt.completeAfter, wt.existsErr
		},
		download: func(string, string) error { return errors.New("not expected") },
		sleep: func(_ context.Context, d time.Duration) error {
			wt.sleeps++
			wt.slept += d

			return nil
		},
	}

	return wt
}

func invocationStatement(t *testing.T, id string) *intoto.Statement {
	t.Helper()

	predicate, err := structpb.NewStruct(map[string]any{
		"runDetails": map[string]any{"metadata": map[string]any{"invocationId": id}},
	})
	require.NoError(t, err)

	return &intoto.Statement{Predicate: predicate}
}

func (wt *waitTest) wait(t *testing.T) bool {
	t.Helper()

	found, err := wt.pc.waitForSigningBuild(t.Context(), wt.pc.signingBuildDeps(), wt.remotes)
	require.NoError(t, err)

	return found
}

func TestWaitForSigningBuild(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change   func(*waitTest)
		complete bool
		slept    time.Duration
		buildID  *string // the invocation ID of the stage provenance, FixtureBuildID when nil
	}{
		"complete": {
			change:   func(wt *waitTest) { wt.completeAfter = 0 },
			complete: true,
		},
		"stage submitted by hand": {
			change: func(wt *waitTest) { wt.build.BuildTriggerId = "" },
		},
		"failed stage": {
			change: func(wt *waitTest) { wt.build.Status = "FAILURE" },
		},
		"stage run as another account": {
			change: func(wt *waitTest) { wt.build.ServiceAccount = "304687256732@cloudbuild.gserviceaccount.com" },
		},
		"mock stage for the production bucket": {
			change: func(wt *waitTest) {
				wt.build.ServiceAccount = "projects/k8s-release/serviceAccounts/" + MockStageServiceAccount
			},
		},
		"mock stage for the mock bucket": {
			change: func(wt *waitTest) {
				wt.build.ServiceAccount = "projects/k8s-release/serviceAccounts/" + MockStageServiceAccount
				wt.pc.options.StageBucket = TestBucket
			},
			slept: signingBuildWait,
		},
		"build without the stage tag": {
			change: func(wt *waitTest) { wt.build.Tags = []string{"nomock"} },
		},
		"stage build unreadable": {
			change: func(wt *waitTest) { wt.buildErr = errors.New("permission denied") },
		},
		"no stage build in the provenance": {
			buildID: new(string),
		},
		"invalid stage build in the provenance": {
			buildID: new("../builds/x"),
		},
		"lookups fail": {
			change: func(wt *waitTest) { wt.existsErr = errors.New("gsutil failed") },
			slept:  signingBuildWait,
		},
		"signing build finishes while waiting": {
			change:   func(wt *waitTest) { wt.completeAfter = 2 },
			complete: true,
			slept:    2 * signingBuildPoll,
		},
		"no signing build in time": {
			slept: signingBuildWait,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			id := FixtureBuildID
			if tc.buildID != nil {
				id = *tc.buildID
			}

			wt := newWaitTest(t, invocationStatement(t, id))
			if tc.change != nil {
				tc.change(wt)
			}

			require.Equal(t, tc.complete, wt.wait(t))
			require.Equal(t, tc.slept, wt.slept)
		})
	}
}

func TestWaitForSigningBuildCanceled(t *testing.T) {
	t.Parallel()

	wt := newWaitTest(t, invocationStatement(t, FixtureBuildID))
	wt.pc.signingBuild.sleep = func(context.Context, time.Duration) error { return context.Canceled }

	_, err := wt.pc.waitForSigningBuild(t.Context(), wt.pc.signingBuildDeps(), wt.remotes)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCheckSigningBuildProvenance(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	t.Setenv("TMPDIR", t.TempDir())

	f := newSigningBuildFixture(t)
	f.write(t)

	wt := newWaitTest(t, f.level1)
	wt.completeAfter = 0
	wt.pc.options = f.opts

	// The downloads replace stale local copies.
	downloads := map[string]string{}
	wt.pc.signingBuild.download = f.remote(t, downloads)

	require.NoError(t, os.WriteFile(
		filepath.Join(f.opts.StageDirectory, FixtureBuildVersion, SigningBuildProvenanceFilename), []byte("stale"), 0o600,
	))

	wt.pc.signingBuild.verify = verifiedBy(t, SigningBuildSignerFor(ProductionBucket))

	require.NoError(t, wt.pc.CheckSigningBuildProvenance(t.Context(), FixtureBuildVersion, f.versions))
	require.Equal(t, map[string]string{
		wt.remotes[0]: filepath.Join(f.opts.StageDirectory, FixtureBuildVersion, FixtureVersion, SigningBuildFinalProvenanceFilename),
		wt.remotes[1]: filepath.Join(f.opts.StageDirectory, FixtureBuildVersion, SigningBuildProvenanceFilename),
	}, downloads)

	// The final provenance is there for PushArtifacts to publish.
	published, err := os.ReadFile(SigningBuildFinalProvenancePath(FixtureVersion))
	require.NoError(t, err)

	written, err := os.ReadFile(filepath.Join(f.opts.StageDirectory, FixtureBuildVersion, FixtureVersion, SigningBuildFinalProvenanceFilename))
	require.NoError(t, err)
	require.Equal(t, written, published)
}

func TestCheckSigningBuildProvenanceInvalid(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	t.Setenv("TMPDIR", t.TempDir())

	f := newSigningBuildFixture(t)
	f.write(t)

	wt := newWaitTest(t, f.level1)
	wt.completeAfter = 0
	wt.pc.options = f.opts
	wt.pc.signingBuild.download = f.remote(t, map[string]string{})
	wt.pc.signingBuild.verify = verifiedBy(t, SigningBuildSignerFor(TestBucket))

	// A provenance that doesn't verify is a SigningBuildProvenanceError,
	// which fails mock releases too, and leaves nothing to publish.
	err := wt.pc.CheckSigningBuildProvenance(t.Context(), FixtureBuildVersion, f.versions)

	var signingBuildErr *SigningBuildProvenanceError
	require.ErrorAs(t, err, &signingBuildErr)
	require.ErrorContains(t, err, "verified signer does not match")
	require.NoFileExists(t, SigningBuildFinalProvenancePath(FixtureVersion))
}

func TestCheckSigningBuildProvenanceIncomplete(t *testing.T) {
	t.Parallel()

	versions := NewReleaseVersions(FixtureVersion, "", "", FixtureVersion, "")

	// After a stage submitted by hand, there is none and no waiting.
	wt := newWaitTest(t, invocationStatement(t, FixtureBuildID))
	wt.build.BuildTriggerId = ""

	require.ErrorIs(t, wt.pc.CheckSigningBuildProvenance(t.Context(), FixtureBuildVersion, versions), ErrNoSigningBuildProvenance)
	require.Zero(t, wt.slept)

	// A signing build that wrote only some of its files is waited for, and
	// counts as none after the wait.
	wt = newWaitTest(t, invocationStatement(t, FixtureBuildID))
	wt.pc.signingBuild.exists = func(gcsPath string) (bool, error) {
		return strings.HasSuffix(gcsPath, "/"+FixtureBuildVersion+"/"+SigningBuildProvenanceFilename), nil
	}

	require.ErrorIs(t, wt.pc.CheckSigningBuildProvenance(t.Context(), FixtureBuildVersion, versions), ErrNoSigningBuildProvenance)
	require.Equal(t, signingBuildWait, wt.slept)
}
