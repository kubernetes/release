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

package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"

	"k8s.io/apimachinery/pkg/util/wait"

	"sigs.k8s.io/release-sdk/sign"
	"sigs.k8s.io/release-utils/command"

	"k8s.io/release/pkg/consts"
)

// Images is a wrapper around container image related functionality.
type Images struct {
	imageImpl

	signer *sign.Signer

	signingEnabled bool
}

// NewImages creates a new Images instance.
func NewImages() *Images {
	return &Images{
		imageImpl:      &defaultImageImpl{},
		signer:         sign.New(imageSignerOptions(os.Getenv("GOOGLE_SERVICE_ACCOUNT_NAME"))),
		signingEnabled: true,
	}
}

// imageSignerOptions returns the options of the image signer, which checks
// each signature right after signing. With the service account the images
// get signed as, from GOOGLE_SERVICE_ACCOUNT_NAME, it expects exactly that
// one, so that the mock staging signer works too, which the default
// identities don't include.
func imageSignerOptions(serviceAccount string) *sign.Options {
	opts := sign.Default()
	if serviceAccount != "" {
		opts.CertIdentity = serviceAccount
		opts.CertIdentityRegexp = ""
	}

	return opts
}

// SetImpl can be used to set the internal image implementation.
func (i *Images) SetImpl(impl imageImpl) {
	i.imageImpl = impl
}

// SetSigningEnabled can be used to enable or disable the signing of published
// container images and manifest lists.
func (i *Images) SetSigningEnabled(enabled bool) {
	i.signingEnabled = enabled
}

// imageImpl is a client for working with container images.
//
//counterfeiter:generate . imageImpl
type imageImpl interface {
	Execute(cmd string, args ...string) error
	ExecuteOutput(cmd string, args ...string) (string, error)
	RepoTagFromTarball(path string) (string, error)
	SignImage(*sign.Signer, string) error
	VerifyImage(*sign.Signer, string) error
	RemoteManifest(reference string) ([]byte, error)
	TarballConfigDigest(path string) (string, error)
}

type defaultImageImpl struct{}

func (*defaultImageImpl) Execute(cmd string, args ...string) error {
	return command.New(cmd, args...).RunSilentSuccess()
}

func (*defaultImageImpl) ExecuteOutput(cmd string, args ...string) (string, error) {
	res, err := command.New(cmd, args...).RunSilentSuccessOutput()
	if err != nil {
		return "", err
	}

	return res.OutputTrimNL(), nil
}

func (*defaultImageImpl) RepoTagFromTarball(path string) (string, error) {
	tagOutput, err := command.
		New("tar", "xf", path, "manifest.json", "-O").
		Pipe("jq", "-r", ".[0].RepoTags[0]").
		RunSilentSuccessOutput()
	if err != nil {
		return "", err
	}

	return tagOutput.OutputTrimNL(), nil
}

func (*defaultImageImpl) SignImage(signer *sign.Signer, reference string) error {
	_, err := signer.SignImage(reference)

	return err
}

func (*defaultImageImpl) VerifyImage(_ *sign.Signer, _ string) error {
	// TODO: bypassing this for now due to the fail in the promotion process
	// that sign the images. We will release the Feb/2023 patch releases without full
	// signatures but we will sign those in a near future in a deatached process
	// revert this change when the patches are out
	// _, err := signer.VerifyImage(reference)
	// return err
	return nil
}

// remoteManifestTimeout bounds each attempt to read a manifest.
const remoteManifestTimeout = time.Minute

// RemoteManifest reads the manifest of the image, retrying for a while, since
// it runs after hours of building, when a short registry failure would fail
// the whole stage run. A client error other than too many requests isn't
// retried, and every attempt has a time limit. The credentials are the
// Google Cloud credentials of the host, like the ones that attach the
// provenance to the images.
func (*defaultImageImpl) RemoteManifest(reference string) ([]byte, error) {
	var (
		manifest []byte
		lastErr  error
	)

	if err := wait.ExponentialBackoff(wait.Backoff{
		Duration: time.Second,
		Factor:   2,
		Steps:    5,
	}, func() (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), remoteManifestTimeout)
		defer cancel()

		manifest, lastErr = crane.Manifest(reference, crane.WithContext(ctx), crane.WithAuthFromKeychain(google.Keychain))
		if lastErr == nil {
			return true, nil
		}

		var terr *transport.Error
		if errors.As(lastErr, &terr) && terr.StatusCode >= http.StatusBadRequest &&
			terr.StatusCode < http.StatusInternalServerError && terr.StatusCode != http.StatusTooManyRequests {
			return false, lastErr
		}

		logrus.Warnf("Reading manifest of %s, retrying: %v", reference, lastErr)

		return false, nil
	}); err != nil {
		// The backoff only reports that it ran out of steps.
		if lastErr != nil {
			err = lastErr
		}

		return nil, fmt.Errorf("reading manifest of %s: %w", reference, err)
	}

	return manifest, nil
}

// TarballConfigDigest returns the digest of the config of the image in the
// tarball, which docker push keeps as it is.
func (*defaultImageImpl) TarballConfigDigest(path string) (string, error) {
	img, err := tarball.ImageFromPath(path, nil)
	if err != nil {
		return "", fmt.Errorf("reading image tarball %s: %w", path, err)
	}

	digest, err := img.ConfigName()
	if err != nil {
		return "", fmt.Errorf("reading config digest of %s: %w", path, err)
	}

	return digest.String(), nil
}

var tagRegex = regexp.MustCompile(`^.+/(.+):.+$`)

// publishWorkers is the number of concurrent workers for pushing and
// signing arch-specific container images.
const publishWorkers = 5

// tarballItem holds metadata collected for a single arch-specific image
// tarball, used to decouple the collection phase from the push/sign phase.
type tarballItem struct {
	path           string
	origTag        string
	newTagWithArch string
}

// PublishImages releases container images to the provided target registry.
func (i *Images) Publish(registry, version, buildPath string) error {
	version = i.normalizeVersion(version)

	releaseImagesPath := filepath.Join(buildPath, ImagesPath)
	logrus.Infof(
		"Pushing container images from %s to registry %s",
		releaseImagesPath, registry,
	)

	// Phase 1: Collect all tarball metadata and build the manifest map.
	var items []tarballItem

	manifestImages, err := i.GetManifestImages(
		registry, version, buildPath,
		func(path, origTag, newTagWithArch string) error {
			items = append(items, tarballItem{
				path:           path,
				origTag:        origTag,
				newTagWithArch: newTagWithArch,
			})

			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("get manifest images: %w", err)
	}

	// Phase 2: Push and sign all arch-specific images in parallel.
	logrus.Infof(
		"Pushing %d arch-specific images with %d workers",
		len(items), publishWorkers,
	)

	g := new(errgroup.Group)
	g.SetLimit(publishWorkers)

	for _, item := range items {
		g.Go(func() error {
			return i.pushAndSignImage(item)
		})
	}

	if err := g.Wait(); err != nil {
		return fmt.Errorf("push arch-specific images: %w", err)
	}

	// Phase 3: Create, push, and sign manifest lists in parallel.
	if err := os.Setenv("DOCKER_CLI_EXPERIMENTAL", "enabled"); err != nil {
		return fmt.Errorf("enable docker experimental CLI: %w", err)
	}

	logrus.Infof(
		"Processing %d manifest lists with %d workers",
		len(manifestImages), publishWorkers,
	)

	mg := new(errgroup.Group)
	mg.SetLimit(publishWorkers)

	for image, arches := range manifestImages {
		mg.Go(func() error {
			return i.createPushSignManifest(image, arches, version)
		})
	}

	if err := mg.Wait(); err != nil {
		return fmt.Errorf("process manifest lists: %w", err)
	}

	return nil
}

// Validates that image manifests have been pushed to a specified remote
// registry.
func (i *Images) Validate(registry, version, buildPath string) error {
	logrus.Infof("Validating image manifests in %s", registry)

	version = i.normalizeVersion(version)

	manifestImages, err := i.GetManifestImages(
		registry, version, buildPath,
		func(_, _, image string) error {
			logrus.Infof("Verifying that image is signed: %s", image)

			if err := i.VerifyImage(i.signer, image); err != nil {
				return fmt.Errorf("verify signed image: %w", err)
			}

			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("get manifest images: %w", err)
	}

	logrus.Infof("Got manifest images %+v", manifestImages)

	for image, arches := range manifestImages {
		imageVersion := fmt.Sprintf("%s:%s", image, version)

		manifestBytes, err := i.RemoteManifest(imageVersion)
		if err != nil {
			return fmt.Errorf("get remote manifest from %s: %w", imageVersion, err)
		}

		logrus.Info("Verifying that image manifest list is signed")

		if err := i.VerifyImage(i.signer, imageVersion); err != nil {
			return fmt.Errorf("verify signed manifest list: %w", err)
		}

		index, err := v1.ParseIndexManifest(bytes.NewReader(manifestBytes))
		if err != nil {
			return fmt.Errorf("parse manifest list %s: %w", imageVersion, err)
		}

		for _, arch := range arches {
			logrus.Infof(
				"Checking image digest for %s on %s architecture", image, arch,
			)

			digest, err := platformDigest(index, arch)
			if err != nil {
				return fmt.Errorf("could not find the image digest for %s: %w", imageVersion, err)
			}

			logrus.Infof("Digest for %s on %s: %s", imageVersion, arch, digest)
		}
	}

	return nil
}

// Exists verifies that a set of image manifests exists on a specified remote
// registry. This is a simpler check than Validate, which doesn't presuppose the
// existence of a local build directory. Used in CI builds to quickly validate
// if a build is actually required.
func (i *Images) Exists(registry, version string, fast bool) (bool, error) {
	if registry == "" {
		logrus.Info("no image registry was supplied, assuming no images are being pushed")

		return true, nil
	}

	logrus.Infof("Validating image manifests in %s", registry)

	version = i.normalizeVersion(version)

	manifestImages := ManifestImages

	arches := consts.SupportedArchitectures
	if fast {
		arches = consts.FastArchitectures
	}

	for _, image := range manifestImages {
		imageVersion := fmt.Sprintf("%s/%s:%s", registry, image, version)

		manifestBytes, err := crane.Manifest(imageVersion)
		if err != nil {
			return false, fmt.Errorf("get remote manifest from %s: %w", imageVersion, err)
		}

		manifest := string(manifestBytes)

		manifestFile, err := os.CreateTemp("", "manifest-")
		if err != nil {
			return false, fmt.Errorf("create temp file for manifest: %w", err)
		}

		if _, err := manifestFile.WriteString(manifest); err != nil {
			return false, fmt.Errorf("write manifest to %s: %w", manifestFile.Name(), err)
		}

		for _, arch := range arches {
			logrus.Infof(
				"Checking image digest for %s on %s architecture", image, arch,
			)

			digest, err := i.ExecuteOutput(
				"jq", "--arg", "a", arch, "-r",
				".manifests[] | select(.platform.architecture == $a) | .digest",
				manifestFile.Name(),
			)
			if err != nil {
				return false, fmt.Errorf("get digest from manifest file %s for arch %s: %w", manifestFile.Name(), arch, err)
			}

			if digest == "" {
				return false, fmt.Errorf(
					"could not find the image digest for %s on %s",
					imageVersion, arch,
				)
			}

			logrus.Infof("Digest for %s on %s: %s", imageVersion, arch, digest)
		}

		if err := os.RemoveAll(manifestFile.Name()); err != nil { //nolint:gosec // G703 - temp file path is safe
			return false, fmt.Errorf("remove manifest file: %w", err)
		}
	}

	return true, nil
}

// GetManifestImages can be used to retrieve the map of built images and
// architectures.
func (i *Images) GetManifestImages(
	registry, version, buildPath string,
	forTarballFn func(path, origTag, newTagWithArch string) error,
) (map[string][]string, error) {
	manifestImages := make(map[string][]string)

	releaseImagesPath := filepath.Join(buildPath, ImagesPath)
	logrus.Infof("Getting manifest images in %s", releaseImagesPath)

	archPaths, err := os.ReadDir(releaseImagesPath)
	if err != nil {
		return nil, fmt.Errorf("read images path %s: %w", releaseImagesPath, err)
	}

	for _, archPath := range archPaths {
		arch := archPath.Name()
		if !archPath.IsDir() {
			logrus.Infof("Skipping %s because it's not a directory", arch)

			continue
		}

		if err := filepath.Walk(
			filepath.Join(releaseImagesPath, arch),
			func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}

				if info.IsDir() {
					return nil
				}

				fileName := info.Name()
				if !strings.HasSuffix(fileName, ".tar") {
					logrus.Infof("Skipping non-tarball %s", fileName)

					return nil
				}

				origTag, err := i.RepoTagFromTarball(path)
				if err != nil {
					return fmt.Errorf("getting repo tags for tarball: %w", err)
				}

				tagMatches := tagRegex.FindStringSubmatch(origTag)
				if len(tagMatches) != 2 {
					return fmt.Errorf(
						"malformed tag %s in %s", origTag, path,
					)
				}

				binary := tagMatches[1]
				newTag := filepath.Join(
					registry,
					strings.TrimSuffix(binary, "-"+arch),
				)
				newTagWithArch := fmt.Sprintf("%s-%s:%s", newTag, arch, version)
				manifestImages[newTag] = append(manifestImages[newTag], arch)

				if forTarballFn != nil {
					if err := forTarballFn(
						path, origTag, newTagWithArch,
					); err != nil {
						return fmt.Errorf("executing tarball callback: %w", err)
					}
				}

				return nil
			},
		); err != nil {
			return nil, fmt.Errorf("traversing path: %w", err)
		}
	}

	return manifestImages, nil
}

// Subjects returns the pushed container images of a version as provenance
// subjects, named by their repository: each manifest list, and each
// arch-specific image both in its own repository and in the repository of
// its manifest list, where clients pulling the manifest list resolve it.
func (i *Images) Subjects(registry, version, buildPath string) ([]*intoto.ResourceDescriptor, error) {
	version = i.normalizeVersion(version)

	// The tarballs of the arch-specific images by their tag, to tie the
	// pushed images to this build.
	tarballs := map[string]string{}

	manifestImages, err := i.GetManifestImages(registry, version, buildPath,
		func(path, _, newTagWithArch string) error {
			tarballs[newTagWithArch] = path

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("get manifest images: %w", err)
	}

	subjects := []*intoto.ResourceDescriptor{}

	for _, image := range slices.Sorted(maps.Keys(manifestImages)) {
		imageVersion := fmt.Sprintf("%s:%s", image, version)

		manifestBytes, err := i.RemoteManifest(imageVersion)
		if err != nil {
			return nil, fmt.Errorf("get remote manifest list %s: %w", imageVersion, err)
		}

		index, err := v1.ParseIndexManifest(bytes.NewReader(manifestBytes))
		if err != nil {
			return nil, fmt.Errorf("parse manifest list %s: %w", imageVersion, err)
		}

		subjects = append(subjects, imageSubject(image, sha256Hex(manifestBytes)))

		for _, arch := range slices.Sorted(slices.Values(manifestImages[image])) {
			platform, err := platformDigest(index, arch)
			if err != nil {
				return nil, fmt.Errorf("manifest list %s: %w", imageVersion, err)
			}

			archDigest := platform.Hex

			// The manifest list references the arch-specific image pushed
			// before, by digest.
			archImage := fmt.Sprintf("%s-%s", image, arch)
			archVersion := fmt.Sprintf("%s:%s", archImage, version)

			archBytes, err := i.RemoteManifest(archVersion)
			if err != nil {
				return nil, fmt.Errorf("get remote manifest %s: %w", archVersion, err)
			}

			if digest := sha256Hex(archBytes); digest != archDigest {
				return nil, fmt.Errorf(
					"manifest list %s references sha256:%s for %s, but %s is sha256:%s",
					imageVersion, archDigest, arch, archVersion, digest,
				)
			}

			// The tags can move, so the image in the registry has to be the
			// one this build produced: docker push keeps its config.
			if err := i.checkBuiltImage(archVersion, archBytes, tarballs[archVersion]); err != nil {
				return nil, err
			}

			subjects = append(subjects,
				imageSubject(archImage, archDigest),
				imageSubject(image, archDigest),
			)
		}
	}

	return subjects, nil
}

// checkBuiltImage checks that the pushed image with the manifest has the
// config of the image in the tarball of this build.
func (i *Images) checkBuiltImage(reference string, manifestBytes []byte, tarballPath string) error {
	if tarballPath == "" {
		return fmt.Errorf("no image tarball of this build for %s", reference)
	}

	manifest, err := v1.ParseManifest(bytes.NewReader(manifestBytes))
	if err != nil {
		return fmt.Errorf("parse manifest %s: %w", reference, err)
	}

	built, err := i.TarballConfigDigest(tarballPath)
	if err != nil {
		return fmt.Errorf("get config digest of %s: %w", tarballPath, err)
	}

	if pushed := manifest.Config.Digest.String(); pushed != built {
		return fmt.Errorf(
			"%s has the config %s, but the image built in %s has %s", reference, pushed, tarballPath, built,
		)
	}

	return nil
}

// platformDigest returns the digest of the linux image of the architecture
// in the manifest list, which has to list exactly one.
func platformDigest(index *v1.IndexManifest, arch string) (v1.Hash, error) {
	var found []v1.Hash

	for m := range index.Manifests {
		desc := &index.Manifests[m]
		if desc.Platform != nil && desc.Platform.OS == "linux" && desc.Platform.Architecture == arch {
			found = append(found, desc.Digest)
		}
	}

	switch len(found) {
	case 0:
		return v1.Hash{}, fmt.Errorf("no linux/%s image", arch)
	case 1:
		return found[0], nil
	default:
		return v1.Hash{}, fmt.Errorf("%d linux/%s images", len(found), arch)
	}
}

// imageSubject returns the provenance subject of an image digest in a
// repository.
func imageSubject(repository, digest string) *intoto.ResourceDescriptor {
	return &intoto.ResourceDescriptor{
		Name:   repository,
		Digest: map[string]string{intoto.AlgorithmSHA256.String(): digest},
	}
}

// sha256Hex returns the hex encoded SHA-256 digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// pushAndSignImage loads, tags, pushes, signs, and removes a single
// arch-specific container image.
func (i *Images) pushAndSignImage(item tarballItem) error {
	if err := i.Execute(
		"docker", "load", "-qi", item.path,
	); err != nil {
		return fmt.Errorf("load container image: %w", err)
	}

	if err := i.Execute(
		"docker", "tag", item.origTag, item.newTagWithArch,
	); err != nil {
		return fmt.Errorf("tag container image: %w", err)
	}

	logrus.Infof("Pushing %s", item.newTagWithArch)

	if err := i.Execute(
		"docker", "push", item.newTagWithArch,
	); err != nil {
		return fmt.Errorf("push container image: %w", err)
	}

	if i.signingEnabled {
		if err := i.SignImage(i.signer, item.newTagWithArch); err != nil {
			return fmt.Errorf("sign container image: %w", err)
		}
	} else {
		logrus.Infof("Skipping signing of %s", item.newTagWithArch)
	}

	if err := i.Execute(
		"docker", "rmi", item.origTag, item.newTagWithArch,
	); err != nil {
		return fmt.Errorf("remove local container image: %w", err)
	}

	return nil
}

// createPushSignManifest creates a manifest list for a single image,
// annotates each architecture, pushes with retry, and signs.
func (i *Images) createPushSignManifest(image string, arches []string, version string) error {
	imageVersion := fmt.Sprintf("%s:%s", image, version)
	logrus.Infof("Creating manifest image %s", imageVersion)

	manifests := make([]string, 0, len(arches))
	for _, arch := range arches {
		manifests = append(manifests,
			fmt.Sprintf("%s-%s:%s", image, arch, version),
		)
	}

	if err := i.Execute("docker", append(
		[]string{"manifest", "create", "--amend", imageVersion},
		manifests...,
	)...); err != nil {
		return fmt.Errorf("create manifest: %w", err)
	}

	for _, arch := range arches {
		logrus.Infof(
			"Annotating %s-%s:%s with --arch %s",
			image, arch, version, arch,
		)

		if err := i.Execute(
			"docker", "manifest", "annotate", "--arch", arch,
			imageVersion, fmt.Sprintf("%s-%s:%s", image, arch, version),
		); err != nil {
			return fmt.Errorf("annotate manifest with arch: %w", err)
		}
	}

	logrus.Infof("Pushing manifest image %s", imageVersion)

	if err := wait.ExponentialBackoff(wait.Backoff{
		Duration: time.Second,
		Factor:   1.5,
		Steps:    5,
	}, func() (bool, error) {
		err := i.Execute("docker", "manifest", "push", imageVersion, "--purge")
		if err == nil {
			return true, nil
		}

		if strings.Contains(err.Error(), "request canceled while waiting for connection") {
			// The error is unfortunately not exported:
			// https://github.com/golang/go/blob/dc04f3b/src/net/http/client.go#L720
			// https://github.com/golang/go/blob/dc04f3b/src/net/http/transport.go#L2518
			// ref: https://github.com/kubernetes/release/issues/2810
			logrus.Info("Retrying manifest push")

			return false, nil
		}

		return false, err
	}); err != nil {
		return fmt.Errorf("push manifest: %w", err)
	}

	if i.signingEnabled {
		if err := i.SignImage(i.signer, imageVersion); err != nil {
			return fmt.Errorf("sign manifest list: %w", err)
		}
	} else {
		logrus.Infof("Skipping signing of manifest list %s", imageVersion)
	}

	return nil
}

// normalizeVersion normalizes an container image version by replacing all invalid characters.
func (i *Images) normalizeVersion(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}
