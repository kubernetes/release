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

package attestation

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	sbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"k8s.io/release/pkg/attestation/attestationfakes"
)

const (
	digestA = "0e8a8b6f7c6cf3b0f2f2b6c2d1a4f4b3c2e1d0f9a8b7c6d5e4f3a2b1c0d9e8f7"
	digestB = "1e8a8b6f7c6cf3b0f2f2b6c2d1a4f4b3c2e1d0f9a8b7c6d5e4f3a2b1c0d9e8f7"

	stagingRepository  = "gcr.io/k8s-staging-kubernetes"
	provenanceType     = "https://slsa.dev/provenance/v1"
	bundleV03MediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
)

// imageStatement returns a statement with the subjects of the staged images
// and a release artifact in the bucket, plus the extra subjects.
func imageStatement(extra ...string) string {
	subjects := append([]string{
		`{"name": "gs://bucket/stage/v1.36.0/kubernetes.tar.gz", "digest": {"sha256": "` + digestA + `"}}`,
		`{"name": "gcr.io/k8s-staging-kubernetes/kube-apiserver", "digest": {"sha256": "` + digestA + `"}}`,
		`{"name": "gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64", "digest": {"sha256": "` + digestB + `"}}`,
		`{"name": "gcr.io/k8s-staging-kubernetes/mock/kube-apiserver", "digest": {"sha256": "` + digestB + `"}}`,
	}, extra...)

	return `{
  "_type": "https://in-toto.io/Statement/v1",
  "subject": [` + strings.Join(subjects, ",") + `],
  "predicateType": "` + provenanceType + `",
  "predicate": {"buildDefinition": {"buildType": "https://git.k8s.io/release/docs/krel/buildtypes/v1"}}
}`
}

func signedImageStatement(payload string) *SignedStatement {
	return &SignedStatement{
		Path: "gs://bucket/stage/v1.36.0/image-provenance.json",
		Bundle: &sbundle.Bundle{Bundle: &protobundle.Bundle{
			MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
			Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
				Payload:     []byte(payload),
				PayloadType: "application/vnd.in-toto+json",
			}},
		}},
	}
}

func TestAttachToImagesExactBundle(t *testing.T) {
	t.Parallel()

	mock := &attestationfakes.FakeAttacherImplementation{}
	sut := NewAttacher(&AttacherOptions{Repository: "gcr.io/k8s-staging-kubernetes", ExactBundle: true})
	sut.SetImpl(mock)

	_, err := sut.AttachToImages(signedImageStatement(imageStatement()), []byte("bundle"))
	require.NoError(t, err)
	require.Zero(t, mock.HasBundleCallCount(), "another bundle of the statement doesn't count")
	require.NotZero(t, mock.HasExactBundleCallCount())

	for i := range mock.HasExactBundleCallCount() {
		_, _, _, bundle := mock.HasExactBundleArgsForCall(i)
		require.Equal(t, []byte("bundle"), bundle, "only this bundle counts as attached")
	}
}

func TestAttachToImages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		signed     *SignedStatement
		repository string
		prepare    func(*attestationfakes.FakeAttacherImplementation)
		attached   []string
		err        string
	}{
		{
			name:   "attaches to the image subjects below the repository",
			signed: signedImageStatement(imageStatement()),
			attached: []string{
				"gcr.io/k8s-staging-kubernetes/kube-apiserver@sha256:" + digestA,
				"gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64@sha256:" + digestB,
				"gcr.io/k8s-staging-kubernetes/mock/kube-apiserver@sha256:" + digestB,
			},
		},
		{
			name:   "skips images that have the same statement already",
			signed: signedImageStatement(imageStatement()),
			prepare: func(mock *attestationfakes.FakeAttacherImplementation) {
				mock.HasBundleCalls(func(_ context.Context, ref name.Digest, _ string, _ []byte) (bool, error) {
					return strings.Contains(ref.String(), "-amd64@"), nil
				})
			},
			attached: []string{
				"gcr.io/k8s-staging-kubernetes/kube-apiserver@sha256:" + digestA,
				"gcr.io/k8s-staging-kubernetes/mock/kube-apiserver@sha256:" + digestB,
			},
		},
		{
			name: "a file path that parses as an image of another registry",
			signed: signedImageStatement(imageStatement(
				`{"name": "v1.36.0-alpha.1/kubernetes.tar.gz", "digest": {"sha256": "` + digestA + `"}}`,
			)),
			err: "is not an image below gcr.io/k8s-staging-kubernetes",
		},
		{
			name: "an image of another registry",
			signed: signedImageStatement(imageStatement(
				`{"name": "docker.io/k8sreleng/kube-apiserver", "digest": {"sha256": "` + digestA + `"}}`,
			)),
			err: "is not an image below",
		},
		{
			name: "an image of a repository with the same prefix",
			signed: signedImageStatement(imageStatement(
				`{"name": "gcr.io/k8s-staging-kubernetes-other/kube-apiserver", "digest": {"sha256": "` + digestA + `"}}`,
			)),
			err: "is not an image below",
		},
		{
			name: "a name without a registry",
			signed: signedImageStatement(imageStatement(
				`{"name": "Not A Repository", "digest": {"sha256": "` + digestA + `"}}`,
			)),
			err: "is not an image",
		},
		{
			name: "an image without a SHA-256 digest",
			signed: signedImageStatement(imageStatement(
				`{"name": "gcr.io/k8s-staging-kubernetes/kube-proxy", "digest": {"sha512": "` + digestA + digestA + `"}}`,
			)),
			err: "has no SHA-256 digest",
		},
		{
			name:   "lookup fails",
			signed: signedImageStatement(imageStatement()),
			prepare: func(mock *attestationfakes.FakeAttacherImplementation) {
				mock.HasBundleReturns(false, errTest)
			},
			err: "looking up the attestations",
		},
		{
			name:   "attaching fails",
			signed: signedImageStatement(imageStatement()),
			prepare: func(mock *attestationfakes.FakeAttacherImplementation) {
				mock.AttachBundleReturns(errTest)
			},
			err: "attaching the attestation",
		},
		{
			name:       "no repository",
			signed:     signedImageStatement(imageStatement()),
			repository: "-",
			err:        "no repository",
		},
		{
			name:   "no envelope",
			signed: &SignedStatement{Bundle: &sbundle.Bundle{Bundle: &protobundle.Bundle{}}},
			err:    "no DSSE envelope",
		},
		{
			name:   "no bundle",
			signed: &SignedStatement{},
			err:    "no signed bundle",
		},
		{
			name:   "malformed statement",
			signed: signedImageStatement("{"),
			err:    "parsing the statement",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mock := &attestationfakes.FakeAttacherImplementation{}
			if tc.prepare != nil {
				tc.prepare(mock)
			}

			repository := stagingRepository
			if tc.repository == "-" {
				repository = ""
			}

			sut := NewAttacher(&AttacherOptions{Repository: repository})
			sut.SetImpl(mock)

			attached, err := sut.AttachToImages(tc.signed, []byte("bundle"))
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)

				if !strings.Contains(tc.name, "fails") {
					require.Zero(t, mock.HasBundleCallCount(), "nothing is looked up before all subjects are valid")
					require.Zero(t, mock.AttachBundleCallCount(), "nothing is written before all subjects are valid")
				}

				return
			}

			require.NoError(t, err)
			require.Equal(t, len(tc.attached), attached)
			require.Equal(t, len(tc.attached), mock.AttachBundleCallCount())
			require.Zero(t, mock.HasExactBundleCallCount(), "any bundle with the statement counts by default")

			for i := range mock.HasBundleCallCount() {
				_, _, predicateType, payload := mock.HasBundleArgsForCall(i)
				require.Equal(t, provenanceType, predicateType)
				require.Equal(t, tc.signed.Bundle.GetDsseEnvelope().GetPayload(), payload, "the statement decides")
			}

			for i, ref := range tc.attached {
				_, gotRef, bundle, predicateType := mock.AttachBundleArgsForCall(i)
				require.Equal(t, ref, gotRef.String())
				require.Equal(t, []byte("bundle"), bundle)
				require.Equal(t, provenanceType, predicateType)
			}
		})
	}
}

// testBundle returns a serialized sigstore bundle of the statement.
func testBundle(t *testing.T, statement string) []byte {
	t.Helper()

	data, err := protojson.Marshal(signedImageStatement(statement).Bundle.Bundle)
	require.NoError(t, err)

	return data
}

func TestAttachBundleToRegistry(t *testing.T) {
	t.Parallel()

	for _, referrersAPI := range []bool{true, false} {
		t.Run(fmt.Sprintf("referrers API %t", referrersAPI), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(registry.New(registry.WithReferrersSupport(referrersAPI)))
			t.Cleanup(server.Close)

			img, err := random.Image(1024, 1)
			require.NoError(t, err)

			repo := strings.TrimPrefix(server.URL, "http://") + "/kube-apiserver"
			tag, err := name.NewTag(repo + ":v1.36.0")
			require.NoError(t, err)
			require.NoError(t, remote.Write(tag, img))

			digest, err := img.Digest()
			require.NoError(t, err)

			ref, err := name.NewDigest(repo + "@" + digest.String())
			require.NoError(t, err)

			ctx := t.Context()
			impl := &defaultAttacherImpl{}
			ours := imageStatement()
			other := imageStatement(`{"name": "gcr.io/k8s-staging-kubernetes/pause", "digest": {"sha256": "` + digestA + `"}}`)

			exists, err := impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)

			// A referrer with the predicate type annotation, but another
			// statement, like one planted before the sign step, doesn't
			// count.
			require.NoError(t, impl.AttachBundle(ctx, ref, testBundle(t, other), provenanceType))

			exists, err = impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)

			// Neither do our statement in a layer of another media type, nor
			// in a bundle layer larger than the bundles of a stage, which
			// isn't read at all, nor in a compressed bundle layer, which
			// isn't decompressed.
			annotations := map[string]string{ociremote.BundlePredicateType: provenanceType}
			require.NoError(t, ociremote.WriteReferrer(ref, "application/json",
				[]v1.Layer{static.NewLayer(testBundle(t, ours), "application/json")}, annotations))

			var compressed bytes.Buffer

			zw := gzip.NewWriter(&compressed)
			_, err = zw.Write(testBundle(t, ours))
			require.NoError(t, err)
			require.NoError(t, zw.Close())
			require.NoError(t, impl.AttachBundle(ctx, ref, compressed.Bytes(), provenanceType))

			large := append(testBundle(t, ours), bytes.Repeat([]byte(" "), maxBundleSize)...)
			require.NoError(t, impl.AttachBundle(ctx, ref, large, provenanceType))

			exists, err = impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)

			// Bundle layers of an unknown size or with a blob that can't be
			// read are skipped instead of failing the lookup.
			missing, _, err := v1.SHA256(strings.NewReader("missing"))
			require.NoError(t, err)
			putReferrer(t, ref, []v1.Descriptor{
				{MediaType: bundleV03MediaType, Size: -1, Digest: missing},
				{MediaType: bundleV03MediaType, Size: 7, Digest: missing},
			})

			exists, err = impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)

			require.NoError(t, impl.AttachBundle(ctx, ref, testBundle(t, ours), provenanceType))

			exists, err = impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.True(t, exists)

			exists, err = impl.HasBundle(ctx, ref, "https://spdx.dev/Document", []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)

			// With the exact bundle, another bundle of the same statement,
			// like one signed by someone else, doesn't count.
			ourBundle := append(testBundle(t, ours), ' ')

			exists, err = impl.HasExactBundle(ctx, ref, provenanceType, ourBundle)
			require.NoError(t, err)
			require.False(t, exists)

			require.NoError(t, impl.AttachBundle(ctx, ref, ourBundle, provenanceType))

			exists, err = impl.HasExactBundle(ctx, ref, provenanceType, ourBundle)
			require.NoError(t, err)
			require.True(t, exists)
		})
	}
}

// TestHasBundleChecksBlobs checks that the bundle layers of a referrer are
// read only with a matching digest, against a registry which serves another
// blob of the same size for one digest. The registry client checks the
// digest once it reads the end of the blob. A response with a
// Content-Length reports the end together with the last bytes, a chunked one
// only on the next read, which the limited reader has to allow for.
func TestHasBundleChecksBlobs(t *testing.T) {
	t.Parallel()

	for _, chunked := range []bool{true, false} {
		t.Run(fmt.Sprintf("chunked %t", chunked), func(t *testing.T) {
			t.Parallel()

			var tampered struct {
				sync.Mutex

				digest string
				data   []byte
			}

			// putReferrer only shows up through the referrers API.
			handler := registry.New(registry.WithReferrersSupport(true))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tampered.Lock()
				digest, data := tampered.digest, tampered.data
				tampered.Unlock()

				if digest != "" && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+digest) {
					if !chunked {
						w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					}

					_, _ = w.Write(data)

					// The closing chunk follows the data separately.
					if flusher, ok := w.(http.Flusher); ok && chunked {
						flusher.Flush()
					}

					return
				}

				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)

			img, err := random.Image(1024, 1)
			require.NoError(t, err)

			repo := strings.TrimPrefix(server.URL, "http://") + "/kube-apiserver"
			tag, err := name.NewTag(repo + ":v1.36.0")
			require.NoError(t, err)
			require.NoError(t, remote.Write(tag, img))

			digest, err := img.Digest()
			require.NoError(t, err)

			ref, err := name.NewDigest(repo + "@" + digest.String())
			require.NoError(t, err)

			ctx := t.Context()
			impl := &defaultAttacherImpl{}
			ours := imageStatement()
			other := imageStatement(`{"name": "gcr.io/k8s-staging-kubernetes/pause", "digest": {"sha256": "` + digestA + `"}}`)

			// A bundle of another statement of exactly maxBundleSize, whose
			// blob the registry swaps for a bundle of our statement of the
			// same size, doesn't count, since its digest doesn't match.
			padded := func(statement string) []byte {
				data := testBundle(t, statement)

				return append(data, bytes.Repeat([]byte(" "), maxBundleSize-len(data))...)
			}

			stored := padded(other)
			storedDigest, _, err := v1.SHA256(bytes.NewReader(stored))
			require.NoError(t, err)
			require.NoError(t, impl.AttachBundle(ctx, ref, stored, provenanceType))

			tampered.Lock()
			tampered.digest, tampered.data = storedDigest.String(), padded(ours)
			tampered.Unlock()

			exists, err := impl.HasBundle(ctx, ref, provenanceType, []byte(ours))
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}

func TestIsBundleLayer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		desc v1.Descriptor
		want bool
	}{
		{"bundle", v1.Descriptor{MediaType: bundleV03MediaType, Size: 1024}, true},
		{"bundle of the largest size", v1.Descriptor{MediaType: bundleV03MediaType, Size: maxBundleSize}, true},
		{"other media type", v1.Descriptor{MediaType: "application/json", Size: 1024}, false},
		{"too large", v1.Descriptor{MediaType: bundleV03MediaType, Size: maxBundleSize + 1}, false},
		{"unknown size", v1.Descriptor{MediaType: bundleV03MediaType, Size: -1}, false},
		{"empty", v1.Descriptor{MediaType: bundleV03MediaType}, false},
		{"foreign URLs", v1.Descriptor{
			MediaType: bundleV03MediaType, Size: 1024, URLs: []string{"https://example.com/bundle"},
		}, false},
		{"foreign URLs and unknown size", v1.Descriptor{
			MediaType: bundleV03MediaType, Size: -1, URLs: []string{"https://example.com/bundle"},
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, isBundleLayer(&tc.desc))
		})
	}
}

// putReferrer writes a referrer manifest of the image with the layers and the
// predicate type annotation, without pushing any blobs, like a manifest
// planted to point at blobs which don't match it.
func putReferrer(t *testing.T, subject name.Digest, layers []v1.Descriptor) {
	t.Helper()

	img, err := remote.Get(subject)
	require.NoError(t, err)

	empty, size, err := v1.SHA256(strings.NewReader("{}"))
	require.NoError(t, err)

	raw, err := json.Marshal(&v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Config:        v1.Descriptor{MediaType: types.MediaType("application/vnd.oci.empty.v1+json"), Size: size, Digest: empty},
		Layers:        layers,
		Subject:       &img.Descriptor,
		Annotations:   map[string]string{ociremote.BundlePredicateType: provenanceType},
	})
	require.NoError(t, err)

	digest, _, err := v1.SHA256(bytes.NewReader(raw))
	require.NoError(t, err)

	require.NoError(t, remote.Put(subject.Context().Digest(digest.String()), &rawManifest{raw: raw}))
}

type rawManifest struct{ raw []byte }

func (m *rawManifest) RawManifest() ([]byte, error) { return m.raw, nil }
