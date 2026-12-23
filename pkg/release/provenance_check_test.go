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
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	plattestation "github.com/policylabs/attestation"
	sapi "github.com/policylabs/signer/api/v1"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"sigs.k8s.io/bom/pkg/spdx"
	"sigs.k8s.io/release-sdk/object"
	"sigs.k8s.io/release-utils/hash"
)

// signedProvenance wraps the statement in a sigstore bundle like the stage
// run does with krel sign attestation --in-place. The signature is not
// verified, so it doesn't have to be valid.
func signedProvenance(t *testing.T, statement []byte, payloadType string) []byte {
	t.Helper()

	data, err := protojson.Marshal(&protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
			Payload:     statement,
			PayloadType: payloadType,
			Signatures:  []*protodsse.Signature{{Sig: []byte("signature")}},
		}},
	})
	require.NoError(t, err)

	return data
}

// verifiedBy records a verified signature by the identity spec on the
// envelope, instead of verifying it against the sigstore trust roots.
func verifiedBy(t *testing.T, spec string) func(plattestation.Envelope) error {
	t.Helper()

	id, err := sapi.NewIdentityFromSpec(spec)
	require.NoError(t, err)

	return func(envelope plattestation.Envelope) error {
		envelope.GetStatement().GetPredicate().SetVerification(&sapi.Verification{
			Signature: &sapi.SignatureVerification{
				Verified:   true,
				Status:     sapi.VerificationStatus_VERIFIED,
				Identities: []*sapi.Identity{id},
			},
		})

		return nil
	}
}

// stagePredicate returns a SLSA v1 provenance predicate of a stage run of
// the repository.
func stagePredicate(t *testing.T, builder, repo string) *structpb.Struct {
	t.Helper()

	predicate, err := structpb.NewStruct(map[string]any{
		"buildDefinition": map[string]any{
			"buildType":          "https://git.k8s.io/release/docs/krel/buildtypes/v1",
			"externalParameters": map[string]any{},
			"resolvedDependencies": []any{map[string]any{
				"uri":    "git+https://" + repo + "@refs/tags/v1.36.0",
				"digest": map[string]any{"gitCommit": "0123456789abcdef0123456789abcdef01234567"},
			}},
		},
		"runDetails": map[string]any{
			"builder":  map[string]any{"id": builder},
			"metadata": map[string]any{"invocationId": "build-id"},
		},
	})
	require.NoError(t, err)

	return predicate
}

func TestProcessAttestationAndCheckProvenance(t *testing.T) {
	t.Parallel()

	const (
		bucket       = "test-bucket"
		buildVersion = "v1.36.0-alpha.1.10+abcdef0123456"
	)

	// A local copy of the staged artifacts as downloaded from the bucket
	stageDir := t.TempDir()
	artifact := filepath.Join(buildVersion, "gcs-stage", "v1.36.0-alpha.1", "kubernetes.tar.gz")
	require.NoError(t, os.MkdirAll(filepath.Join(stageDir, filepath.Dir(artifact)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stageDir, artifact), []byte("artifact data"), 0o600))

	sha256Sum, err := hash.SHA256ForFile(filepath.Join(stageDir, artifact))
	require.NoError(t, err)
	sha512Sum, err := hash.SHA512ForFile(filepath.Join(stageDir, artifact))
	require.NoError(t, err)

	// The provenance attestation generated during the stage run
	statement := &intoto.Statement{
		Type:          intoto.StatementTypeUri,
		PredicateType: "https://slsa.dev/provenance/v1",
		Subject: []*intoto.ResourceDescriptor{{
			Name:   object.GcsPrefix + filepath.Join(bucket, StagePath, artifact),
			Digest: map[string]string{"sha256": sha256Sum, "sha512": sha512Sum},
		}},
		Predicate: stagePredicate(t, StageProvenanceBuilder, "github.com/kubernetes/kubernetes"),
	}
	data, err := protojson.Marshal(statement)
	require.NoError(t, err)

	data = signedProvenance(t, data, inTotoPayloadType)

	require.NoError(t, os.MkdirAll(filepath.Join(stageDir, buildVersion), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(stageDir, buildVersion, ProvenanceFilename), data, 0o600,
	))

	opts := &ProvenanceCheckerOptions{
		StageBucket:    bucket,
		StageDirectory: stageDir,
	}
	impl := &defaultProvenanceCheckerImpl{verifySignatures: verifiedBy(t, StageProvenanceSigner)}

	// The attestation verifies and the subject paths lose the bucket prefix
	parsed, err := impl.processAttestation(opts, buildVersion)
	require.NoError(t, err)
	require.Len(t, parsed.GetSubject(), 1)
	// The stripped name keeps a leading separator, absorbed by
	// filepath.Join when the local copies are checked
	require.Equal(t, "/"+artifact, parsed.GetSubject()[0].GetName())

	// The artifact hashes verify
	require.NoError(t, impl.checkProvenance(opts, parsed))

	// Tampering with the artifact makes the check fail
	require.NoError(t, os.WriteFile(filepath.Join(stageDir, artifact), []byte("tampered"), 0o600))
	require.Error(t, impl.checkProvenance(opts, parsed))

	// A subject without a supported digest fails
	parsed.Subject[0].Digest = map[string]string{"md5": "abc"}
	require.Error(t, impl.checkProvenance(opts, parsed))

	// A subject without any digest fails
	parsed.Subject[0].Digest = nil
	require.Error(t, impl.checkProvenance(opts, parsed))

	// Malformed digest values fail
	for _, digest := range []string{"not-a-hash", sha256Sum + "ff", "FF" + sha256Sum[2:]} {
		parsed.Subject[0].Digest = map[string]string{"sha256": digest}
		require.Error(t, impl.checkProvenance(opts, parsed), digest)
	}

	// A missing artifact fails
	parsed.Subject[0].Digest = map[string]string{"sha256": sha256Sum}
	parsed.Subject[0].Name = "does-not-exist.tar.gz"
	require.Error(t, impl.checkProvenance(opts, parsed))
}

// TestGenerateFinalAttestation runs on its own: the final attestation is
// written to the temporary directory of the process.
func TestGenerateFinalAttestation(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	const (
		bucket  = "test-bucket"
		version = "v1.36.0"
	)

	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	// A release SBOM with a binary and a tarball, built and written like
	// the stage run does in GenerateVersionArtifactsBOM
	doc := spdx.NewDocument()
	doc.Name = "Kubernetes Release " + version
	doc.Namespace = "https://sbom.k8s.io/" + version + "/release"

	for _, name := range []string{
		filepath.Join("bin", "linux", "amd64", "kubectl"),
		"kubernetes-server-linux-amd64.tar.gz",
	} {
		artifact := filepath.Join(t.TempDir(), filepath.Base(name))
		require.NoError(t, os.WriteFile(artifact, []byte(name), 0o600))

		file := spdx.NewFile()
		require.NoError(t, file.ReadSourceFile(artifact))
		file.Name = name
		file.FileName = name
		require.NoError(t, doc.AddFile(file))
	}

	// An image package has a digest but no download location, which the
	// SBOM writes as NONE
	image := spdx.NewPackage()
	image.Name = "registry.k8s.io/kube-apiserver-amd64:" + version
	image.BuildID(image.Name)
	image.Checksum = map[string]string{"SHA256": strings.Repeat("c", 64)}
	require.NoError(t, doc.AddPackage(image))

	// A binary in the image is a package with its path in the image as file
	// name, which is not a file of the release either
	inImage := spdx.NewPackage()
	inImage.Name = "k8s.io/kubernetes"
	inImage.FileName = "/usr/bin/kubectl"
	inImage.BuildID("usr-bin-kubectl", inImage.Name)
	inImage.Checksum = map[string]string{"SHA256": strings.Repeat("d", 64)}
	image.AddRelationship(&spdx.Relationship{
		FullRender: true,
		Type:       spdx.CONTAINS,
		Peer:       inImage,
	})

	sbom := filepath.Join(t.TempDir(), "kubernetes-release.spdx")
	require.NoError(t, doc.Write(sbom))

	// The verified SLSA v1 provenance of the stage run
	predicate, err := structpb.NewStruct(map[string]any{
		"buildDefinition": map[string]any{"buildType": "https://k8s.io/release/stage"},
	})
	require.NoError(t, err)

	stage := &intoto.Statement{
		Type:          intoto.StatementTypeUri,
		PredicateType: "https://slsa.dev/provenance/v1",
		Subject: []*intoto.ResourceDescriptor{{
			Name:   "gs://test-bucket/stage/kubernetes.tar.gz",
			Digest: map[string]string{"sha256": strings.Repeat("b", 64)},
		}},
		Predicate: predicate,
	}

	impl := &defaultProvenanceCheckerImpl{}
	require.NoError(t, impl.generateFinalAttestation(
		&ProvenanceCheckerOptions{StageBucket: bucket}, sbom, stage, version,
	))

	data, err := os.ReadFile(filepath.Join(tmpDir, "provenance-"+version+".json"))
	require.NoError(t, err)

	final := &intoto.Statement{}
	require.NoError(t, protojson.Unmarshal(data, final))

	require.Equal(t, intoto.StatementTypeUri, final.GetType())
	require.Equal(t, "https://slsa.dev/provenance/v1", final.GetPredicateType())
	require.Equal(t,
		"https://k8s.io/release/stage",
		final.GetPredicate().GetFields()["buildDefinition"].GetStructValue().GetFields()["buildType"].GetStringValue(),
	)

	// The subjects are only the files of the SBOM in the release bucket
	require.Equal(t, []string{
		"gs://" + bucket + "/release/" + version + "/bin/linux/amd64/kubectl",
		"gs://" + bucket + "/release/" + version + "/kubernetes-server-linux-amd64.tar.gz",
	}, subjectNames(final))

	// A file of the release without a checksum fails instead of being
	// dropped from the subjects
	unhashed := spdx.NewFile()
	unhashed.Name = "kubernetes.tar.gz"
	unhashed.FileName = unhashed.Name
	unhashed.BuildID(unhashed.Name)
	require.NoError(t, doc.AddFile(unhashed))
	require.NoError(t, doc.Write(sbom))
	require.ErrorContains(t, impl.generateFinalAttestation(
		&ProvenanceCheckerOptions{StageBucket: bucket}, sbom, stage, version,
	), "no name or checksum")
}

func TestGenerateFinalAttestationUnverified(t *testing.T) {
	t.Parallel()

	pc := NewProvenanceChecker(&ProvenanceCheckerOptions{})
	require.ErrorContains(t, pc.GenerateFinalAttestation("v1.36.0", &Versions{}), "not verified")
}

func subjectNames(s *intoto.Statement) []string {
	names := make([]string, 0, len(s.GetSubject()))
	for _, sub := range s.GetSubject() {
		names = append(names, sub.GetName())
	}

	return names
}

func TestVerifyStageProvenance(t *testing.T) {
	t.Parallel()

	const otherSigner = "sigstore::https://accounts.google.com::someone@example.com"

	statement := func(predicateType string, predicate *structpb.Struct) []byte {
		data, err := protojson.Marshal(&intoto.Statement{
			Type:          intoto.StatementTypeUri,
			PredicateType: predicateType,
			Subject: []*intoto.ResourceDescriptor{{
				Name:   "gs://test-bucket/stage/v1.36.0/src.tar.gz",
				Digest: map[string]string{"sha256": strings.Repeat("a", 64)},
			}},
			Predicate: predicate,
		})
		require.NoError(t, err)

		return data
	}

	// The provenance of stage runs by krel releases before the SLSA v1
	// predicate.
	v02, err := structpb.NewStruct(map[string]any{
		"builder":   map[string]any{"id": StageProvenanceBuilder},
		"buildType": "https://cloudbuild.googleapis.com/CloudBuildYaml@v1",
		"materials": []any{map[string]any{
			"uri":    "git+https://github.com/kubernetes/kubernetes",
			"digest": map[string]any{"sha1": "0123456789abcdef0123456789abcdef01234567"},
		}},
	})
	require.NoError(t, err)

	v1 := statement("https://slsa.dev/provenance/v1",
		stagePredicate(t, StageProvenanceBuilder, "github.com/kubernetes/kubernetes"))

	for _, tc := range []struct {
		name    string
		data    []byte
		verify  func(plattestation.Envelope) error
		signers []string
		err     string
	}{
		{
			name:    "SLSA v1 provenance signed by the stage signer",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
		},
		{
			name:    "mock stage provenance for a mock release",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, MockStageProvenanceSigner),
			signers: StageProvenanceSignersFor(TestBucket),
		},
		{
			name:    "mock stage provenance signed before the mock signer for a mock release",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: StageProvenanceSignersFor(TestBucket),
		},
		{
			name:    "provenance by another signer for a mock release",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, otherSigner),
			signers: StageProvenanceSignersFor(TestBucket),
			err:     "verified signer does not match",
		},
		{
			name:    "mock stage provenance for a nomock release",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, MockStageProvenanceSigner),
			signers: StageProvenanceSignersFor(ProductionBucket),
			err:     "verified signer does not match",
		},
		{
			name:    "SLSA v0.2 provenance signed by the stage signer",
			data:    signedProvenance(t, statement("https://slsa.dev/provenance/v0.2", v02), inTotoPayloadType),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
		},
		{
			name:    "bare statement",
			data:    v1,
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "not a sigstore bundle",
		},
		{
			name:    "another payload type",
			data:    signedProvenance(t, v1, "application/octet-stream"),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "payload is not an intoto attestation",
		},
		{
			name:    "no DSSE envelope",
			data:    []byte(`{"mediaType": "application/vnd.dev.sigstore.bundle.v0.3+json"}`),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "no dsse envelope",
		},
		{
			name:    "malformed bundle",
			data:    []byte(`{"mediaType": "application/vnd.dev.sigstore.bundle.v0.3+json", "dsseEnvelope": 42}`),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "parsing sigstore bundle",
		},
		{
			name:    "signed by another identity",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  verifiedBy(t, otherSigner),
			signers: []string{StageProvenanceSigner},
			err:     "verified signer does not match",
		},
		{
			name:    "signature not verified",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  func(plattestation.Envelope) error { return nil },
			signers: []string{StageProvenanceSigner},
			err:     "not signed or signature did not verify",
		},
		{
			name:    "signature verification error",
			data:    signedProvenance(t, v1, inTotoPayloadType),
			verify:  func(plattestation.Envelope) error { return os.ErrInvalid },
			signers: []string{StageProvenanceSigner},
			err:     "verifying signatures",
		},
		{
			name: "built from another repository",
			data: signedProvenance(t, statement("https://slsa.dev/provenance/v1",
				stagePredicate(t, StageProvenanceBuilder, "github.com/someone/kubernetes")), inTotoPayloadType),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "source-repo-match",
		},
		{
			name: "built by another builder",
			data: signedProvenance(t, statement("https://slsa.dev/provenance/v1",
				stagePredicate(t, "https://example.com/builder", "github.com/kubernetes/kubernetes")), inTotoPayloadType),
			verify:  verifiedBy(t, StageProvenanceSigner),
			signers: []string{StageProvenanceSigner},
			err:     "builder-id-trusted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			impl := &defaultProvenanceCheckerImpl{verifySignatures: tc.verify}

			payload, err := impl.verifyStageProvenance(tc.data, "github.com/kubernetes/kubernetes", tc.signers)
			if tc.err == "" {
				require.NoError(t, err)

				// The payload is the statement of the verified envelope
				envelope := &protobundle.Bundle{}
				require.NoError(t, protojson.Unmarshal(tc.data, envelope))
				require.Equal(t, envelope.GetDsseEnvelope().GetPayload(), payload)
			} else {
				require.ErrorContains(t, err, tc.err)
				require.Nil(t, payload)
			}
		})
	}
}

func TestProcessAttestationSignersOfBucket(t *testing.T) {
	t.Parallel()

	const buildVersion = "v1.36.0-alpha.1.10+abcdef0123456"

	data, err := protojson.Marshal(&intoto.Statement{
		Type:          intoto.StatementTypeUri,
		PredicateType: "https://slsa.dev/provenance/v1",
		Subject: []*intoto.ResourceDescriptor{{
			Name:   object.GcsPrefix + ProductionBucket + "/stage/" + buildVersion + "/src.tar.gz",
			Digest: map[string]string{"sha256": strings.Repeat("a", 64)},
		}},
		Predicate: stagePredicate(t, StageProvenanceBuilder, "github.com/kubernetes/kubernetes"),
	})
	require.NoError(t, err)

	stageDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(stageDir, buildVersion), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(stageDir, buildVersion, ProvenanceFilename), signedProvenance(t, data, inTotoPayloadType), 0o600,
	))

	for _, tc := range []struct {
		bucket, signer string
		err            string
	}{
		{bucket: ProductionBucket, signer: StageProvenanceSigner},
		{bucket: ProductionBucket, signer: MockStageProvenanceSigner, err: "verified signer does not match"},
		{bucket: TestBucket, signer: MockStageProvenanceSigner},
		{bucket: TestBucket, signer: StageProvenanceSigner},
	} {
		impl := &defaultProvenanceCheckerImpl{verifySignatures: verifiedBy(t, tc.signer)}
		opts := &ProvenanceCheckerOptions{StageBucket: tc.bucket, StageDirectory: stageDir}

		_, err := impl.processAttestation(opts, buildVersion)
		if tc.err == "" {
			require.NoError(t, err, "%s signed by %s", tc.bucket, tc.signer)
		} else {
			require.ErrorContains(t, err, tc.err, "%s signed by %s", tc.bucket, tc.signer)
		}
	}
}

func TestStageProvenanceSignersFor(t *testing.T) {
	t.Parallel()

	// Only the production signer for the production bucket, the mock signer
	// and, for mock stages signed before it, the production one elsewhere.
	production := []string{StageProvenanceSigner}
	mock := []string{MockStageProvenanceSigner, StageProvenanceSigner}

	require.Equal(t, production, StageProvenanceSignersFor(ProductionBucket))
	require.Equal(t, production, StageProvenanceSignersFor("gs://"+ProductionBucket))
	require.Equal(t, mock, StageProvenanceSignersFor(TestBucket))
	require.Equal(t, mock, StageProvenanceSignersFor("some-bucket"))
	require.Equal(t, mock, StageProvenanceSignersFor(""))
}

func TestVerifyStageProvenanceUnsigned(t *testing.T) {
	t.Parallel()

	_, err := (&defaultProvenanceCheckerImpl{}).verifyStageProvenance(
		[]byte(`{"_type": "https://in-toto.io/Statement/v1"}`), "github.com/kubernetes/kubernetes", []string{StageProvenanceSigner},
	)
	require.ErrorIs(t, err, ErrStageProvenanceUnsigned)
}

func TestVerifyWithin(t *testing.T) {
	t.Parallel()

	require.ErrorIs(t, verifyWithin(time.Minute, func() error { return os.ErrInvalid }), os.ErrInvalid)

	block := make(chan struct{})
	defer close(block)

	require.ErrorContains(t, verifyWithin(time.Millisecond, func() error {
		<-block

		return nil
	}), "no result after")
}

// TestVerifyStageProvenanceSigned verifies the signed stage provenance of
// v1.37.1 the way official releases do: the collector verifies its signature
// against the Sigstore trusted root, which the signer embeds and uses offline
// while it is fresh, and the SLSA verifier reads that verification.
func TestVerifyStageProvenanceSigned(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("testdata", "stage-provenance-v1.37.1.json"))
	require.NoError(t, err)

	impl := &defaultProvenanceCheckerImpl{}

	payload, err := impl.verifyStageProvenance(data, "github.com/kubernetes/kubernetes", []string{StageProvenanceSigner})
	require.NoError(t, err)

	statement := &intoto.Statement{}
	require.NoError(t, protojson.Unmarshal(payload, statement))
	require.Equal(t, "https://slsa.dev/provenance/v0.2", statement.GetPredicateType())
	require.Len(t, statement.GetSubject(), 451)

	// The provenance is about another source repository.
	_, err = impl.verifyStageProvenance(data, "github.com/someone/kubernetes", []string{StageProvenanceSigner})
	require.ErrorContains(t, err, "source-repo-match")

	// A changed subject digest in the statement, with everything else left
	// as it is, matches neither the transparency log entry nor the signature.
	bundle := &protobundle.Bundle{}
	require.NoError(t, protojson.Unmarshal(data, bundle))

	const digest = "7b6ceb5dd4e84daf0e1727f125e4d79e1cd302213d09f4bd80956a58988e81df" // src.tar.gz

	signed := bundle.GetDsseEnvelope().GetPayload()
	require.Equal(t, 1, bytes.Count(signed, []byte(digest)))
	bundle.GetDsseEnvelope().Payload = bytes.Replace(signed, []byte(digest), []byte(strings.Repeat("0", 64)), 1)

	data, err = protojson.Marshal(bundle)
	require.NoError(t, err)

	_, err = impl.verifyStageProvenance(data, "github.com/kubernetes/kubernetes", []string{StageProvenanceSigner})
	require.ErrorContains(t, err, "statement signature did not verify")
}
