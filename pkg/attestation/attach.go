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
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	intoto "github.com/in-toto/attestation/go/v1"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protojson"

	"sigs.k8s.io/release-sdk/object"
)

// defaultAttachTimeout bounds the registry requests for one image.
const defaultAttachTimeout = 2 * time.Minute

const (
	// bundleMediaTypePrefix starts the media types of sigstore bundle
	// layers, like application/vnd.dev.sigstore.bundle.v0.3+json.
	bundleMediaTypePrefix = "application/vnd.dev.sigstore.bundle"

	// maxBundleSize bounds the existing bundles read to compare their
	// statement. The bundles of the stage provenance are far smaller, so a
	// larger layer isn't one of them.
	maxBundleSize = 4 << 20
)

// AttacherOptions configures where and how bundles get attached.
type AttacherOptions struct {
	// Repository is the repository the images have to be in, or below, for
	// example gcr.io/k8s-staging-kubernetes. A subject that is neither a
	// gs:// object nor such an image fails attaching, so that a statement
	// can't make the attacher write to other repositories.
	Repository string

	// Timeout bounds the registry requests for one image.
	Timeout time.Duration

	// ExactBundle makes only a referrer with the same bundle count as
	// attached already, not any one with the same statement. A statement
	// built from public data can be signed by anyone who can write to the
	// repository, and such a bundle must not stop the real one.
	ExactBundle bool
}

// Attacher attaches signed statements to the container images they are
// about.
type Attacher struct {
	options *AttacherOptions
	impl    attacherImplementation
}

// NewAttacher returns an attacher for the options.
func NewAttacher(opts *AttacherOptions) *Attacher {
	options := *opts
	if options.Timeout == 0 {
		options.Timeout = defaultAttachTimeout
	}

	return &Attacher{options: &options, impl: &defaultAttacherImpl{}}
}

// SetImpl replaces the registry implementation, for testing.
func (a *Attacher) SetImpl(impl attacherImplementation) {
	a.impl = impl
}

//counterfeiter:generate . attacherImplementation
type attacherImplementation interface {
	HasBundle(ctx context.Context, ref name.Digest, predicateType string, payload []byte) (bool, error)
	HasExactBundle(ctx context.Context, ref name.Digest, predicateType string, bundle []byte) (bool, error)
	AttachBundle(ctx context.Context, ref name.Digest, bundle []byte, predicateType string) error
}

// AttachToImages attaches the bundle, the serialized sigstore bundle of the
// signed statement, as an OCI referrer to each container image the statement
// is about, the way cosign attaches attestations in the sigstore bundle
// format. The subjects have to be gs:// objects, which are skipped, or
// images below the repository of the options with a SHA-256 digest. An image
// that already has a bundle with the same statement is left alone, so that
// attaching again adds nothing. It returns the number of bundles attached.
func (a *Attacher) AttachToImages(signed *SignedStatement, bundle []byte) (int, error) {
	if signed == nil || signed.Bundle == nil || signed.Bundle.Bundle == nil {
		return 0, errors.New("no signed bundle to attach")
	}

	if a.options.Repository == "" {
		return 0, errors.New("no repository to attach to")
	}

	envelope := signed.Bundle.GetDsseEnvelope()
	if envelope == nil {
		return 0, fmt.Errorf("the bundle of %s holds no DSSE envelope", signed.Path)
	}

	payload := envelope.GetPayload()

	statement := &intoto.Statement{}
	if err := protojson.Unmarshal(payload, statement); err != nil {
		return 0, fmt.Errorf("parsing the statement of %s: %w", signed.Path, err)
	}

	// All subjects are checked before anything is written.
	refs := []name.Digest{}

	for _, subject := range statement.GetSubject() {
		if strings.HasPrefix(subject.GetName(), object.GcsPrefix) {
			continue
		}

		ref, err := imageReference(subject, a.options.Repository)
		if err != nil {
			return 0, fmt.Errorf("subject of %s: %w", signed.Path, err)
		}

		refs = append(refs, ref)
	}

	attached := 0

	for _, ref := range refs {
		done, err := a.attach(ref, bundle, statement.GetPredicateType(), payload)
		if err != nil {
			return attached, err
		}

		if done {
			attached++
		}
	}

	return attached, nil
}

// attach attaches the bundle to one image, unless it has a bundle with the
// same statement already, and returns whether it did.
func (a *Attacher) attach(ref name.Digest, bundle []byte, predicateType string, payload []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), a.options.Timeout)
	defer cancel()

	var (
		exists bool
		err    error
	)

	if a.options.ExactBundle {
		exists, err = a.impl.HasExactBundle(ctx, ref, predicateType, bundle)
	} else {
		exists, err = a.impl.HasBundle(ctx, ref, predicateType, payload)
	}

	if err != nil {
		return false, fmt.Errorf("looking up the attestations of %s: %w", ref, err)
	}

	if exists {
		logrus.Infof("%s already has this %s attestation", ref, predicateType)

		return false, nil
	}

	logrus.Infof("Attaching the %s attestation to %s", predicateType, ref)

	if err := a.impl.AttachBundle(ctx, ref, bundle, predicateType); err != nil {
		return false, fmt.Errorf("attaching the attestation to %s: %w", ref, err)
	}

	return true, nil
}

// imageReference returns the digest reference of the container image a
// subject names, which has to be in the repository or below it.
func imageReference(subject *intoto.ResourceDescriptor, repository string) (name.Digest, error) {
	digest := subject.GetDigest()[intoto.AlgorithmSHA256.String()]
	if digest == "" {
		return name.Digest{}, fmt.Errorf("%s has no SHA-256 digest", subject.GetName())
	}

	// Strict validation requires an explicit registry, so that names of
	// other subjects, like relative file paths, don't default to Docker Hub.
	ref, err := name.NewDigest(subject.GetName()+"@sha256:"+digest, name.StrictValidation)
	if err != nil {
		return name.Digest{}, fmt.Errorf("%s is not an image: %w", subject.GetName(), err)
	}

	// A name like v1.36.0/kubernetes.tar.gz parses as an image of the
	// registry v1.36.0 too, so the repository decides.
	if repo := ref.Context().Name(); repo != repository && !strings.HasPrefix(repo, repository+"/") {
		return name.Digest{}, fmt.Errorf("%s is not an image below %s", subject.GetName(), repository)
	}

	return ref, nil
}

// defaultAttacherImpl attaches through the registry. The credentials come
// from the Google Cloud credentials of the host only, which cover gcr.io and
// Artifact Registry, and not from the docker configuration or its credential
// helpers.
type defaultAttacherImpl struct{}

// HasBundle returns whether the image has a sigstore bundle referrer of the
// predicate type whose DSSE envelope carries the payload.
func (*defaultAttacherImpl) HasBundle(ctx context.Context, ref name.Digest, predicateType string, payload []byte) (bool, error) {
	return hasReferrer(ctx, ref, predicateType, func(data []byte) bool {
		// Only the statement matters here, so the bundle is parsed without
		// validating the rest of it. A layer that isn't a bundle isn't ours.
		existing := &protobundle.Bundle{}
		if err := protojson.Unmarshal(data, existing); err != nil {
			return false
		}

		envelope := existing.GetDsseEnvelope()

		return envelope != nil && bytes.Equal(envelope.GetPayload(), payload)
	})
}

// HasExactBundle returns whether the image has a sigstore bundle referrer of
// the predicate type which is the bundle, byte for byte.
func (*defaultAttacherImpl) HasExactBundle(
	ctx context.Context, ref name.Digest, predicateType string, bundle []byte,
) (bool, error) {
	return hasReferrer(ctx, ref, predicateType, func(data []byte) bool {
		return bytes.Equal(data, bundle)
	})
}

// hasReferrer returns whether the image has a sigstore bundle referrer of the
// predicate type with a bundle layer that matches.
func hasReferrer(ctx context.Context, ref name.Digest, predicateType string, matches func([]byte) bool) (bool, error) {
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(google.Keychain)}

	index, err := remote.Referrers(ref, opts...)
	if err != nil {
		return false, fmt.Errorf("listing the referrers: %w", err)
	}

	manifest, err := index.IndexManifest()
	if err != nil {
		return false, fmt.Errorf("reading the referrers: %w", err)
	}

	for i := range manifest.Manifests {
		if manifest.Manifests[i].Annotations[ociremote.BundlePredicateType] != predicateType {
			continue
		}

		same, err := referrerMatches(ref.Context().Digest(manifest.Manifests[i].Digest.String()), matches, opts)
		if err != nil {
			return false, err
		}

		if same {
			return true, nil
		}
	}

	return false, nil
}

// referrerMatches returns whether a sigstore bundle layer of the referrer
// matches. Only layers which the manifest of the referrer names as sigstore
// bundles of at most maxBundleSize get read, so that a large layer planted on
// an image can't exhaust the signing step.
func referrerMatches(referrer name.Digest, matches func([]byte) bool, opts []remote.Option) (bool, error) {
	img, err := remote.Image(referrer, opts...)
	if err != nil {
		return false, fmt.Errorf("reading the referrer %s: %w", referrer, err)
	}

	manifest, err := img.Manifest()
	if err != nil {
		return false, fmt.Errorf("reading the manifest of %s: %w", referrer, err)
	}

	for i := range manifest.Layers {
		desc := &manifest.Layers[i]
		if !isBundleLayer(desc) {
			continue
		}

		// A layer that can't be read, like one planted with a blob that
		// doesn't match, can't stop the step: at worst the bundle gets
		// attached once more.
		data, err := readBundleLayer(img, desc.Digest)
		if err != nil {
			logrus.Warnf("Skipping a layer of %s which can't be read: %v", referrer, err)

			continue
		}

		if matches(data) {
			return true, nil
		}
	}

	return false, nil
}

// isBundleLayer returns whether the layer could be a bundle of ours, a
// sigstore bundle of at most maxBundleSize in the registry. A size the
// manifest doesn't state, which the registry client doesn't check the blob
// against, doesn't belong to one. Neither do URLs to fetch the blob from when
// the registry doesn't have it, which cosign never sets, so that a planted
// referrer can't make the step reach out to other hosts.
func isBundleLayer(desc *v1.Descriptor) bool {
	return strings.HasPrefix(string(desc.MediaType), bundleMediaTypePrefix) &&
		desc.Size > 0 && desc.Size <= maxBundleSize && len(desc.URLs) == 0
}

// readBundleLayer reads the layer as stored, since cosign writes bundles
// uncompressed. The registry client checks the blob against the size and
// digest of the manifest, so nothing gets decompressed and no more than
// maxBundleSize gets read. It checks the digest only once it reads the end
// of the blob, so the limited reader allows one byte more than that: a blob
// of exactly maxBundleSize still reaches its end, whether or not the
// transport reports it together with the last bytes.
func readBundleLayer(img v1.Image, digest v1.Hash) ([]byte, error) {
	layer, err := img.LayerByDigest(digest)
	if err != nil {
		return nil, err
	}

	reader, err := layer.Compressed()
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	return io.ReadAll(io.LimitReader(reader, maxBundleSize+1))
}

// AttachBundle attaches the sigstore bundle as an OCI referrer to the image.
func (*defaultAttacherImpl) AttachBundle(ctx context.Context, ref name.Digest, bundle []byte, predicateType string) error {
	return ociremote.WriteAttestationNewBundleFormat(
		ref, bundle, predicateType,
		ociremote.WithRemoteOptions(remote.WithContext(ctx), remote.WithAuthFromKeychain(google.Keychain)),
	)
}
