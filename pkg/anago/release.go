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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blang/semver/v4"
	"github.com/sirupsen/logrus"

	"sigs.k8s.io/release-sdk/git"
	"sigs.k8s.io/release-sdk/object"
	"sigs.k8s.io/release-utils/helpers"
	"sigs.k8s.io/release-utils/log"

	"k8s.io/release/pkg/announce"
	"k8s.io/release/pkg/announce/github"
	"k8s.io/release/pkg/attestation"
	"k8s.io/release/pkg/build"
	"k8s.io/release/pkg/gcp/gcb"
	"k8s.io/release/pkg/release"
)

// releaseClient is a client for release a previously staged release.
//
//counterfeiter:generate . releaseClient
//nolint:interfacebloat // large interface is by design
type releaseClient interface {
	// Submit can be used to submit a Google Cloud Build (GCB) job.
	Submit(stream bool) error

	// InitState initializes the default internal state.
	InitState()

	// InitLogFile sets up the log file target.
	InitLogFile() error

	// Validate if the provided `ReleaseOptions` are correctly set.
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
	// state. This means that the staged sources will be downloaded from the
	// bucket which should contain a copy of the repository.
	PrepareWorkspace() error

	// CheckProvenance downloads the artifacts from the staging bucket
	// and verifies them against the provenance metadata.
	CheckProvenance() error

	// PushArtifacts pushes the generated artifacts to the release bucket and
	// Google Container Registry for the specified release `versions`.
	PushArtifacts() error

	// PushGitObjects pushes the new tags and branches to the repository remote
	// on GitHub.
	PushGitObjects() error

	// CreateAnnouncement creates the release announcement mail and update the
	// GitHub release page to contain the artifacts and their checksums.
	CreateAnnouncement() error

	// UpdateGitHubPage updates the GitHub release page to with the source code
	// and release information.
	UpdateGitHubPage() error
}

// DefaultRelease is the default staging implementation used in production.
type DefaultRelease struct {
	impl    releaseImpl
	options *ReleaseOptions
	state   *ReleaseState
}

// NewDefaultRelease creates a new defaultRelease instance.
func NewDefaultRelease(options *ReleaseOptions) *DefaultRelease {
	return &DefaultRelease{&defaultReleaseImpl{}, options, nil}
}

// SetImpl can be used to set the internal release implementation.
func (d *DefaultRelease) SetImpl(impl releaseImpl) {
	d.impl = impl
}

// SetState fixes the current state. Mainly used for passing
// arbitrary values during testing.
func (d *DefaultRelease) SetState(state *ReleaseState) {
	d.state = state
}

// defaultReleaseImpl is the default internal release client implementation.
type defaultReleaseImpl struct {
	// newProvenanceSigner returns the signer of the final provenance
	// attestations, attestation.NewSigner if nil.
	newProvenanceSigner func(*attestation.SignerOptions) provenanceSigner
}

// provenanceSigner signs statements in place, see attestation.Signer.
type provenanceSigner interface {
	SignFilesInPlace(paths []string) ([]*attestation.SignedStatement, error)
}

// releaseImpl is the implementation of the release client.
//
//counterfeiter:generate . releaseImpl
//nolint:interfacebloat // large interface is by design
type releaseImpl interface {
	Submit(options *gcb.Options) error
	ToFile(fileName string) error
	CheckPrerequisites() error
	BranchNeedsCreation(
		branch, releaseType string, buildVersion semver.Version,
	) (bool, error)
	PrepareWorkspaceRelease(buildVersion, bucket string) error
	GenerateReleaseVersion(
		releaseType, version, branch string, branchFromMaster bool,
	) (*release.Versions, error)
	CheckReleaseBucket(options *build.Options) error
	CopyStagedFromGCS(
		options *build.Options, stagedBucket, buildVersion string,
	) error
	ValidateImages(registry, version, buildPath string) error
	PublishVersion(
		buildType, version, buildDir, bucket, gcsRoot string,
		versionMarkers []string,
		privateBucket, fast bool,
	) error
	CreateAnnouncement(
		options *announce.Options,
	) error
	UpdateGitHubPage(options *github.Options) error
	PushTags(pusher *release.GitObjectPusher, tagList []string) error
	PushBranches(pusher *release.GitObjectPusher, branchList []string) error
	PushMainBranch(pusher *release.GitObjectPusher) error
	NewGitPusher(opts *release.GitObjectPusherOptions) (*release.GitObjectPusher, error)
	NormalizePath(store object.Store, pathParts ...string) (string, error)
	CopyToRemote(store object.Store, src, gcsPath string) error
	PublishReleaseNotesIndex(
		gcsIndexRootPath, gcsReleaseNotesPath, version string,
	) error
	CreatePubBotBranchIssue(string) error
	CheckStageProvenance(string, string, *release.Versions) error
	SignProvenance(account string, versions []string, required bool) error
}

func (d *defaultReleaseImpl) Submit(options *gcb.Options) error {
	return gcb.New(options).Submit()
}

func (d *defaultReleaseImpl) ToFile(fileName string) error {
	return log.ToFile(fileName)
}

func (d *defaultReleaseImpl) CheckPrerequisites() error {
	return release.NewPrerequisitesChecker().Run(workspaceDir)
}

func (d *defaultReleaseImpl) BranchNeedsCreation(
	branch, releaseType string, buildVersion semver.Version,
) (bool, error) {
	return release.NewBranchChecker().NeedsCreation(
		branch, releaseType, buildVersion,
	)
}

func (d *defaultReleaseImpl) PrepareWorkspaceRelease(
	buildVersion, bucket string,
) error {
	if err := release.PrepareWorkspaceRelease(
		gitRoot, buildVersion, bucket,
	); err != nil {
		return err
	}

	return os.Chdir(gitRoot)
}

func (d *defaultReleaseImpl) GenerateReleaseVersion(
	releaseType, version, branch string, branchFromMaster bool,
) (*release.Versions, error) {
	return release.GenerateReleaseVersion(
		releaseType, version, branch, branchFromMaster,
	)
}

func (d *defaultReleaseImpl) CheckReleaseBucket(
	options *build.Options,
) error {
	return build.NewInstance(options).CheckReleaseBucket()
}

func (d *defaultReleaseImpl) CopyStagedFromGCS(
	options *build.Options, stagedBucket, buildVersion string,
) error {
	return build.NewInstance(options).
		CopyStagedFromGCS(stagedBucket, buildVersion)
}

func (d *defaultReleaseImpl) ValidateImages(
	registry, version, buildPath string,
) error {
	return release.NewImages().Validate(registry, version, buildPath)
}

func (d *defaultReleaseImpl) PublishVersion(
	buildType, version, buildDir, bucket, gcsRoot string, //nolint: gocritic
	versionMarkers []string, //nolint: gocritic
	privateBucket, fast bool, //nolint: gocritic
) error {
	return release.
		NewPublisher().
		PublishVersion("release", version, buildDir, bucket, gcsRoot, nil, false, false)
}

func (d *DefaultRelease) Submit(stream bool) error {
	options := gcb.NewDefaultOptions()
	options.Stream = stream
	options.Release = true
	options.NoMock = d.options.NoMock
	options.Branch = d.options.ReleaseBranch
	options.ReleaseType = d.options.ReleaseType
	options.BuildVersion = d.options.BuildVersion

	return d.impl.Submit(options)
}

func (d *DefaultRelease) InitState() {
	d.state = &ReleaseState{DefaultState()}
}

func (d *DefaultRelease) InitLogFile() error {
	logrus.SetFormatter(
		&logrus.TextFormatter{FullTimestamp: true, ForceColors: true},
	)

	logFile := filepath.Join(os.TempDir(), "release.log")
	if err := d.impl.ToFile(logFile); err != nil {
		return fmt.Errorf("setup log file: %w", err)
	}

	d.state.logFile = logFile
	logrus.Infof("Additionally logging to file %s", d.state.logFile)

	return nil
}

func (d *defaultReleaseImpl) CreateAnnouncement(options *announce.Options) error {
	// Create the announcement
	return announce.NewAnnounce(options).CreateForRelease()
}

func (d *defaultReleaseImpl) UpdateGitHubPage(options *github.Options) error {
	return github.NewGitHub(options).UpdateGitHubPage()
}

func (d *defaultReleaseImpl) PushTags(
	pusher *release.GitObjectPusher, tagList []string,
) error {
	return pusher.PushTags(tagList)
}

func (d *defaultReleaseImpl) PushBranches(
	pusher *release.GitObjectPusher, branchList []string,
) error {
	return pusher.PushBranches(branchList)
}

func (d *defaultReleaseImpl) PushMainBranch(pusher *release.GitObjectPusher) error {
	if err := pusher.PushMain(); err != nil {
		return fmt.Errorf("pushing changes in main branch: %w", err)
	}

	return nil
}

func (d *defaultReleaseImpl) NormalizePath(
	store object.Store, pathParts ...string,
) (string, error) {
	return store.NormalizePath(pathParts...)
}

func (d *defaultReleaseImpl) CopyToRemote(
	store object.Store, src, gcsPath string,
) error {
	return store.CopyToRemote(src, gcsPath)
}

func (d *defaultReleaseImpl) PublishReleaseNotesIndex(
	gcsIndexRootPath, gcsReleaseNotesPath, version string,
) error {
	return release.NewPublisher().PublishReleaseNotesIndex(
		gcsIndexRootPath, gcsReleaseNotesPath, version,
	)
}

func (d *defaultReleaseImpl) CreatePubBotBranchIssue(branchName string) error {
	return release.CreatePubBotBranchIssue(branchName)
}

// NewGitPusher returns a new instance of the git pusher to reuse.
func (d *defaultReleaseImpl) NewGitPusher(
	opts *release.GitObjectPusherOptions,
) (pusher *release.GitObjectPusher, err error) {
	pusher, err = release.NewGitPusher(opts)
	if err != nil {
		return nil, fmt.Errorf("creating new git object pusher: %w", err)
	}

	return pusher, nil
}

func (d *DefaultRelease) ValidateOptions() error {
	if err := d.options.Validate(d.state.State); err != nil {
		return fmt.Errorf("validating options: %w", err)
	}

	return nil
}

func (d *DefaultRelease) CheckPrerequisites() error {
	return d.impl.CheckPrerequisites()
}

func (d *DefaultRelease) CheckReleaseBranchState() error {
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

func (d *DefaultRelease) GenerateReleaseVersion() error {
	versions, err := d.impl.GenerateReleaseVersion(
		d.options.ReleaseType,
		d.options.BuildVersion,
		d.options.ReleaseBranch,
		d.state.createReleaseBranch,
	)
	if err != nil {
		return fmt.Errorf("generating versions for release: %w", err)
	}
	// Set the versions object in the state
	d.state.versions = versions

	return nil
}

func (d *DefaultRelease) PrepareWorkspace() error {
	if err := d.impl.PrepareWorkspaceRelease(
		d.options.BuildVersion, d.options.Bucket(),
	); err != nil {
		return fmt.Errorf("prepare workspace: %w", err)
	}

	return nil
}

func (d *DefaultRelease) PushArtifacts() error {
	const gcsRoot = "release"

	// Sign the final provenance before anything gets published, so that a
	// release never publishes it unsigned.
	if err := d.impl.SignProvenance(d.options.SigningAccount, d.state.versions.Ordered(), d.options.NoMock); err != nil {
		return fmt.Errorf("signing provenance attestations: %w", err)
	}

	for _, version := range d.state.versions.Ordered() {
		logrus.Infof("Pushing artifacts for version %s", version)
		buildDir := filepath.Join(
			gitRoot, fmt.Sprintf("%s-%s", release.BuildDir, version),
		)
		bucket := d.options.Bucket()
		containerRegistry := d.options.ContainerRegistry()

		pushBuildOptions := &build.Options{
			Bucket:                     bucket,
			BuildDir:                   buildDir,
			Registry:                   containerRegistry,
			Version:                    version,
			AllowDup:                   true,
			ValidateRemoteImageDigests: true,
		}
		if err := d.impl.CheckReleaseBucket(pushBuildOptions); err != nil {
			return fmt.Errorf("check release bucket access: %w", err)
		}

		if err := d.impl.CopyStagedFromGCS(
			pushBuildOptions, bucket, d.options.BuildVersion,
		); err != nil {
			return fmt.Errorf("copy staged from GCS: %w", err)
		}

		// In an official nomock release, we want to ensure that container
		// images have been promoted from staging to production, so we do the
		// image manifest validation against production instead of staging.
		targetRegistry := containerRegistry
		if targetRegistry == release.GCRIOPathStaging {
			targetRegistry = release.GCRIOPathProd
		}

		// Image promotion has been done on nomock stage, verify that the
		// images are available.
		if err := d.impl.ValidateImages(
			targetRegistry, version, buildDir,
		); err != nil {
			return fmt.Errorf("validate container images: %w", err)
		}

		if err := d.impl.PublishVersion(
			"release", version, buildDir, bucket, gcsRoot, nil, false, false,
		); err != nil {
			return fmt.Errorf("publish release: %w", err)
		}
	}

	logrus.Info("Publishing release notes JSON and announcement")

	objStore := object.NewGCS()
	objStore.SetOptions(objStore.WithNoClobber(false))

	gcsReleaseRootPath, err := d.impl.NormalizePath(
		objStore, d.options.Bucket(), gcsRoot,
	)
	if err != nil {
		return fmt.Errorf("get GCS release root path: %w", err)
	}

	gcsReleaseNotesPath := gcsReleaseRootPath + fmt.Sprintf(
		"/%s/release-notes.json", d.state.versions.Prime(),
	)

	for from, to := range map[string]string{
		releaseNotesJSONFile: gcsReleaseNotesPath,
		announcementHTMLFile: gcsReleaseRootPath + fmt.Sprintf("/%s/%s", d.state.versions.Prime(), announce.AnnouncementFile),
	} {
		if err := d.impl.CopyToRemote(
			objStore,
			from,
			to,
		); err != nil {
			return fmt.Errorf("copy file notes to bucket: %w", err)
		}
	}

	for _, version := range d.state.versions.Ordered() {
		if err := d.impl.CopyToRemote(
			objStore,
			filepath.Join(os.TempDir(), fmt.Sprintf("provenance-%s.json", version)),
			gcsReleaseRootPath+fmt.Sprintf(
				"/%s/provenance.json", version,
			),
		); err != nil {
			return fmt.Errorf("copying provenance data to release bucket: %w", err)
		}

		// The final provenance of the signing build of SLSA build level 3,
		// signed already, if CheckProvenance verified one.
		v2 := release.SigningBuildFinalProvenancePath(version)
		if _, err := os.Stat(v2); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("checking the provenance of the signing build for %s: %w", version, err)
		}

		if err := d.impl.CopyToRemote(
			objStore, v2,
			gcsReleaseRootPath+fmt.Sprintf("/%s/%s", version, release.ReleaseSigningBuildProvenanceFilename),
		); err != nil {
			return fmt.Errorf("copying the provenance of the signing build to the release bucket: %w", err)
		}
	}

	logrus.Info("Publishing updated release notes index")

	if err := d.impl.PublishReleaseNotesIndex(
		gcsReleaseRootPath, gcsReleaseNotesPath, d.state.versions.Prime(),
	); err != nil {
		return fmt.Errorf("publish release notes index: %w", err)
	}

	return nil
}

// PushGitObjects uploads to the remote repository the release's tags and branches.
// Internally, this function calls the release implementation's PushTags,
// PushBranches and PushMainBranch methods.
func (d *DefaultRelease) PushGitObjects() error {
	// Build the git object pusher
	pusher, err := d.impl.NewGitPusher(
		&release.GitObjectPusherOptions{
			DryRun: !d.options.NoMock,
			// MaxRetries: options.maxRetries,
			RepoPath: gitRoot,
		})
	if err != nil {
		return fmt.Errorf("getting git pusher from the release implementation: %w", err)
	}

	// The list of tags to be pushed to the remote repository.
	// These come from the versions object created during
	// GenerateReleaseVersion()
	if err := d.impl.PushTags(pusher, d.state.versions.Ordered()); err != nil {
		return fmt.Errorf("pushing release tags: %w", err)
	}

	// Determine which branches have to be pushed, except main
	// which gets pushed at the end by itself
	branchList := []string{}
	if d.options.ReleaseBranch != git.DefaultBranch {
		branchList = append(branchList, d.options.ReleaseBranch)
	}

	// Call the release imprementation PushBranches() method
	if err := d.impl.PushBranches(pusher, branchList); err != nil {
		return fmt.Errorf("pushing branches to the remote repository: %w", err)
	}

	// For files created on master with new branches and
	// for $CHANGELOG_FILEPATH, update the main branch
	if err := d.impl.PushMainBranch(pusher); err != nil {
		return fmt.Errorf("pushing changes in main branch: %w", err)
	}

	logrus.Infof(
		"Git objects push complete (%d branches, %d tags & main branch)",
		len(d.state.versions.Ordered()), len(branchList),
	)

	return nil
}

// CreateAnnouncement creates the announcement.html file.
func (d *DefaultRelease) CreateAnnouncement() error {
	// Build the announcement options set
	announceOpts := announce.NewOptions()

	// Workdir is where the announce files will be saved
	announceOpts.WithWorkDir(filepath.Join(workspaceDir, "src"))

	// Get a semver from the prime tag
	primeSemver, err := helpers.TagStringToSemver(d.state.versions.Prime())
	if err != nil {
		return fmt.Errorf("parsing prime version into semver: %w", err)
	}

	// The main tag we are releasing
	announceOpts.WithTag(d.state.versions.Prime())

	// Path to the changelog in the k/k repo (used to build a link to it)
	announceOpts.WithChangelogPath(
		fmt.Sprintf("CHANGELOG/CHANGELOG-%d.%d.md", primeSemver.Major, primeSemver.Minor),
	)

	// Pass the file path as a string to the announcement options
	announceOpts.WithChangelogFile(releaseNotesHTMLFile)

	// Run the announcement creation
	if err := d.impl.CreateAnnouncement(announceOpts); err != nil {
		return fmt.Errorf("creating the announcement: %w", err)
	}

	// Check if we are releasing the initial rc release (eg 1.20.0-rc.0),
	// and we are working on a release-M.m branch
	if primeSemver.Patch == 0 &&
		len(primeSemver.Pre) == 2 &&
		primeSemver.Pre[0].String() == "rc" &&
		primeSemver.Pre[1].VersionNum == 0 &&
		d.options.ReleaseBranch != git.DefaultBranch {
		if d.options.NoMock {
			// Create the publishing bot issue
			if err := d.impl.CreatePubBotBranchIssue(d.options.ReleaseBranch); err != nil {
				// If it fails, log the error, but do not treat it
				// as fatal to avoid breaking the release process:
				logrus.Warn("Failed to create Publishing Bot Issue")
				logrus.Error(err)
			}
		} else {
			logrus.Info("Not creating publishing bot issue in mock release")
		}
	}

	args := ""
	if d.options.NoMock {
		args += " --nomock"
	}

	args += " --tag=" + d.state.versions.Prime()

	logrus.Infof(
		"To announce this release, run:\n\n$ krel announce send%s", args,
	)

	return nil
}

// UpdateGitHubPage Update the GitHub release page, uploading the
// source code.
func (d *DefaultRelease) UpdateGitHubPage() error {
	// URL to the changelog:
	changelogURL := fmt.Sprintf(
		"https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-%d.%d.md",
		d.state.semverBuildVersion.Major,
		d.state.semverBuildVersion.Minor,
	)

	// Build the options set for the GitHub page
	ghPageOpts := &github.Options{
		Tag:                   d.state.versions.Prime(),
		NoMock:                d.options.NoMock,
		UpdateIfReleaseExists: true,
		Name:                  d.state.versions.Prime(),
		Draft:                 false,
		Owner:                 git.DefaultGithubOrg,
		Repo:                  git.DefaultGithubRepo,
		// PageTemplate: ,     // If we use a custom template, define it here
		Substitutions: map[string]string{
			"intro": "See [kubernetes-announce@](https://groups.google.com/forum/#!forum/kubernetes-announce). " +
				fmt.Sprintf("Additional binary downloads are linked in the [CHANGELOG](%s).", changelogURL),
			"changelog": changelogURL,
		},
	}
	// Update the release page (or simply output it during mock)
	if err := d.impl.UpdateGitHubPage(ghPageOpts); err != nil {
		return fmt.Errorf("updating GitHub release page: %w", err)
	}

	return nil
}

// CheckProvenance verifies the artifacts staged in the release bucket
// by verifying the provenance metadata generated during the stage run, and
// the provenance of the signing build of SLSA build level 3 if there is one.
// A failure fails official releases (--nomock). Mock releases only warn when
// the stage provenance is unsigned, like the one of a local stage, or when
// they run from a fork, which older stage runs didn't record as their
// source. A signed stage provenance that doesn't verify fails them too, and
// so does a provenance of the signing build that doesn't verify.
func (d *DefaultRelease) CheckProvenance() error {
	// PushArtifacts publishes the final provenance of the signing build it
	// finds, so none of an earlier run may stay, also when a mock release
	// goes on without checking the provenance.
	for _, version := range d.state.versions.Ordered() {
		if err := os.Remove(release.SigningBuildFinalProvenancePath(version)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing an earlier provenance of the signing build: %w", err)
		}
	}

	err := d.impl.CheckStageProvenance(d.options.Bucket(), d.options.BuildVersion, d.state.versions)
	if err == nil || d.options.NoMock {
		return err
	}

	if signingBuildErr := new(release.SigningBuildProvenanceError); errors.As(err, &signingBuildErr) {
		return err
	}

	if errors.Is(err, release.ErrStageProvenanceUnsigned) || release.StageFromFork() {
		logrus.Warnf("Unable to check provenance attestation of the mock release: %v", err)

		return nil
	}

	return err
}

// SignProvenance signs the final provenance attestations of the versions in
// place, like the stage run signs its provenance, as the given account, which
// the release job also impersonates to sign the artifacts. When the final
// attestations are required, which they are for official releases, a
// version without one fails, so that the release doesn't publish it without
// provenance; otherwise it is skipped with a warning, like mock releases only
// warn when the stage provenance doesn't check.
func (d *defaultReleaseImpl) SignProvenance(account string, versions []string, required bool) error {
	paths := make([]string, 0, len(versions))

	for _, version := range versions {
		path := filepath.Join(os.TempDir(), fmt.Sprintf("provenance-%s.json", version))

		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) && !required {
			logrus.Warnf("No provenance attestation for %s to sign", version)

			continue
		} else if err != nil {
			return fmt.Errorf("checking provenance attestation for %s: %w", version, err)
		}

		paths = append(paths, path)
	}

	if len(paths) == 0 {
		return nil
	}

	if account == "" {
		return errors.New("no account to sign the provenance attestations as, see --signing-account")
	}

	opts := attestation.DefaultSignerOptions()
	opts.ImpersonateServiceAccount = account

	newSigner := d.newProvenanceSigner
	if newSigner == nil {
		newSigner = func(opts *attestation.SignerOptions) provenanceSigner {
			return attestation.NewSigner(opts)
		}
	}

	if _, err := newSigner(opts).SignFilesInPlace(paths); err != nil {
		return fmt.Errorf("signing %s in place: %w", strings.Join(paths, ", "), err)
	}

	return nil
}

func (d *defaultReleaseImpl) CheckStageProvenance(bucket, buildVersion string, versions *release.Versions) error {
	checker := release.NewProvenanceChecker(&release.ProvenanceCheckerOptions{
		ScratchDirectory: filepath.Join(workspaceDir, "provenance-workdir"),
		StageBucket:      bucket,
	})

	if err := checker.CheckStageProvenance(buildVersion); err != nil {
		return fmt.Errorf("checking provenance of staged artifacts: %w", err)
	}

	// Write the final, end-user attestations
	if err := checker.GenerateFinalAttestation(buildVersion, versions); err != nil {
		return fmt.Errorf("generating final SLSA attestations: %w", err)
	}

	// The provenance of the signing build of SLSA build level 3, next to the
	// one of level 1, which stays required. During the transition, a release
	// goes on without it, but not with one that doesn't verify.
	if err := checker.CheckSigningBuildProvenance(context.Background(), buildVersion, versions); err != nil {
		if errors.Is(err, release.ErrNoSigningBuildProvenance) {
			logrus.Warnf("Releasing without the provenance of SLSA build level 3: %v", err)

			return nil
		}

		return fmt.Errorf("checking the provenance of the signing build: %w", err)
	}

	return nil
}
