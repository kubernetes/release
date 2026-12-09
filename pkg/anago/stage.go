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

package anago

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/blang/semver/v4"
	gogit "github.com/go-git/go-git/v5"
	registryname "github.com/google/go-containerregistry/pkg/name"
	slsa "github.com/in-toto/attestation/go/predicates/provenance/v1"
	intoto "github.com/in-toto/attestation/go/v1"
	openvex "github.com/openvex/go-vex/pkg/vex"
	"github.com/package-url/packageurl-go"
	protosbom "github.com/protobom/protobom/pkg/sbom"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"sigs.k8s.io/bom/pkg/bom"
	"sigs.k8s.io/bom/pkg/license"
	"sigs.k8s.io/bom/pkg/spdx"
	"sigs.k8s.io/release-sdk/git"
	"sigs.k8s.io/release-sdk/object"
	"sigs.k8s.io/release-utils/command"
	"sigs.k8s.io/release-utils/log"

	buildtypev1 "k8s.io/release/pkg/anago/buildtypes/v1"
	"k8s.io/release/pkg/build"
	"k8s.io/release/pkg/changelog"
	"k8s.io/release/pkg/gcp/auth"
	"k8s.io/release/pkg/gcp/gcb"
	"k8s.io/release/pkg/release"
	"k8s.io/release/pkg/vex"
)

// stageClient is a client for staging releases.
//
//counterfeiter:generate . stageClient
//nolint:interfacebloat // large interface is by design
type stageClient interface {
	// Submit can be used to submit a Google Cloud Build (GCB) job.
	Submit(stream bool) error

	// InitState initializes the default internal state.
	InitState()

	// InitLogFile sets up the log file target.
	InitLogFile() error

	// Validate if the provided `StageOptions` are correctly set.
	ValidateOptions() error

	// CheckPrerequisites verifies that a valid GITHUB_TOKEN environment
	// variable is set. It also checks for the existence and version of
	// required packages and if the correct Google Cloud project is set. A
	// basic hardware check will ensure that enough disk space is available,
	// too.
	CheckPrerequisites() error

	// CheckReleaseBranchState discovers if the provided release branch has to
	// be created.
	CheckReleaseBranchState() error

	// GenerateReleaseVersion discovers the next versions to be released.
	GenerateReleaseVersion() error

	// PrepareWorkspace verifies that the working directory is in the desired
	// state. This means that the build directory is cleaned up and the checked
	// out repository is in a clean state.
	PrepareWorkspace() error

	// TagRepository creates all necessary git objects by tagging the
	// repository for the provided `versions` the main version `versionPrime`
	// and the `parentBranch`.
	TagRepository() error

	// Build runs 'make cross-in-a-container' by using the latest kubecross
	// container image. This step also build all necessary release tarballs.
	Build() error

	// GenerateChangelog builds the CHANGELOG-x.y.md file and commits it
	// into the local repository.
	GenerateChangelog() error

	// VerifyArtifacts performs verification of the generated artifacts
	VerifyArtifacts() error

	// GenerateBillOfMaterials generates the SBOM documents for the Kubernetes
	// source code and the release artifacts.
	GenerateBillOfMaterials() error

	// ScanVulnerabilities scans the source code of the built binaries with
	// govulncheck and keeps the results to assemble the VEX documents of the
	// staged artifacts. Findings go into VEX; scan failures suppress VEX
	// without blocking the release.
	ScanVulnerabilities() error

	// StageArtifacts copies the build artifacts to a Google Cloud Bucket.
	StageArtifacts() error
}

// DefaultStage is the default staging implementation used in production.
type DefaultStage struct {
	impl    stageImpl
	options *StageOptions
	state   *StageState

	// vexScans holds the govulncheck output by built binary path until the pushed image digests
	// are available to assemble product-specific VEX documents.
	vexScans map[string][]byte
}

// NewDefaultStage creates a new defaultStage instance.
func NewDefaultStage(options *StageOptions) *DefaultStage {
	return &DefaultStage{impl: &defaultStageImpl{}, options: options}
}

// SetImpl can be used to set the internal stage implementation.
func (d *DefaultStage) SetImpl(impl stageImpl) {
	d.impl = impl
}

// SetState fixes the current state. Mainly used for passing
// arbitrary values during testing.
func (d *DefaultStage) SetState(state *StageState) {
	d.state = state
}

// State returns the internal state.
func (d *DefaultStage) State() *StageState {
	return d.state
}

// SetVEXScans supplies vulnerability scans for testing the staging step.
func (d *DefaultStage) SetVEXScans(scans map[string][]byte) {
	d.vexScans = scans
}

// GetVEXScans returns the vulnerability scans kept for staging.
func (d *DefaultStage) GetVEXScans() map[string][]byte {
	return d.vexScans
}

// defaultStageImpl is the default internal stage client implementation.
type defaultStageImpl struct{}

// stageImpl is the implementation of the stage client.
//
//counterfeiter:generate . stageImpl
//nolint:interfacebloat // large interface is by design
type stageImpl interface {
	Submit(options *gcb.Options) error
	ToFile(fileName string) error
	CheckPrerequisites() error
	BranchNeedsCreation(
		branch, releaseType string, buildVersion semver.Version,
	) (bool, error)
	PrepareWorkspaceStage(noMock bool) error
	GenerateReleaseVersion(
		releaseType, version, branch string, branchFromMaster bool,
	) (*release.Versions, error)
	OpenRepo(repoPath string) (*git.Repo, error)
	RevParse(repo *git.Repo, rev string) (string, error)
	RevParseTag(repo *git.Repo, rev string) (string, error)
	Checkout(repo *git.Repo, rev string, args ...string) error
	CurrentBranch(repo *git.Repo) (string, error)
	CommitEmpty(repo *git.Repo, msg string) error
	Tag(repo *git.Repo, name, message string) error
	Merge(repo *git.Repo, rev string) error
	ClearStageDirectory(bucket, buildVersion string) error
	DockerHubLogin() error
	ConfigureDocker() error
	MakeCross(version string) error
	GenerateChangelog(options *changelog.Options) error
	StageLocalSourceTree(
		options *build.Options, workDir, buildVersion string,
	) error
	DeleteLocalSourceTarball(*build.Options, string) error
	StageLocalArtifacts(options *build.Options) error
	PushReleaseArtifacts(
		options *build.Options, srcPath, gcsPath string,
	) error
	PushContainerImages(options *build.Options) error
	GoModDownload(path string) error
	GenerateVersionArtifactsBOM(string) (*ArtifactsBOM, error)
	WriteVersionArtifactsBOM(*ArtifactsBOM, string) error
	GenerateSourceTreeBOM(options *bom.GenerateOptions) (*spdx.Document, error)
	WriteSourceBOM(spdxDoc *spdx.Document, version string) error
	ListBinaries(version string) ([]struct{ Path, Platform, Arch string }, error)
	ListImageArchives(string) ([]string, error)
	ListTarballs(version string) ([]string, error)
	BuildBaseArtifactsSBOM(*bom.GenerateOptions) (*spdx.Document, error)
	AddBinariesToSBOM(*spdx.Document, string) error
	AddTarfilesToSBOM(*spdx.Document, string) error
	VerifyArtifacts([]string) error
	GenerateAttestation(*StageState, *StageOptions) (*intoto.Statement, error)
	PushAttestation(*intoto.Statement, *StageOptions) error
	PushImageAttestation(*intoto.Statement, *StageOptions) error
	GetImageSubjects(registry, version, buildDir string) ([]*intoto.ResourceDescriptor, error)
	GetProvenanceSubjects(*StageOptions, string) ([]*intoto.ResourceDescriptor, error)
	GetOutputDirSubjects(*StageOptions, string, string) ([]*intoto.ResourceDescriptor, error)
	ScanVulnerabilities(binaries []struct{ Path, Platform, Arch string }) (map[string][]byte, error)
	AddVEXDocuments(scans map[string][]byte, version, stageDir string) error
	AddImageVEXDocuments(scans map[string][]byte, imageSubjects []*intoto.ResourceDescriptor, version, imagesDir string) error
}

func (d *defaultStageImpl) Submit(options *gcb.Options) error {
	return gcb.New(options).Submit()
}

func (d *defaultStageImpl) ToFile(fileName string) error {
	return log.ToFile(fileName)
}

func (d *defaultStageImpl) CheckPrerequisites() error {
	return release.NewPrerequisitesChecker().Run(workspaceDir)
}

func (d *defaultStageImpl) BranchNeedsCreation(
	branch, releaseType string, buildVersion semver.Version,
) (bool, error) {
	return release.NewBranchChecker().NeedsCreation(
		branch, releaseType, buildVersion,
	)
}

func (d *defaultStageImpl) PrepareWorkspaceStage(noMock bool) error {
	if err := release.PrepareWorkspaceStage(gitRoot, noMock); err != nil {
		return err
	}

	return os.Chdir(gitRoot)
}

func (d *defaultStageImpl) GenerateReleaseVersion(
	releaseType, version, branch string, branchFromMaster bool,
) (*release.Versions, error) {
	return release.GenerateReleaseVersion(
		releaseType, version, branch, branchFromMaster,
	)
}

func (d *defaultStageImpl) OpenRepo(repoPath string) (*git.Repo, error) {
	return git.OpenRepo(repoPath)
}

func (d *defaultStageImpl) RevParse(repo *git.Repo, rev string) (string, error) {
	return repo.RevParse(rev)
}

func (d *defaultStageImpl) RevParseTag(repo *git.Repo, rev string) (string, error) {
	return repo.RevParseTag(rev)
}

func (d *defaultStageImpl) Checkout(repo *git.Repo, rev string, args ...string) error {
	return repo.Checkout(rev, args...)
}

func (d *defaultStageImpl) CurrentBranch(repo *git.Repo) (string, error) {
	return repo.CurrentBranch()
}

func (d *defaultStageImpl) CommitEmpty(repo *git.Repo, msg string) error {
	return repo.CommitEmpty(msg)
}

func (d *defaultStageImpl) Tag(repo *git.Repo, name, message string) error {
	return repo.Tag(name, message)
}

func (d *defaultStageImpl) Merge(repo *git.Repo, rev string) error {
	return repo.Merge(rev)
}

func (d *defaultStageImpl) MakeCross(version string) error {
	return build.NewMake().MakeCross(version)
}

func (d *defaultStageImpl) DockerHubLogin() error {
	return release.DockerHubLogin()
}

func (d *defaultStageImpl) ConfigureDocker() error {
	return auth.ConfigureDocker()
}

func (d *defaultStageImpl) GenerateChangelog(options *changelog.Options) error {
	return changelog.New(options).Run()
}

// ClearStageDirectory removes the stage directory of buildVersion in bucket
// if it exists.
func (d *defaultStageImpl) ClearStageDirectory(bucket, buildVersion string) error {
	// The build version names the directory that gets removed recursively,
	// so it must neither be empty, "." or "..", nor contain a path separator
	// or a gsutil wildcard.
	if buildVersion == "" || buildVersion == "." || buildVersion == ".." ||
		strings.ContainsAny(buildVersion, "/*?[") {
		return fmt.Errorf("refusing to clear the stage directory of build version %q", buildVersion)
	}

	gcs := object.NewGCS()
	path := object.GcsPrefix + strings.TrimPrefix(bucket, object.GcsPrefix) + "/" + release.StagePath + "/" + buildVersion

	exists, err := gcs.PathExists(path)
	if err != nil {
		return fmt.Errorf("checking the stage directory %s: %w", path, err)
	}

	if !exists {
		return nil
	}

	logrus.Infof("Removing the files of an earlier stage in %s", path)

	// NewGCS removes recursively and concurrently by default.
	if err := gcs.DeletePath(path); err != nil {
		return fmt.Errorf("removing the stage directory %s: %w", path, err)
	}

	return nil
}

func (d *defaultStageImpl) StageLocalSourceTree(
	options *build.Options, workDir, buildVersion string,
) error {
	return build.NewInstance(options).StageLocalSourceTree(workDir, buildVersion)
}

func (d *defaultStageImpl) DeleteLocalSourceTarball(options *build.Options, workDir string) error {
	return build.NewInstance(options).DeleteLocalSourceTarball(workDir)
}

func (d *defaultStageImpl) StageLocalArtifacts(
	options *build.Options,
) error {
	return build.NewInstance(options).StageLocalArtifacts()
}

func (d *defaultStageImpl) PushReleaseArtifacts(
	options *build.Options, srcPath, gcsPath string,
) error {
	return build.NewInstance(options).PushReleaseArtifacts(srcPath, gcsPath)
}

func (d *defaultStageImpl) PushContainerImages(
	options *build.Options,
) error {
	return build.NewInstance(options).PushContainerImages()
}

func (d *defaultStageImpl) GetImageSubjects(
	registry, version, buildDir string,
) ([]*intoto.ResourceDescriptor, error) {
	return release.NewImages().Subjects(registry, version, buildDir)
}

// ScanVulnerabilities runs govulncheck on the source code of each binary and
// returns its OpenVEX output by binary path. Unsupported binaries and clean
// scans have no VEX documents. If any scan fails, no VEX is returned, but the
// failure does not fail the stage.
func (d *defaultStageImpl) ScanVulnerabilities(binaries []struct{ Path, Platform, Arch string }) (map[string][]byte, error) {
	return scanBinaries(gitRoot, binaries, vex.NewScanner(), buildinfo.ReadFile)
}

func scanBinaries(
	sourceDir string, binaries []struct{ Path, Platform, Arch string }, scanner *vex.Scanner,
	readBuildInfo func(string) (*buildinfo.BuildInfo, error),
) (map[string][]byte, error) {
	// Binaries built from the same entry point for the same platform share a scan.
	type target struct {
		importPath string
		platform   vex.Platform
	}

	scannable := map[target][]string{}

	for _, binary := range binaries {
		info, err := readBuildInfo(binary.Path)
		if err != nil {
			return nil, fmt.Errorf("reading build settings of %s: %w", binary.Path, err)
		}

		if info.Path == "" {
			logrus.Infof("Skipping VEX for %s, no package path in build info", binary.Path)

			continue
		}

		platform, err := binaryPlatform(info, binary.Platform, binary.Arch)
		if err != nil {
			return nil, fmt.Errorf("reading build settings of %s: %w", binary.Path, err)
		}

		key := target{importPath: info.Path, platform: platform}
		scannable[key] = append(scannable[key], binary.Path)
	}

	scans := map[string][]byte{}

	var mu sync.Mutex

	g, ctx := errgroup.WithContext(context.Background())
	g.SetLimit(maxConcurrentScans)

	for key, paths := range scannable {
		g.Go(func() error {
			platform := key.platform

			scan, err := scanner.RunScan(ctx, sourceDir, key.importPath, platform)
			if err != nil {
				return fmt.Errorf("scanning %s for %s/%s (CGO enabled: %t): %w",
					key.importPath, platform.GOOS, platform.GOARCH, platform.CGOEnabled, err)
			}
			// A clean scan contains no assertions about any product. Publishing
			// one document per product would give all of them the same ID.
			doc, err := openvex.Parse(scan)
			if err != nil {
				return err
			}

			if len(doc.Statements) == 0 {
				logrus.Infof("No vulnerability statements for %s on %s/%s, skipping VEX",
					key.importPath, platform.GOOS, platform.GOARCH)

				return nil
			}

			mu.Lock()
			for _, path := range paths {
				scans[path] = scan
			}
			mu.Unlock()

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return scans, nil
}

// The tarball layout provides the shipped platforms (kubernetes/build/lib/release.sh).
// Read CGO_ENABLED from the artifacts: kubernetes/hack/lib/golang.sh selects it
// per target, with overrides, and different release branches can use different values.
func binaryPlatform(info *buildinfo.BuildInfo, goos, arch string) (vex.Platform, error) {
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}

	if settings["GOOS"] != goos || settings["GOARCH"] != arch {
		return vex.Platform{}, fmt.Errorf("built for %s/%s, expected %s/%s",
			settings["GOOS"], settings["GOARCH"], goos, arch)
	}

	cgo := settings["CGO_ENABLED"]
	if cgo != "0" && cgo != "1" {
		return vex.Platform{}, fmt.Errorf("invalid CGO_ENABLED build setting %q", cgo)
	}

	return vex.Platform{GOOS: goos, GOARCH: arch, CGOEnabled: cgo == "1"}, nil
}

// AddVEXDocuments assembles the VEX documents of the built binaries of the
// version from the vulnerability scans, and writes them next to the other
// artifacts. Binaries without a scan, and documents that fail to assemble,
// are skipped with a warning.
func (d *defaultStageImpl) AddVEXDocuments(
	scans map[string][]byte, version, stageDir string,
) error {
	binaries, err := d.ListBinaries(version)
	if err != nil {
		return fmt.Errorf("listing the built binaries of %s: %w", version, err)
	}

	docs := map[string][]byte{}

	var errs []error

	for _, binary := range binaries {
		if _, ok := scans[binary.Path]; !ok {
			continue
		}

		doc, fileName, err := binaryVEXDocument(scans, binary)
		if err != nil {
			errs = append(errs, fmt.Errorf("assembling VEX for %s: %w", binary.Path, err))

			continue
		}

		docs[fileName] = doc
	}

	if len(docs) == 0 {
		logrus.Warnf("No VEX documents of binaries to stage for %s", version)

		return errors.Join(errs...)
	}

	if err := writeVEXDocuments(docs, stageDir); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// AddImageVEXDocuments assembles the VEX documents of the pushed container
// images of the version from the vulnerability scans of the binaries they
// are built from, and writes them at the root of release-images. Images
// without a scan, and documents that fail to assemble, are skipped with a
// warning.
func (d *defaultStageImpl) AddImageVEXDocuments(
	scans map[string][]byte, imageSubjects []*intoto.ResourceDescriptor,
	version, imagesDir string,
) error {
	binaries, err := d.ListBinaries(version)
	if err != nil {
		return fmt.Errorf("listing the built binaries of %s: %w", version, err)
	}

	byPlatform := map[[2]string][]byte{}

	for _, binary := range binaries {
		if binary.Platform == "linux" {
			byPlatform[[2]string{binarySourceName(binary), binary.Arch}] = scans[binary.Path]
		}
	}

	bySubject := imageSourceScans(byPlatform, imageSubjects)
	docs := map[string][]byte{}

	var errs []error

	// Each arch-specific image is a subject twice: in its own repository,
	// and in the repository of its manifest list, where clients pulling
	// the manifest list resolve it. Only the first subject of a repository
	// gets a VEX document, which is the manifest list for the repositories
	// of the manifest lists.
	subjects := map[string]struct{}{}

	for _, subject := range imageSubjects {
		if _, ok := subjects[subject.GetName()]; ok {
			continue
		}

		subjects[subject.GetName()] = struct{}{}

		memberScans := bySubject[subject.GetName()]
		if !slices.ContainsFunc(memberScans, func(scan []byte) bool { return len(scan) > 0 }) {
			continue
		}

		// An index has no architecture suffix, even if it has only one member.
		_, arch := imageBinaryName(filepath.Base(subject.GetName()))

		doc, fileName, err := imageVEXDocument(memberScans, subject, arch == "")
		if err != nil {
			errs = append(errs, fmt.Errorf("assembling VEX for %s: %w", subject.GetName(), err))

			continue
		}

		if len(doc) > 0 {
			docs[fileName] = doc
		}
	}

	if len(docs) == 0 {
		logrus.Warnf("No VEX documents of container images to stage for %s", version)

		return errors.Join(errs...)
	}

	if err := writeVEXDocuments(docs, imagesDir); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

func (d *DefaultStage) Submit(stream bool) error {
	options := gcb.NewDefaultOptions()
	options.Stream = stream
	options.Stage = true
	options.NoMock = d.options.NoMock
	options.Branch = d.options.ReleaseBranch
	options.ReleaseType = d.options.ReleaseType

	return d.impl.Submit(options)
}

// ListBinaries returns a list of all the binaries obtained
// from the build with platform and arch details.
func (d *defaultStageImpl) ListBinaries(version string) (list []struct{ Path, Platform, Arch string }, err error) {
	return release.ListBuildBinaries(gitRoot, version)
}

// ListImageArchives returns a list of the image archives produced
// fior the specified version.
func (d *defaultStageImpl) ListImageArchives(version string) ([]string, error) {
	return release.ListBuildImages(gitRoot, version)
}

// ListTarballs returns the produced tarballs produced for this version.
func (d *defaultStageImpl) ListTarballs(version string) ([]string, error) {
	return release.ListBuildTarballs(gitRoot, version)
}

// VerifyArtifacts check the artifacts produced are correct.
func (d *defaultStageImpl) VerifyArtifacts(versions []string) error {
	// Create a new artifact checker to verify the consistency of
	// the produced artifacts.
	checker := release.NewArtifactCheckerWithOptions(
		&release.ArtifactCheckerOptions{
			GitRoot:  gitRoot,
			Versions: versions,
		},
	)

	// Ensure binaries are of the correct architecture
	if err := checker.CheckBinaryArchitectures(); err != nil {
		return fmt.Errorf("checking binary architectures: %w", err)
	}

	return nil
}

func (d *DefaultStage) InitLogFile() error {
	logrus.SetFormatter(
		&logrus.TextFormatter{FullTimestamp: true, ForceColors: true},
	)

	logFile := filepath.Join(os.TempDir(), "stage.log")
	if err := d.impl.ToFile(logFile); err != nil {
		return fmt.Errorf("setup log file: %w", err)
	}

	d.state.logFile = logFile
	logrus.Infof("Additionally logging to file %s", d.state.logFile)

	return nil
}

func (d *DefaultStage) InitState() {
	d.state = &StageState{State: DefaultState()}
	d.vexScans = nil
}

func (d *DefaultStage) ValidateOptions() error {
	if err := d.options.Validate(d.state.State); err != nil {
		return fmt.Errorf("validating options: %w", err)
	}

	return nil
}

func (d *DefaultStage) CheckPrerequisites() error {
	return d.impl.CheckPrerequisites()
}

func (d *DefaultStage) CheckReleaseBranchState() error {
	createReleaseBranch, err := d.impl.BranchNeedsCreation(
		d.options.ReleaseBranch,
		d.options.ReleaseType,
		d.state.semverBuildVersion,
	)
	if err != nil {
		return fmt.Errorf("check if release branch needs creation: %w", err)
	}

	d.state.createReleaseBranch = createReleaseBranch

	return nil
}

func (d *DefaultStage) GenerateReleaseVersion() error {
	versions, err := d.impl.GenerateReleaseVersion(
		d.options.ReleaseType,
		d.options.BuildVersion,
		d.options.ReleaseBranch,
		d.state.createReleaseBranch,
	)
	if err != nil {
		return fmt.Errorf("generating release versions for stage: %w", err)
	}
	// Set the versions on the state
	d.state.versions = versions

	return nil
}

func (d *DefaultStage) PrepareWorkspace() error {
	if err := d.impl.PrepareWorkspaceStage(d.options.NoMock); err != nil {
		return fmt.Errorf("prepare workspace: %w", err)
	}

	return nil
}

func (d *DefaultStage) TagRepository() error {
	repo, err := d.impl.OpenRepo(gitRoot)
	if err != nil {
		return fmt.Errorf("open Kubernetes repository: %w", err)
	}

	for _, version := range d.state.versions.Ordered() {
		logrus.Infof("Preparing version %s", version)

		// Usually the build version contains a commit we can reference. If
		// not, because the build version is exactly a tag, then we fallback to
		// that tag.
		commit := d.options.BuildVersion
		if len(d.state.semverBuildVersion.Build) > 0 {
			commit = d.state.semverBuildVersion.Build[0]
		}

		// If the tag already exists from a previous (partial) run, verify it
		// points to the expected commit and skip re-tagging. On release
		// branches the tag sits on an empty release commit whose parent is the
		// build version commit, so accept that case as well.
		if existingTagCommit, err := d.impl.RevParseTag(repo, version); err == nil {
			expectedCommitSHA, err := d.impl.RevParse(repo, commit)
			if err != nil {
				return fmt.Errorf("resolve expected commit %s: %w", commit, err)
			}

			if existingTagCommit == expectedCommitSHA {
				logrus.Infof("Tag %s already points to correct commit %s, skipping tag creation", version, expectedCommitSHA)

				continue
			}

			// On release branches the tag is created on an empty release
			// commit whose first parent is the build commit, so accept that
			// too. On the default branch the tag must point exactly at the
			// build commit, so this exception is gated to release branches.
			taggedOnReleaseBranch := strings.HasPrefix(d.options.ReleaseBranch, "release-") &&
				(!d.state.createReleaseBranch || version == d.state.versions.Prime())
			if taggedOnReleaseBranch {
				if parentCommit, perr := d.impl.RevParse(repo, version+"^"); perr == nil && parentCommit == expectedCommitSHA {
					logrus.Infof("Tag %s already points to a release commit on top of %s, skipping tag creation", version, expectedCommitSHA)

					continue
				}
			}

			return fmt.Errorf("tag %s already exists but points to commit %s, expected %s", version, existingTagCommit, expectedCommitSHA)
		}

		if d.state.createReleaseBranch {
			logrus.Infof("Creating release branch %s", d.options.ReleaseBranch)

			if version == d.state.versions.Prime() {
				logrus.Infof("Version %s is the prime version", version)
				logrus.Infof(
					"Creating release branch %s from commit %s",
					d.options.ReleaseBranch, commit,
				)

				// Use -B so a re-run resets the branch to the build commit
				// instead of failing if it already exists from a previous
				// partial run. This also guarantees HEAD is at the build
				// commit, so the empty release commit below is not stacked on
				// top of a stale one.
				if err := d.impl.Checkout(
					repo, "-B", d.options.ReleaseBranch, commit,
				); err != nil {
					return fmt.Errorf("create release branch: %w", err)
				}
			} else {
				logrus.Infof(
					"Version %s is not the prime, checking out %s branch",
					version, git.DefaultBranch,
				)

				if err := d.impl.Checkout(repo, git.DefaultBranch); err != nil {
					return fmt.Errorf("checkout %s branch: %w", git.DefaultBranch, err)
				}
			}
		} else {
			logrus.Infof("Checking out branch %s", d.options.ReleaseBranch)

			if err := d.impl.Checkout(repo, d.options.ReleaseBranch); err != nil {
				return fmt.Errorf("checking out branch %s: %w", d.options.ReleaseBranch, err)
			}
		}

		// `branch == ""` in case we checked out a commit directly, which is
		// then in detached head state.
		branch, err := d.impl.CurrentBranch(repo)
		if err != nil {
			return fmt.Errorf("get current branch: %w", err)
		}

		if branch != "" {
			logrus.Infof("Current branch is %s", branch)
		}

		// For release branches, we create an empty release commit to avoid
		// potential ambiguous 'git describe' logic between the official
		// release, 'x.y.z' and the next beta of that release branch,
		// 'x.y.(z+1)-beta.0'.
		//
		// We avoid doing this empty release commit on 'master', as:
		//   - there is a potential for branch conflicts as upstream/master
		//     moves ahead
		//   - we're checking out a git ref, as opposed to a branch, which
		//     means the tag will detached from 'upstream/master'
		//
		// A side-effect of the tag being detached from 'master' is the primary
		// build job (ci-kubernetes-build) will build as the previous alpha,
		// instead of the assumed tag. This causes the next anago run against
		// 'master' to fail due to an old build version.
		//
		// Example: 'v1.18.0-alpha.2.663+df908c3aad70be'
		//          (should instead be:
		//			 'v1.18.0-alpha.3.<commits-since-tag>+<commit-ish>')
		//
		// ref:
		//   - https://github.com/kubernetes/release/issues/1020
		//   - https://github.com/kubernetes/release/pull/1030
		//   - https://github.com/kubernetes/release/issues/1080
		//   - https://github.com/kubernetes/kubernetes/pull/88074

		// When tagging a release branch, always create an empty commit:
		if strings.HasPrefix(branch, "release-") {
			logrus.Infof("Creating empty release commit for tag %s", version)

			if err := d.impl.CommitEmpty(
				repo,
				"Release commit for Kubernetes "+version,
			); err != nil {
				return fmt.Errorf("create empty release commit: %w", err)
			}
		}

		// If we are on master/main we do not create an empty commit,
		// but we detach the head at the specified commit to avoid having
		// commits merged between the BuildVersion commit and the tag:
		detachHead := release.IsDefaultK8sUpstream() &&
			branch != "" &&
			!strings.HasPrefix(branch, "release-")
		if detachHead {
			logrus.Infof("Detaching HEAD at commit %s to create tag %s", commit, version)

			if err := d.impl.Checkout(repo, commit); err != nil {
				return fmt.Errorf("checkout release commit: %w", err)
			}
		}

		// If a custom ref is provided, try to merge it into the release
		// branch.
		ref := release.GetK8sRef()
		if ref != release.DefaultK8sRef {
			logrus.Infof("Merging custom ref: %s", ref)

			if err := d.impl.Merge(repo, git.Remotify(ref)); err != nil {
				return fmt.Errorf("merge k8s ref: %w", err)
			}
		}

		// Tag the repository:
		logrus.Infof("Tagging version %s", version)

		if err := d.impl.Tag(
			repo,
			version,
			fmt.Sprintf(
				"Kubernetes %s release %s", d.options.ReleaseType, version,
			),
		); err != nil {
			return fmt.Errorf("tag version: %w", err)
		}

		// if we are working on master/main at this point, we are in
		// detached HEAD state. So we checkout the branch again.
		// The next stage (build) will checkout the branch it needs, but
		// let's not end this step with a detached HEAD
		if detachHead {
			logrus.Infof("Checking out %s to reattach HEAD", d.options.ReleaseBranch)

			if err := d.impl.Checkout(repo, d.options.ReleaseBranch); err != nil {
				return fmt.Errorf("checking out branch %s: %w", d.options.ReleaseBranch, err)
			}
		}
	}

	return nil
}

func (d *DefaultStage) Build() error {
	// Log in to Docker Hub to avoid getting rate limited
	if err := d.impl.DockerHubLogin(); err != nil {
		return fmt.Errorf("logging into Docker Hub: %w", err)
	}

	// Login to Artifact Registry as well
	if err := d.impl.ConfigureDocker(); err != nil {
		return fmt.Errorf("configuring docker auth: %w", err)
	}
	// Call MakeCross for each of the versions we are building
	for _, version := range d.state.versions.Ordered() {
		if err := d.impl.MakeCross(version); err != nil {
			return fmt.Errorf("build artifacts: %w", err)
		}
	}

	return nil
}

// VerifyArtifacts checks the artifacts to ensure they are correct.
func (d *DefaultStage) VerifyArtifacts() error {
	return d.impl.VerifyArtifacts(d.state.versions.Ordered())
}

func (d *DefaultStage) GenerateChangelog() error {
	repoPath := gitRoot

	if !release.IsDefaultK8sUpstream() {
		// We cannot guarantee that the k/k fork contains all release branches
		// or tags, which is why we always default to the base k/k repository.
		logrus.Info(
			"Non default Kubernetes upstream used, " +
				"cloning fresh default repository for changelog",
		)

		opts := &gogit.CloneOptions{}

		repo, err := git.CleanCloneGitHubRepo(
			release.DefaultK8sOrg, release.DefaultK8sRepo, false, true, opts,
		)
		if err != nil {
			return fmt.Errorf("clone k/k repo: %w", err)
		}

		defer func() {
			if err := repo.Cleanup(); err != nil {
				logrus.Errorf("Unable to cleanup changelog repo: %v", err)
			}
		}()

		repoPath = repo.Dir()
	}

	branch := d.options.ReleaseBranch
	if d.state.createReleaseBranch {
		branch = git.DefaultBranch
	}

	buildDir := filepath.Join(
		gitRoot,
		fmt.Sprintf("%s-%s", release.BuildDir, d.state.versions.Prime()),
	)

	return d.impl.GenerateChangelog(&changelog.Options{
		RepoPath:     repoPath,
		Tag:          d.state.versions.Prime(),
		Branch:       branch,
		Bucket:       d.options.Bucket(),
		HTMLFile:     releaseNotesHTMLFile,
		JSONFile:     releaseNotesJSONFile,
		Dependencies: true,
		CloneCVEMaps: true,
		Tars:         filepath.Join(buildDir, release.ReleaseTarsPath),
		Images:       buildDir,
	})
}

// AddBinariesToSBOM reads the produced "naked" binaries and adds them to the sbom.
func (d *defaultStageImpl) AddBinariesToSBOM(sbom *spdx.Document, version string) error {
	binaries, err := d.ListBinaries(version)
	if err != nil {
		return fmt.Errorf("getting binaries list for %s: %w", version, err)
	}

	// Add the binaries, taking care of their docs
	for _, bin := range binaries {
		file := spdx.NewFile()
		if err := file.ReadSourceFile(bin.Path); err != nil {
			return fmt.Errorf("reading binary sourcefile from %s: %w", bin.Path, err)
		}

		file.Name = filepath.Join("bin", bin.Platform, bin.Arch, filepath.Base(bin.Path))
		file.FileName = file.Name
		file.LicenseConcluded = LicenseIdentifier

		if err := sbom.AddFile(file); err != nil {
			return fmt.Errorf("adding file to artifacts sbom: %w", err)
		}

		file.AddRelationship(&spdx.Relationship{
			FullRender:       false,
			PeerReference:    kubernetesPackageRef,
			PeerExtReference: sourceDocumentID(version),
			Comment:          sourceCodeComment,
			Type:             spdx.GENERATED_FROM,
		})
	}

	return nil
}

// AddImagesToSBOM reads the image archives from disk and adds them to the sbom.
func (d *defaultStageImpl) AddTarfilesToSBOM(sbom *spdx.Document, version string) error {
	tarballs, err := d.ListTarballs(version)
	if err != nil {
		return fmt.Errorf("listing release tarballs for %s: %w", version, err)
	}

	// Once the initial doc is generated, add the tarfiles
	for _, tar := range tarballs {
		file := spdx.NewFile()
		if err := file.ReadSourceFile(tar); err != nil {
			return fmt.Errorf("reading tarball sourcefile from %s: %w", tar, err)
		}

		file.Name = filepath.Base(tar)
		file.LicenseConcluded = LicenseIdentifier
		file.FileName = filepath.Base(tar)

		if err := sbom.AddFile(file); err != nil {
			return fmt.Errorf("adding file to artifacts sbom: %w", err)
		}

		file.AddRelationship(&spdx.Relationship{
			FullRender:       false,
			PeerReference:    kubernetesPackageRef,
			PeerExtReference: sourceDocumentID(version),
			Comment:          sourceCodeComment,
			Type:             spdx.GENERATED_FROM,
		})
	}

	return nil
}

func (d *defaultStageImpl) BuildBaseArtifactsSBOM(options *bom.GenerateOptions) (*spdx.Document, error) {
	logrus.Info("Generating release artifacts SBOM")

	return generateSPDXDocument(options)
}

// generateSPDXDocument generates an SBOM and converts it to the SPDX object
// model, completing it the same way bom does when writing SPDX documents.
func generateSPDXDocument(options *bom.GenerateOptions) (*spdx.Document, error) {
	pdoc, err := bom.Generate(context.Background(), options)
	if err != nil {
		return nil, fmt.Errorf("generating SBOM: %w", err)
	}

	doc, err := spdx.FromProtobom(pdoc)
	if err != nil {
		return nil, fmt.Errorf("converting SBOM to SPDX: %w", err)
	}

	listVersion, err := semver.ParseTolerant(license.DefaultCatalogOpts.Version)
	if err != nil {
		return nil, fmt.Errorf("parsing license list version: %w", err)
	}

	doc.LicenseListVersion = fmt.Sprintf("%d.%d", listVersion.Major, listVersion.Minor)

	if doc.Creator.Organization == "" {
		doc.Creator.Organization = sbomOrganization
	}

	return doc, nil
}

// ArtifactsBOM is the release artifacts SBOM of a version, generated before
// the images are pushed and written afterwards.
type ArtifactsBOM struct {
	// Doc is the SPDX 2.3 document.
	Doc *spdx.Document

	// SourceRef references the source SBOM as external document.
	SourceRef spdx.ExternalDocumentRef

	// Source is the package of the source SBOM, the Kubernetes source code.
	Source *spdx.Package
}

// GenerateVersionArtifactsBOM generates the release artifacts SBOM of the
// version. WriteVersionArtifactsBOM writes it once the images are pushed.
func (d *defaultStageImpl) GenerateVersionArtifactsBOM(version string) (*ArtifactsBOM, error) {
	images, err := d.ListImageArchives(version)
	if err != nil {
		return nil, fmt.Errorf("getting artifacts list: %w", err)
	}

	// Build the base artifacts sbom. We only pass it the images for
	// now as the binaries and tarballs need more processing
	doc, err := d.BuildBaseArtifactsSBOM(&bom.GenerateOptions{
		Name:          "Kubernetes Release " + version,
		Namespace:     fmt.Sprintf("https://sbom.k8s.io/%s/release", version),
		ImageArchives: images,
	})
	if err != nil {
		return nil, fmt.Errorf("generating base artifacts sbom for %s: %w", version, err)
	}

	if len(doc.Packages) == 0 {
		return nil, fmt.Errorf("no images in the base artifacts sbom for %s", version)
	}

	// Add the binaries and tarballs
	if err := d.AddBinariesToSBOM(doc, version); err != nil {
		return nil, fmt.Errorf("adding binaries to %s SBOM: %w", version, err)
	}

	if err := d.AddTarfilesToSBOM(doc, version); err != nil {
		return nil, fmt.Errorf("adding tarballs to %s SBOM: %w", version, err)
	}

	// Reference the source code SBOM as external document
	extRef := spdx.ExternalDocumentRef{
		ID:  sourceDocumentID(version),
		URI: fmt.Sprintf("https://sbom.k8s.io/%s/source", version),
	}

	sourcePath := sourceBOMPath(version)
	if err := extRef.ReadSourceFile(sourcePath); err != nil {
		return nil, fmt.Errorf("reading the source file as external reference: %w", err)
	}

	doc.ExternalDocRefs = append(doc.ExternalDocRefs, extRef)

	source, err := sourcePackage(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("reading the source package of %s: %w", version, err)
	}

	// Stamp all packages, which are the images, as generated from the source
	// code. The binaries and tarballs got the same relationship when they were
	// added as files.
	for _, pkg := range doc.Packages {
		pkg.AddRelationship(&spdx.Relationship{
			FullRender:       false,
			PeerReference:    kubernetesPackageRef,
			PeerExtReference: sourceDocumentID(version),
			Comment:          sourceCodeComment,
			Type:             spdx.GENERATED_FROM,
		})
	}

	// The relationships reference the source package as kubernetesPackageRef
	// until its ID in the source SBOM is known.
	setSourceReference(doc, extRef.ID, source.SPDXID())

	return &ArtifactsBOM{Doc: doc, SourceRef: extRef, Source: source}, nil
}

// WriteVersionArtifactsBOM writes the release artifacts SBOM of the version
// to disk, in SPDX 2.3 and SPDX 3, where staging the artifacts picks it up.
func (d *defaultStageImpl) WriteVersionArtifactsBOM(sbom *ArtifactsBOM, version string) error {
	if err := sbom.Doc.Write(filepath.Join(os.TempDir(), fmt.Sprintf("release-bom-%s.spdx", version))); err != nil {
		return fmt.Errorf("writing artifacts SBOM for %s: %w", version, err)
	}

	if err := writeSPDX3(
		sbom.Doc, filepath.Join(os.TempDir(), fmt.Sprintf("release-bom-%s.spdx3.json", version)),
		version, sbom.SourceRef, sbom.Source,
	); err != nil {
		return fmt.Errorf("writing SPDX 3 artifacts SBOM for %s: %w", version, err)
	}

	return nil
}

// sourceDocumentID returns the ID the artifacts SBOM of the version
// references the source SBOM by.
func sourceDocumentID(version string) string {
	return "kubernetes-" + version
}

// sourceBOMPath returns the path WriteSourceBOM writes the source SBOM of the
// version to.
func sourceBOMPath(version string) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("source-bom-%s.spdx", version))
}

// setImageDigests records the digests of the pushed images in the image
// packages of the artifacts SBOM: their checksum and the version of their
// OCI package URL. bom reads the images from the archives of the build, which
// have no registry manifest, and computes one whose digest no registry
// serves, since docker push compresses the layers again. A package matches
// the pushed image with the same repository name, the name of its package
// URL, whatever the registry. Every image package must match exactly one
// pushed image.
func setImageDigests(doc *spdx.Document, images []*intoto.ResourceDescriptor) error {
	digests := map[string][]string{}

	for _, image := range images {
		name := repositoryName(image.GetName())

		digest := image.GetDigest()[intoto.AlgorithmSHA256.String()]
		if digest == "" {
			return fmt.Errorf("pushed image %s has no sha256 digest", image.GetName())
		}

		if !slices.Contains(digests[name], digest) {
			digests[name] = append(digests[name], digest)
		}
	}

	for _, key := range slices.Sorted(maps.Keys(doc.Packages)) {
		pkg := doc.Packages[key]

		for i := range pkg.ExternalRefs {
			ref := &pkg.ExternalRefs[i]
			if ref.Type != spdx.ExtRefTypePurl || !strings.HasPrefix(ref.Locator, "pkg:"+packageurl.TypeOCI+"/") {
				continue
			}

			purl, err := packageurl.FromString(ref.Locator)
			if err != nil {
				return fmt.Errorf("parsing the package URL of %s: %w", pkg.Name, err)
			}

			switch found := digests[purl.Name]; len(found) {
			case 0:
				return fmt.Errorf("no pushed image for %s", pkg.Name)
			case 1:
				// Only the digest changes, the package URL keeps the form bom
				// writes.
				computed, ok := strings.CutPrefix(purl.Version, "sha256:")
				if !ok || computed == "" {
					return fmt.Errorf("the package URL of %s has no sha256 digest", pkg.Name)
				}

				ref.Locator = strings.Replace(ref.Locator, computed, found[0], 1)

				if pkg.Checksum == nil {
					pkg.Checksum = map[string]string{}
				}

				pkg.Checksum["SHA256"] = found[0]
			default:
				return fmt.Errorf("%d pushed images for %s", len(found), pkg.Name)
			}
		}
	}

	return nil
}

// repositoryName returns the last element of a repository, the name of an
// image without its registry and path.
func repositoryName(repository string) string {
	return repository[strings.LastIndex(repository, "/")+1:]
}

// writeSPDX3 writes the release artifacts SBOM of the version as SPDX 3
// JSON-LD to path, next to the SPDX 2.3 tag-value document, which sbom.k8s.io
// keeps serving. Its IRI is the URL sbom.k8s.io would serve it under, not the
// namespace of the SPDX 2.3 document.
func writeSPDX3(
	doc *spdx.Document, path, version string, extRef spdx.ExternalDocumentRef, source *spdx.Package,
) error {
	pdoc, err := spdx.ToProtobom(doc)
	if err != nil {
		return fmt.Errorf("converting SBOM to protobom: %w", err)
	}

	pdoc.GetMetadata().Id = fmt.Sprintf("https://sbom.k8s.io/%s/release.spdx3.json#SPDXRef-DOCUMENT", version)
	addSourcePackage(doc, pdoc, version, extRef, source)

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}

	if err := spdx.WriteSPDX3(f, pdoc); err != nil {
		f.Close()

		return fmt.Errorf("writing %s: %w", path, err)
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", path, err)
	}

	return nil
}

// sourcePackage returns the package the source SBOM in path describes, the
// Kubernetes source code. It is the root element of the document, not any
// top level package of the conversion, which promotes nodes that no root
// element reaches.
func sourcePackage(path string) (*spdx.Package, error) {
	pdoc, err := bom.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	roots := pdoc.GetNodeList().GetRootElements()
	if len(roots) != 1 {
		return nil, fmt.Errorf("expected %s to describe one package, found %d", path, len(roots))
	}

	doc, err := spdx.FromProtobom(pdoc)
	if err != nil {
		return nil, fmt.Errorf("converting %s: %w", path, err)
	}

	pkg, ok := doc.Packages["SPDXRef-"+strings.TrimPrefix(roots[0], "SPDXRef-")]
	if !ok {
		return nil, fmt.Errorf("%s describes %s, which is not a package", path, roots[0])
	}

	return pkg, nil
}

// setSourceReference points the relationships of the SBOM to the source code
// in the external document extRefID to the package sourceID.
func setSourceReference(doc *spdx.Document, extRefID, sourceID string) {
	for _, object := range sbomObjects(doc) {
		for _, rel := range *object.GetRelationships() {
			if rel.PeerExtReference == extRefID {
				rel.PeerReference = sourceID
			}
		}
	}
}

// sbomObjects returns the packages and files of the SBOM in a stable order.
func sbomObjects(doc *spdx.Document) []spdx.Object {
	objects := make([]spdx.Object, 0, len(doc.Packages)+len(doc.Files))
	for _, key := range slices.Sorted(maps.Keys(doc.Packages)) {
		objects = append(objects, doc.Packages[key])
	}

	for _, key := range slices.Sorted(maps.Keys(doc.Files)) {
		objects = append(objects, doc.Files[key])
	}

	return objects
}

// addSourcePackage adds the source package to the converted SBOM. The SPDX
// 2.3 document references it in the source SBOM, another document, which
// protobom can't express, so the conversion drops the generated-from
// relationships to it. The source package becomes an element of the SBOM
// instead, with the ID of the package in the source SBOM, a reference to the
// source SBOM and one relationship to everything generated from it. It
// carries the version of the release rather than the one bom derives for the
// module in the source SBOM, since it describes the source code of the
// release.
func addSourcePackage(
	doc *spdx.Document, pdoc *protosbom.Document, version string, extRef spdx.ExternalDocumentRef, source *spdx.Package,
) {
	sourceID := strings.TrimPrefix(source.SPDXID(), "SPDXRef-")

	generated := []string{}

	for _, object := range sbomObjects(doc) {
		for _, rel := range *object.GetRelationships() {
			if rel.Type == spdx.GENERATED_FROM && rel.PeerExtReference == extRef.ID {
				generated = append(generated, strings.TrimPrefix(object.SPDXID(), "SPDXRef-"))

				break
			}
		}
	}

	if len(generated) == 0 {
		return
	}

	pdoc.GetNodeList().AddNode(&protosbom.Node{
		Id:      sourceID,
		Type:    protosbom.Node_PACKAGE,
		Name:    source.Name,
		Version: version,
		Comment: sourceCodeComment,
		Identifiers: map[int32]string{
			int32(protosbom.SoftwareIdentifierType_PURL): "pkg:golang/k8s.io/kubernetes@" + version,
		},
		ExternalReferences: []*protosbom.ExternalReference{{
			Type:    protosbom.ExternalReference_BOM,
			Url:     extRef.URI,
			Comment: sourceSBOMComment(extRef),
		}},
	})

	pdoc.GetNodeList().AddEdge(&protosbom.Edge{
		Type: protosbom.Edge_generates,
		From: sourceID,
		To:   generated,
	})
}

// sourceSBOMComment returns the comment of the reference to the source SBOM.
// The SPDX 2.3 document pins the source SBOM by its checksum, which SPDX 3
// would put in an ExternalMap with verifiedUsing, but protobom can't express
// that yet, so the comment carries the checksums meanwhile.
func sourceSBOMComment(extRef spdx.ExternalDocumentRef) string {
	parts := make([]string, 0, len(extRef.Checksums)+1)
	parts = append(parts, "SBOM of the source code")

	for _, algorithm := range slices.Sorted(maps.Keys(extRef.Checksums)) {
		parts = append(parts, algorithm+": "+extRef.Checksums[algorithm])
	}

	return strings.Join(parts, ", ")
}

func (d *defaultStageImpl) GoModDownload(path string) error {
	logrus.Infof("Pre-populating Go module cache in %s", path)

	if err := command.NewWithWorkDir(path, "go", "mod", "download").RunSuccess(); err != nil {
		return fmt.Errorf("running go mod download in %s: %w", path, err)
	}

	return nil
}

func (d *defaultStageImpl) GenerateSourceTreeBOM(
	options *bom.GenerateOptions,
) (*spdx.Document, error) {
	logrus.Info("Generating Kubernetes source SBOM file")

	doc, err := generateSPDXDocument(options)
	if err != nil {
		return nil, fmt.Errorf("generating Kubernetes source code SBOM: %w", err)
	}

	return doc, nil
}

// WriteSourceBOM takes a source code SBOM and writes it into a file, updating
// its Namespace to match the final destination.
func (d *defaultStageImpl) WriteSourceBOM(
	spdxDoc *spdx.Document, version string,
) error {
	spdxDoc.Namespace = fmt.Sprintf("https://sbom.k8s.io/%s/source", version)
	spdxDoc.Name = "kubernetes-" + version

	if err := spdxDoc.Write(sourceBOMPath(version)); err != nil {
		return fmt.Errorf("writing the source code SBOM: %w", err)
	}

	return nil
}

func (d *DefaultStage) GenerateBillOfMaterials() error {
	// Pre-populate the Go module cache so that bom can fall back to the
	// local go.mod copies when a module can't be fetched from the proxy.
	if err := d.impl.GoModDownload(gitRoot); err != nil {
		return fmt.Errorf("pre-populating go module cache: %w", err)
	}

	// bom reads the version of the source tree from the most recent tag,
	// which has to be in the history of HEAD. When the release branch gets
	// created, that tag is only on the release branch, while the changelog
	// generation leaves the default branch checked out.
	repo, err := d.impl.OpenRepo(gitRoot)
	if err != nil {
		return fmt.Errorf("open Kubernetes repository: %w", err)
	}

	if err := d.impl.Checkout(repo, d.options.ReleaseBranch); err != nil {
		return fmt.Errorf("checking out branch %s: %w", d.options.ReleaseBranch, err)
	}

	// For the Kubernetes source, we only generate the SBOM once as both
	// versions are cut from the same point in the git history. The
	// resulting SPDX document will be customized for each version
	// in WriteSourceBOM() before writing the actual files.
	spdxDOC, err := d.impl.GenerateSourceTreeBOM(&bom.GenerateOptions{
		Namespace:   "https://sbom.k8s.io/REPLACE/source", // This one gets replaced when writing to disk
		Directories: []string{gitRoot},
	})
	if err != nil {
		return fmt.Errorf("generating the kubernetes source SBOM: %w", err)
	}

	// We generate an artifacts sbom for each of the versions
	// we are building
	d.state.ArtifactsBOMs = map[string]*ArtifactsBOM{}

	for _, version := range d.state.versions.Ordered() {
		// Render the common source SBOM for this version
		if err := d.impl.WriteSourceBOM(spdxDOC, version); err != nil {
			return fmt.Errorf("writing SBOM for version %s: %w", version, err)
		}

		// Generate the artifacts SBOM for version. StageArtifacts writes it
		// with the digests of the pushed images.
		sbom, err := d.impl.GenerateVersionArtifactsBOM(version)
		if err != nil {
			return fmt.Errorf("generating SBOM for version %s: %w", version, err)
		}

		d.state.ArtifactsBOMs[version] = sbom
	}

	return nil
}

// ScanVulnerabilities scans the source code of the built binaries with
// govulncheck and keeps the results to assemble the VEX documents of the
// staged artifacts. Failures only skip the VEX documents: they never fail
// the stage.
func (d *DefaultStage) ScanVulnerabilities() error {
	var binaries []struct{ Path, Platform, Arch string }

	d.vexScans = nil

	for _, version := range d.state.versions.Ordered() {
		list, err := d.impl.ListBinaries(version)
		if err != nil {
			logrus.Warnf("Unable to list binaries for VEX in %s: %v", version, err)

			continue
		}

		binaries = append(binaries, list...)
	}

	if len(binaries) == 0 {
		logrus.Warn("Skipping the VEX documents, no built binaries found")

		return nil
	}

	scans, err := d.impl.ScanVulnerabilities(binaries)
	if err != nil {
		logrus.Warnf("Vulnerability scan failed; publishing no VEX documents: %v", err)

		return nil
	}

	if len(scans) == 0 {
		logrus.Warn("No VEX vulnerability statements to stage")
	}

	d.vexScans = scans

	return nil
}

func (d *DefaultStage) StageArtifacts() error {
	// Generate the intoto attestation, reloaded with the current run data
	statement, err := d.impl.GenerateAttestation(d.state, d.options)
	if err != nil {
		return fmt.Errorf("generating the provenance attestation: %w", err)
	}

	// The provenance of the container images pushed to the registry, with
	// the same predicate. It gets signed after the stage run and attached
	// to the images, where the image promoter verifies it.
	imageStatement := &intoto.Statement{
		Type:          statement.GetType(),
		Subject:       []*intoto.ResourceDescriptor{},
		PredicateType: statement.GetPredicateType(),
		Predicate:     proto.CloneOf(statement.GetPredicate()),
	}
	// Init push options for provenance document
	pushBuildOptions := &build.Options{
		Bucket:                     d.options.Bucket(),
		Registry:                   d.options.ContainerRegistry(),
		AllowDup:                   true,
		ValidateRemoteImageDigests: true,
	}
	// An earlier stage of the same build version may have left files in the
	// stage directory, which the signing build of SLSA build level 3 would
	// reject as written outside of this stage run, so it starts empty. Two
	// stages of the same build version must therefore not run at the same
	// time. There is no check for write access to the whole bucket, which
	// the stage accounts can't pass since they can only write below stage/.
	if err := d.impl.ClearStageDirectory(
		d.options.Bucket(), d.options.BuildVersion,
	); err != nil {
		return fmt.Errorf("clearing the stage directory: %w", err)
	}

	// Stage the local source tree
	if err := d.impl.StageLocalSourceTree(
		pushBuildOptions,
		workspaceDir,
		d.options.BuildVersion,
	); err != nil {
		return fmt.Errorf("staging local source tree: %w", err)
	}

	// Add the sources tarball to the attestation
	subjects, err := d.impl.GetProvenanceSubjects(
		d.options, filepath.Join(workspaceDir, release.SourcesTar),
	)
	if err != nil {
		return fmt.Errorf("adding sources tarball to provenance attestation: %w", err)
	}

	statement.Subject = append(statement.Subject, subjects...)

	for _, version := range d.state.versions.Ordered() {
		logrus.Infof("Staging artifacts for version %s", version)
		buildDir := filepath.Join(
			gitRoot, fmt.Sprintf("%s-%s", release.BuildDir, version),
		)
		// Set the version-specific option for the push
		pushBuildOptions.Version = version
		pushBuildOptions.BuildDir = buildDir

		// Push container images into registry. This comes first, since only
		// the push determines the digests of the images, which the artifacts
		// SBOM records.
		if err := d.impl.PushContainerImages(pushBuildOptions); err != nil {
			return fmt.Errorf("pushing container images: %w", err)
		}

		imageSubjects, err := d.impl.GetImageSubjects(
			pushBuildOptions.Registry, version, buildDir,
		)
		if err != nil {
			return fmt.Errorf("getting the pushed container images of version %s: %w", version, err)
		}

		imageStatement.Subject = append(imageStatement.Subject, imageSubjects...)

		sbom, ok := d.state.ArtifactsBOMs[version]
		if !ok {
			return fmt.Errorf("no artifacts SBOM generated for version %s", version)
		}

		if err := setImageDigests(sbom.Doc, imageSubjects); err != nil {
			return fmt.Errorf("recording the pushed images in the artifacts SBOM of %s: %w", version, err)
		}

		if err := d.impl.WriteVersionArtifactsBOM(sbom, version); err != nil {
			return fmt.Errorf("writing the artifacts SBOM of %s: %w", version, err)
		}

		// Stage local artifacts and write checksums
		if err := d.impl.StageLocalArtifacts(pushBuildOptions); err != nil {
			return fmt.Errorf("staging local artifacts: %w", err)
		}

		gcsPath := filepath.Join(
			d.options.Bucket(), release.StagePath, d.options.BuildVersion, version,
		)
		stageDir := versionGCSStageDir(buildDir, version)
		imagesDir := filepath.Join(buildDir, release.ImagesPath)

		if len(d.vexScans) > 0 {
			if err := d.impl.AddVEXDocuments(d.vexScans, version, stageDir); err != nil {
				logrus.Warnf("Staging the VEX documents of %s: %v", version, err)
			}

			// Only gcs-stage is published to dl.k8s.io. Keep image VEX at the
			// release-images root so ListBuildImages skips it.
			if err := d.impl.AddImageVEXDocuments(
				d.vexScans, imageSubjects, version, imagesDir,
			); err != nil {
				logrus.Warnf("Staging the image VEX documents of %s: %v", version, err)
			}
		}

		// Push gcs-stage to GCS
		if err := d.impl.PushReleaseArtifacts(
			pushBuildOptions,
			stageDir,
			filepath.Join(gcsPath, release.GCSStagePath, version),
		); err != nil {
			return fmt.Errorf("pushing release artifacts: %w", err)
		}

		// Push container release-images to GCS
		if err := d.impl.PushReleaseArtifacts(
			pushBuildOptions,
			imagesDir,
			filepath.Join(gcsPath, release.ImagesPath),
		); err != nil {
			return fmt.Errorf("pushing release artifacts: %w", err)
		}

		// Add artifacts to the attestation, this should get both release-images
		// and gcs-stage directories in one call.
		subjects, err = d.impl.GetOutputDirSubjects(
			d.options, buildDir, version,
		)
		if err != nil {
			return fmt.Errorf("adding provenance of release-images for version %s: %w", version, err)
		}

		statement.Subject = append(statement.Subject, subjects...)
	}

	// Staging is complete at this point, so record the build end time in
	// both statements, which describe the same build
	finished := timestamppb.Now()
	for _, st := range []*intoto.Statement{statement, imageStatement} {
		if err := setFinishedOn(st, finished); err != nil {
			return fmt.Errorf("recording the end of the build in the provenance: %w", err)
		}
	}

	if len(imageStatement.GetSubject()) == 0 {
		return errors.New("no container images were staged to attest")
	}

	// Push the attestation metadata file to the bucket
	if err := d.impl.PushAttestation(statement, d.options); err != nil {
		return fmt.Errorf("writing provenance metadata to disk: %w", err)
	}

	if err := d.impl.PushImageAttestation(imageStatement, d.options); err != nil {
		return fmt.Errorf("writing container image provenance metadata: %w", err)
	}

	// Delete the local source tarball
	if err := d.impl.DeleteLocalSourceTarball(pushBuildOptions, workspaceDir); err != nil {
		return fmt.Errorf("delete source tarball: %w", err)
	}

	args := ""
	if d.options.NoMock {
		args += " --nomock"
	}

	if d.options.ReleaseType != DefaultOptions().ReleaseType {
		args += " --type=" + d.options.ReleaseType
	}

	if d.options.ReleaseBranch != DefaultOptions().ReleaseBranch {
		args += " --branch=" + d.options.ReleaseBranch
	}

	args += " --build-version=" + d.options.BuildVersion

	logrus.Infof(
		"To release this staged build, run:\n\n$ krel release%s", args,
	)

	return nil
}

// GenerateAttestation creates a provenance attestation with its predicate
// preloaded with the current krel run information.
func (d *defaultStageImpl) GenerateAttestation(state *StageState, options *StageOptions) (attestation *intoto.Statement, err error) {
	// Build the external parameters as defined by the krel buildType:
	extParameters, err := protoToStruct(&buildtypev1.ExternalParameters{
		ReleaseType:   options.ReleaseType,
		ReleaseBranch: options.ReleaseBranch,
		BuildVersion:  options.BuildVersion,
		Nomock:        options.NoMock,
		EntryPoint:    "https://git.k8s.io/release/gcb/stage/cloudbuild.yaml",
	}, true)
	if err != nil {
		return nil, fmt.Errorf("building external parameters: %w", err)
	}

	// Resolve the sources the artifacts were built from:
	repo, err := git.OpenRepo(gitRoot)
	if err != nil {
		return nil, fmt.Errorf("opening repository to resolve the sources: %w", err)
	}

	sources, err := sourceDependencies(repo, state)
	if err != nil {
		return nil, err
	}

	// Create the predicate to populate it with the current
	// run metadata:
	predicate := &slsa.Provenance{
		BuildDefinition: &slsa.BuildDefinition{
			BuildType:            buildtypev1.BuildType,
			ExternalParameters:   extParameters,
			InternalParameters:   &structpb.Struct{},
			ResolvedDependencies: sources,
		},
		RunDetails: &slsa.RunDetails{
			Builder: &slsa.Builder{
				Id:                  release.StageProvenanceBuilder,
				Version:             map[string]string{},
				BuilderDependencies: []*intoto.ResourceDescriptor{},
			},
			Metadata: &slsa.BuildMetadata{
				InvocationId: os.Getenv("BUILD_ID"),
				StartedOn:    timestamppb.New(state.startTime.UTC()),
			},
			Byproducts: []*intoto.ResourceDescriptor{},
		},
	}

	predicateStruct, err := protoToStruct(predicate, false)
	if err != nil {
		return nil, err
	}

	return &intoto.Statement{
		Type:          intoto.StatementTypeUri,
		Subject:       []*intoto.ResourceDescriptor{},
		PredicateType: "https://slsa.dev/provenance/v1",
		Predicate:     predicateStruct,
	}, nil
}

// PushAttestation writes the provenance metadata to the staging location in
// the Google Cloud Bucket.
func (d *defaultStageImpl) PushAttestation(attestation *intoto.Statement, options *StageOptions) error {
	return d.pushStatement(attestation, options, release.ProvenanceFilename)
}

// PushImageAttestation writes the provenance metadata of the staged container
// images next to the provenance of the staged artifacts. The stage Cloud Build
// job signs it and attaches it to the images, see gcb/stage/cloudbuild.yaml.
func (d *defaultStageImpl) PushImageAttestation(attestation *intoto.Statement, options *StageOptions) error {
	return d.pushStatement(attestation, options, release.ImageProvenanceFilename)
}

// sourceDependencies returns the Kubernetes sources the artifacts were
// built from as resource descriptors. The artifacts of each version are
// built from the checkout of its release tag, so one descriptor per tag is
// returned, with the digest of the commit the tag points to.
func sourceDependencies(repo *git.Repo, state *StageState) ([]*intoto.ResourceDescriptor, error) {
	if state.versions == nil || len(state.versions.Ordered()) == 0 {
		return nil, errors.New("no release versions to resolve the sources from")
	}

	// Reference the repository the workspace was cloned from, which may be
	// a fork when running in mock mode.
	repoURI := "git+" + git.GetRepoURL(release.GetK8sOrg(), release.GetK8sRepo(), false)

	sources := []*intoto.ResourceDescriptor{}

	for _, version := range state.versions.Ordered() {
		commitSHA, err := repo.RevParseTag(version)
		if err != nil {
			return nil, fmt.Errorf("resolving commit of tag %s: %w", version, err)
		}

		sources = append(sources, &intoto.ResourceDescriptor{
			Uri: repoURI + "@refs/tags/" + version,
			Digest: map[string]string{
				intoto.AlgorithmSHA1.String():      commitSHA,
				intoto.AlgorithmGitCommit.String(): commitSHA,
			},
		})
	}

	return sources, nil
}

// protoToStruct converts a proto message into the generic proto struct.
// When emitDefaultValues is set, fields set to their default values are
// kept so that the resulting struct records the message in full.
func protoToStruct(msg proto.Message, emitDefaultValues bool) (*structpb.Struct, error) {
	data, err := protojson.MarshalOptions{EmitDefaultValues: emitDefaultValues}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshaling %T: %w", msg, err)
	}

	res := &structpb.Struct{}
	if err := protojson.Unmarshal(data, res); err != nil {
		return nil, fmt.Errorf("converting %T to struct: %w", msg, err)
	}

	return res, nil
}

// provenanceFromStruct parses the predicate struct of an in-toto statement back
// into the typed SLSA provenance predicate.
func provenanceFromStruct(predicate *structpb.Struct) (*slsa.Provenance, error) {
	data, err := protojson.Marshal(predicate)
	if err != nil {
		return nil, fmt.Errorf("marshaling provenance predicate struct: %w", err)
	}

	res := &slsa.Provenance{}
	if err := protojson.Unmarshal(data, res); err != nil {
		return nil, fmt.Errorf("parsing provenance predicate: %w", err)
	}

	return res, nil
}

// GetOutputDirSubjects reads the built artifacts and returns them
// as intoto subjects. All paths are translated to their final path in the bucket.
func (d *defaultStageImpl) GetOutputDirSubjects(
	options *StageOptions, path, version string,
) ([]*intoto.ResourceDescriptor, error) {
	return release.NewProvenanceReader(&release.ProvenanceReaderOptions{
		Bucket:       options.Bucket(),
		BuildVersion: options.BuildVersion,
		WorkspaceDir: workspaceDir,
	}).GetBuildSubjects(path, version)
}

// GetProvenanceSubjects returns artifacts as intoto subjects, normalized to
// the staging bucket location.
func (d *defaultStageImpl) GetProvenanceSubjects(
	options *StageOptions, path string,
) ([]*intoto.ResourceDescriptor, error) {
	return release.NewProvenanceReader(&release.ProvenanceReaderOptions{
		Bucket:       options.Bucket(),
		BuildVersion: options.BuildVersion,
		WorkspaceDir: workspaceDir,
	}).GetStagingSubjects(path)
}

// setFinishedOn records the end of the build in the provenance predicate of
// the statement.
func setFinishedOn(attestation *intoto.Statement, finished *timestamppb.Timestamp) error {
	predicate, err := provenanceFromStruct(attestation.GetPredicate())
	if err != nil {
		return err
	}

	if predicate.GetRunDetails() == nil {
		predicate.RunDetails = &slsa.RunDetails{}
	}

	if predicate.GetRunDetails().GetMetadata() == nil {
		predicate.RunDetails.Metadata = &slsa.BuildMetadata{}
	}

	predicate.RunDetails.Metadata.FinishedOn = finished

	attestation.Predicate, err = protoToStruct(predicate, false)

	return err
}

// pushStatement writes a provenance statement to fileName in the staging
// location in the Google Cloud Bucket.
func (d *defaultStageImpl) pushStatement(
	attestation *intoto.Statement, options *StageOptions, fileName string,
) (err error) {
	gcsPath := filepath.Join(options.Bucket(), release.StagePath, options.BuildVersion)

	// Create a temporary file:
	f, err := os.CreateTemp("", "provenance-")
	if err != nil {
		return fmt.Errorf("creating temp file for provenance metadata: %w", err)
	}
	defer f.Close()

	// Write the provenance statement to disk:
	jsonData, err := protojson.Marshal(attestation)
	if err != nil {
		return fmt.Errorf("marshaling provenance attestation: %w", err)
	}

	if _, err := f.Write(jsonData); err != nil {
		return fmt.Errorf("writing provenance attestation to disk: %w", err)
	}

	// Upload the metadata file to the staging bucket
	pushBuildOptions := &build.Options{
		Bucket:   options.Bucket(),
		AllowDup: true,
	}

	// Push the provenance file to GCS
	if err := d.PushReleaseArtifacts(pushBuildOptions, f.Name(), filepath.Join(gcsPath, fileName)); err != nil {
		return fmt.Errorf("pushing provenance manifest: %w", err)
	}

	return nil
}

// versionGCSStageDir matches the source of the gcs-stage PushReleaseArtifacts call.
func versionGCSStageDir(buildDir, version string) string {
	return filepath.Join(buildDir, release.GCSStagePath, version)
}

// writeVEXDocuments adds VEX files to an existing local staging directory.
func writeVEXDocuments(docs map[string][]byte, dir string) error {
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("checking VEX staging directory %s: %w", dir, err)
	}

	var errs []error

	for fileName, doc := range docs {
		if err := writeVEXDocument(dir, fileName, doc); err != nil {
			logrus.Warnf("Unable to stage VEX document %s: %v", fileName, err)
			errs = append(errs, fmt.Errorf("staging %s: %w", fileName, err))
		}
	}

	return errors.Join(errs...)
}

func writeVEXDocument(dir, fileName string, doc []byte) error {
	return writeVEXDocumentWith(dir, fileName, doc, os.WriteFile)
}

func writeVEXDocumentWith(dir, fileName string, doc []byte, writeFile func(string, []byte, os.FileMode) error) (err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolving VEX staging directory: %w", err)
	}

	parent := filepath.Dir(dir)
	if parent == dir {
		return fmt.Errorf("VEX staging directory %s has no parent for temporary files", dir)
	}

	// Keep the temporary file outside the upload tree but on the same
	// filesystem so the completed document can be published by rename.
	f, err := os.CreateTemp(parent, ".vex-*")
	if err != nil {
		return fmt.Errorf("creating temporary VEX file: %w", err)
	}

	defer func() {
		if err != nil {
			if removeErr := os.Remove(f.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("removing temporary VEX file: %w", removeErr))
			}
		}
	}()

	writeErr := writeFile(f.Name(), doc, 0o600)

	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("writing temporary VEX file: %w", errors.Join(writeErr, closeErr))
	}

	if closeErr != nil {
		return fmt.Errorf("closing temporary VEX file: %w", closeErr)
	}

	if err := os.Rename(f.Name(), filepath.Join(dir, fileName)); err != nil {
		return fmt.Errorf("publishing VEX file: %w", err)
	}

	return nil
}

// binaryVEXDocument assembles the VEX document of one built binary from the
// vulnerability scans of its source, and returns it with its file name.
func binaryVEXDocument(
	scans map[string][]byte,
	binary struct{ Path, Platform, Arch string },
) (doc []byte, fileName string, err error) {
	sourceName := binarySourceName(binary)

	scan, ok := scans[binary.Path]
	if !ok {
		return nil, "", fmt.Errorf("no vulnerability scan of %s", sourceName)
	}

	digest, err := fileDigest(binary.Path)
	if err != nil {
		return nil, "", fmt.Errorf("hashing %s: %w", binary.Path, err)
	}

	product, err := vex.BinaryProduct(digest)
	if err != nil {
		return nil, "", fmt.Errorf("building the product of %s: %w", binary.Path, err)
	}

	doc, err = vex.PatchDocument(scan, product)
	if err != nil {
		return nil, "", fmt.Errorf("patching the document of %s: %w", binary.Path, err)
	}

	return doc, fmt.Sprintf("%s%s-%s-%s.json",
		release.VEXFilenamePrefix, sourceName, binary.Platform, binary.Arch,
	), nil
}

// binarySourceName returns the executable name without the Windows suffix for VEX assembly.
func binarySourceName(binary struct{ Path, Platform, Arch string }) string {
	binaryName := filepath.Base(binary.Path)
	if binary.Platform == "windows" {
		return strings.TrimSuffix(binaryName, ".exe")
	}

	return binaryName
}

// imageSourceScans matches each architecture-specific image to its Linux
// binary, and each index to the scans of its member manifests. Subjects emits
// a member under both its arch-specific repository and its index repository.
func imageSourceScans(byPlatform map[[2]string][]byte, subjects []*intoto.ResourceDescriptor) map[string][][]byte {
	seen := map[string]bool{}

	type member struct{ repo, digest string }

	members := map[member]bool{}

	for _, subject := range subjects {
		repo := subject.GetName()
		if seen[repo] {
			members[member{repo, subject.GetDigest()[intoto.AlgorithmSHA256.String()]}] = true
		}

		seen[repo] = true
	}

	result := map[string][][]byte{}

	for _, subject := range subjects {
		repo := subject.GetName()

		name, arch := imageBinaryName(filepath.Base(repo))
		if arch == "" {
			continue
		}

		scan := byPlatform[[2]string{name, arch}]
		result[repo] = [][]byte{scan}

		index := strings.TrimSuffix(repo, "-"+arch)
		if members[member{index, subject.GetDigest()[intoto.AlgorithmSHA256.String()]}] {
			result[index] = append(result[index], scan)
		}
	}

	return result
}

// imageVEXDocument assembles the VEX document of an image from its matching
// scans (one per manifest), and returns it with its file name.
func imageVEXDocument(
	scans [][]byte, subject *intoto.ResourceDescriptor, isIndex bool,
) (doc []byte, fileName string, err error) {
	imageName := filepath.Base(subject.GetName())

	if len(scans) == 0 {
		return nil, "", fmt.Errorf("no vulnerability scan of %s", imageName)
	}

	// The digest of a subject is bare hex, the image reference needs its
	// algorithm, too.
	digest := subject.GetDigest()[intoto.AlgorithmSHA256.String()]

	ref, err := registryname.NewDigest(subject.GetName()+"@sha256:"+digest, registryname.StrictValidation)
	if err != nil {
		return nil, "", fmt.Errorf("%s is not an image: %w", subject.GetName(), err)
	}

	product, err := vex.ImageProduct(ref)
	if err != nil {
		return nil, "", fmt.Errorf("building the product of %s: %w", subject.GetName(), err)
	}

	if isIndex {
		doc, err = vex.PatchIndexDocument(scans, product)
	} else {
		doc, err = vex.PatchDocument(scans[0], product)
	}

	if err != nil {
		return nil, "", fmt.Errorf("patching the document of %s: %w", subject.GetName(), err)
	}

	return doc, fmt.Sprintf("%s%s.json", release.ImageVEXFilenamePrefix, imageName), nil
}

// imageArchitectures are the architecture suffixes of the repositories of
// the arch-specific container images, which are named <image>-<arch>.
var imageArchitectures = []string{"amd64", "arm", "arm64", "ppc64le", "s390x"}

// imageBinaryName returns the name of the binary an image repository is
// named after, stripping the architecture suffix of arch-specific images.
func imageBinaryName(imageName string) (name, arch string) {
	for _, arch := range imageArchitectures {
		if binaryName, ok := strings.CutSuffix(imageName, "-"+arch); ok {
			return binaryName, arch
		}
	}

	return imageName, ""
}

// fileDigest returns the SHA-256 digest of the file at path, hex encoded.
func fileDigest(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the path is a release build artifact selected by the staging process
	if err != nil {
		return "", err
	}
	defer f.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}
