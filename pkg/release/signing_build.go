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
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/google"
	slsa "github.com/in-toto/attestation/go/predicates/provenance/v1"
	intoto "github.com/in-toto/attestation/go/v1"
	sbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sirupsen/logrus"
	"google.golang.org/api/cloudbuild/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"sigs.k8s.io/release-sdk/object"

	"k8s.io/release/pkg/attestation"
)

const (
	// SigningBuildBuilder is the builder ID of the provenance the signing
	// build writes for a stage build.
	SigningBuildBuilder = "https://git.k8s.io/release/gcb/provenance"

	// SigningBuildType is the build type of that provenance, see
	// docs/krel/buildtypes/v2.
	SigningBuildType = "https://git.k8s.io/release/docs/krel/buildtypes/v2"

	// SigningBuildSigner is the service account that signs the provenance
	// of production stages.
	SigningBuildSigner = "krel-provenance@k8s-releng-prod.iam.gserviceaccount.com"

	// SigningBuildMockSigner is the service account that signs the
	// provenance of mock stages, which nothing trusts.
	SigningBuildMockSigner = "krel-provenance-mock@k8s-releng-prod.iam.gserviceaccount.com"

	// SigningBuildProvenanceFilename is the name of the provenance of the
	// staged files, next to ProvenanceFilename in the stage directory.
	SigningBuildProvenanceFilename = "provenance-v2.json"

	// SigningBuildImageProvenanceFilename is the name of the provenance of
	// the staged images, next to ImageProvenanceFilename.
	SigningBuildImageProvenanceFilename = "image-provenance-v2.json"

	// SigningBuildFinalProvenanceFilename is the name of the provenance of
	// the files of the release of a version, in the directory of the version
	// in the stage directory.
	SigningBuildFinalProvenanceFilename = "final-provenance-v2.json"

	// StageServiceAccount is the service account production stage builds run
	// as, from their trigger.
	StageServiceAccount = "krel-stage@k8s-release.iam.gserviceaccount.com"

	// MockStageServiceAccount is the service account mock stage builds run
	// as, from their trigger. Mock stages may build forks, so it can't write
	// the production bucket and registry.
	MockStageServiceAccount = "krel-stage-mock@k8s-release.iam.gserviceaccount.com"

	// stageBuildTag tags the Cloud Build jobs krel submits for a stage.
	stageBuildTag = "STAGE"

	// buildStatusSuccess is the status of a Cloud Build job or step that
	// succeeded.
	buildStatusSuccess = "SUCCESS"

	// StageCommitStepID is the ID of the first step of the stage trigger
	// config, which clones Kubernetes and writes the full commit of the build
	// version to $BUILDER_OUTPUT/output. Cloud Build keeps each step's output
	// in the build record by step index, and all other steps have to wait
	// for it, so they can't change it.
	StageCommitStepID = "kubernetes-commit"

	// stageEntryPoint is the Cloud Build configuration of a stage.
	stageEntryPoint = "https://git.k8s.io/release/gcb/stage/cloudbuild.yaml"

	// releaseSBOMFilename is the release SBOM of a version, which lists the
	// files of the release.
	releaseSBOMFilename = "kubernetes-release.spdx"
)

// SigningBuildOptions configures the signing build.
type SigningBuildOptions struct {
	// BuildID is the Cloud Build ID of the stage build.
	BuildID string

	// Project and Region are where the stage build ran.
	Project string
	Region  string

	// Signer is the service account the provenance is signed as, by
	// impersonating it.
	Signer string

	// StageTriggerID and MockStageTriggerID are the IDs of the Cloud Build
	// triggers of production and of mock stages: the production signer only
	// signs builds of the first, the mock signer only of the second.
	StageTriggerID     string
	MockStageTriggerID string

	// ScratchDirectory is where the staged artifacts are downloaded to.
	// Without one, they go to a new temporary directory that gets removed
	// afterwards.
	ScratchDirectory string

	// DryRun writes the unsigned statements to OutputDirectory and changes
	// nothing remote.
	DryRun          bool
	OutputDirectory string
}

// DefaultSigningBuildOptions returns the options for a production stage.
func DefaultSigningBuildOptions() *SigningBuildOptions {
	return &SigningBuildOptions{
		Project:         DefaultKubernetesStagingProject,
		Region:          "us-central1",
		Signer:          SigningBuildSigner,
		OutputDirectory: ".",
	}
}

// SigningBuild writes the provenance of a stage build from outside of it,
// for SLSA build level 3: it reads the record of the stage build from Cloud
// Build, computes the digests of the staged files and images itself and
// signs SLSA v1 provenance about them with its own builder and signer.
type SigningBuild struct {
	options *SigningBuildOptions
	impl    signingBuildImpl
}

// NewSigningBuild returns a signing build for the options.
func NewSigningBuild(opts *SigningBuildOptions) *SigningBuild {
	return &SigningBuild{options: opts, impl: &defaultSigningBuildImpl{}}
}

// SetImpl replaces the implementation, for testing.
func (s *SigningBuild) SetImpl(impl signingBuildImpl) {
	s.impl = impl
}

//counterfeiter:generate . signingBuildImpl
//nolint:interfacebloat // large interface is by design
type signingBuildImpl interface {
	GetBuild(ctx context.Context, project, region, id string) (*cloudbuild.Build, error)
	DownloadStage(gcsPath, dir string) error
	FileSubjects(bucket, buildVersion, stageDir string, versions []string) ([]*intoto.ResourceDescriptor, error)
	ImageSubjects(registry, version, buildDir string) ([]*intoto.ResourceDescriptor, error)
	FinalSubjects(sbom, bucket, version string) ([]*intoto.ResourceDescriptor, error)
	StagedObjects(ctx context.Context, gcsPath string) (map[string]StagedObject, error)
	ImageUploads(ctx context.Context, repository string) (map[string]time.Time, error)
	ReadObject(gcsPath string) ([]byte, error)
	VerifyProvenance(data []byte, signer, builder string) ([]byte, error)
	Sign(signer string, paths []string) (map[string][]byte, error)
	Attach(registry, gcsPath string, bundle []byte) (int, error)
	WriteObject(gcsPath string, data []byte) error
}

// StagedObject is the metadata of an object in the stage directory.
type StagedObject struct {
	Created time.Time
	Updated time.Time
}

// stageBuild is what the signing build takes from the record of a stage.
type stageBuild struct {
	started       time.Time
	finished      time.Time
	buildVersion  string
	bucket        string
	registry      string
	releaseType   string
	releaseBranch string
	nomock        bool

	// k8sCommit is the Kubernetes commit the first step of the stage
	// recorded, see StageCommitStepID, empty for stages without that step.
	k8sCommit string
}

// gcsPath returns the gs:// path of the stage directory.
func (s *stageBuild) gcsPath() string {
	return object.GcsPrefix + path.Join(s.bucket, StagePath, s.buildVersion)
}

// Run writes the provenance of the stage build: it checks the stage build,
// collects the subjects from what it staged, builds and writes the
// statements about them and publishes those.
func (s *SigningBuild) Run(ctx context.Context) error {
	build, stage, err := s.checkStage(ctx)
	if err != nil {
		return err
	}

	predicate, err := signingBuildPredicate(build, stage)
	if err != nil {
		return err
	}

	scratch, cleanup, err := s.scratchDirectory(stage)
	if err != nil {
		return err
	}
	defer cleanup()

	subjects, err := s.collectSubjects(ctx, stage, scratch)
	if err != nil {
		return err
	}

	statements, err := buildStatements(stage, subjects, predicate)
	if err != nil {
		return err
	}

	dir := s.options.OutputDirectory
	if !s.options.DryRun {
		dir = filepath.Join(scratch, "statements-"+s.options.BuildID)
	}

	if err := writeStatements(dir, statements); err != nil {
		return err
	}

	if s.options.DryRun {
		logrus.Infof(
			"Dry run: wrote %d statements to %s about %d files and %d images, nothing was signed",
			len(statements), dir, len(subjects.files), len(subjects.images),
		)

		return nil
	}

	existing, err := s.existingBundles(statements)
	if err != nil {
		return err
	}

	if err := s.publish(stage.registry, dir, statements, existing); err != nil {
		return fmt.Errorf("publishing the provenance: %w", err)
	}

	return nil
}

// checkStage reads the record of the stage build and checks that the signer
// signs it: a successful build of the signer's stage trigger, of its kind of
// stage, that staged to its bucket and registry.
func (s *SigningBuild) checkStage(ctx context.Context) (*cloudbuild.Build, *stageBuild, error) {
	build, err := s.impl.GetBuild(ctx, s.options.Project, s.options.Region, s.options.BuildID)
	if err != nil {
		return nil, nil, fmt.Errorf("reading stage build %s: %w", s.options.BuildID, err)
	}

	triggerID, account := s.options.StageTriggerID, StageServiceAccount
	if s.options.Signer == SigningBuildMockSigner {
		triggerID, account = s.options.MockStageTriggerID, MockStageServiceAccount
	}

	stage, err := parseStageBuild(build, triggerID, account)
	if err != nil {
		return nil, nil, fmt.Errorf("stage build %s: %w", s.options.BuildID, err)
	}

	// krel stage picks its bucket and registry from --nomock, not from the
	// substitutions the locations are checked against below, so each signer
	// also only signs its kind of stage. The provenance of a mock stage must
	// not be trusted, and the mock signer must not sign a nomock stage.
	if s.options.Signer == SigningBuildSigner && !stage.nomock {
		return nil, nil, fmt.Errorf("stage build %s is a mock stage, which %s does not sign", s.options.BuildID, SigningBuildSigner)
	}

	if s.options.Signer == SigningBuildMockSigner && stage.nomock {
		return nil, nil, fmt.Errorf("stage build %s is a nomock stage, which %s does not sign", s.options.BuildID, SigningBuildMockSigner)
	}

	if err := checkSignerLocations(s.options.Signer, stage); err != nil {
		return nil, nil, fmt.Errorf("stage build %s: %w", s.options.BuildID, err)
	}

	return build, stage, nil
}

// scratchDirectory returns the directory to download the stage to and a
// function that removes what is left of it afterwards. Without a
// ScratchDirectory it is a new temporary directory. In a given one, the
// directory of the stage gets cleared first, so that the files of an earlier
// run don't mix with the ones in the bucket.
func (s *SigningBuild) scratchDirectory(stage *stageBuild) (dir string, cleanup func(), err error) {
	if s.options.ScratchDirectory == "" {
		dir, err := os.MkdirTemp("", "krel-provenance-")
		if err != nil {
			return "", nil, fmt.Errorf("creating the scratch directory: %w", err)
		}

		return dir, func() {
			if err := os.RemoveAll(dir); err != nil {
				logrus.Warnf("Removing the scratch directory %s: %v", dir, err)
			}
		}, nil
	}

	stageDir := filepath.Join(s.options.ScratchDirectory, stage.buildVersion)
	if err := os.RemoveAll(stageDir); err != nil {
		return "", nil, fmt.Errorf("clearing %s: %w", stageDir, err)
	}

	return s.options.ScratchDirectory, func() {}, nil
}

// stageSubjects are the subjects of the statements about a stage.
type stageSubjects struct {
	// files are the staged files, images the staged images of all versions.
	files  []*intoto.ResourceDescriptor
	images []*intoto.ResourceDescriptor

	// versions are the staged versions, finals the files of the release of
	// each of them.
	versions []string
	finals   map[string][]*intoto.ResourceDescriptor
}

// collectSubjects downloads what the stage build staged, computes the
// digests of the staged files and images and checks that they were written
// while the stage build ran.
func (s *SigningBuild) collectSubjects(ctx context.Context, stage *stageBuild, scratch string) (*stageSubjects, error) {
	stagePath := stage.gcsPath()
	if err := s.impl.DownloadStage(stagePath+"/", scratch); err != nil {
		return nil, fmt.Errorf("downloading the staged artifacts: %w", err)
	}

	stageDir := filepath.Join(scratch, stage.buildVersion)

	versions, err := stageVersions(stageDir)
	if err != nil {
		return nil, err
	}

	// Once the signing build ran, the stage directory holds its bundles as
	// well, so a rerun downloads them too. They never become subjects, which
	// would fail the check of the staged files below: the readers only take
	// the source tarball and the release-images/ and gcs-stage/ directories
	// of each version, and the bundles are next to those.
	files, err := s.impl.FileSubjects(stage.bucket, stage.buildVersion, stageDir, versions)
	if err != nil {
		return nil, fmt.Errorf("reading the staged files: %w", err)
	}

	files = slices.DeleteFunc(slices.Clone(files), isReleaseSignature)

	// Listed after the download: any write to a staged object after the
	// stage build, also one before the download, gives the current
	// generation a later time.
	objects, err := s.impl.StagedObjects(ctx, stagePath+"/")
	if err != nil {
		return nil, fmt.Errorf("listing the staged files: %w", err)
	}

	if err := checkStagedFiles(files, objects, stage); err != nil {
		return nil, err
	}

	subjects := &stageSubjects{
		files:    files,
		images:   []*intoto.ResourceDescriptor{},
		versions: versions,
		finals:   map[string][]*intoto.ResourceDescriptor{},
	}

	for _, version := range versions {
		images, err := s.impl.ImageSubjects(stage.registry, version, filepath.Join(stageDir, version))
		if err != nil {
			return nil, fmt.Errorf("reading the staged images of %s: %w", version, err)
		}

		if err := s.checkStagedImages(ctx, images, stage); err != nil {
			return nil, err
		}

		subjects.images = append(subjects.images, images...)

		final, err := s.impl.FinalSubjects(
			filepath.Join(stageDir, version, GCSStagePath, version, releaseSBOMFilename), stage.bucket, version,
		)
		if err != nil {
			return nil, fmt.Errorf("reading the release files of %s: %w", version, err)
		}

		if err := checkFinalSubjects(final, files, stage, version); err != nil {
			return nil, err
		}

		// Only the SHA-256 digest got compared to the staged file, so the
		// final provenance names only that one.
		subjects.finals[version] = sha256Subjects(final)
	}

	return subjects, nil
}

// namedStatement is a statement of the signing build, with the name of its
// local file and the gs:// path of its bundle.
type namedStatement struct {
	name      string
	remote    string
	attach    bool
	statement *intoto.Statement
}

// localPath returns the path of the statement in dir.
func (st *namedStatement) localPath(dir string) string {
	return filepath.Join(dir, st.name)
}

// buildStatements returns the statements about the staged files, the staged
// images, which get attached to them, and the files of the release of each
// version.
func buildStatements(stage *stageBuild, subjects *stageSubjects, predicate *structpb.Struct) ([]*namedStatement, error) {
	stagePath := stage.gcsPath()
	statements := make([]*namedStatement, 0, 2+len(subjects.versions))

	statements = append(statements,
		&namedStatement{
			name:      SigningBuildProvenanceFilename,
			remote:    stagePath + "/" + SigningBuildProvenanceFilename,
			statement: provenanceStatement(subjects.files, predicate),
		},
		&namedStatement{
			name:      SigningBuildImageProvenanceFilename,
			remote:    stagePath + "/" + SigningBuildImageProvenanceFilename,
			attach:    true,
			statement: provenanceStatement(subjects.images, predicate),
		},
	)

	for _, version := range subjects.versions {
		statements = append(statements, &namedStatement{
			name:      version + "-" + SigningBuildFinalProvenanceFilename,
			remote:    stagePath + "/" + version + "/" + SigningBuildFinalProvenanceFilename,
			statement: provenanceStatement(subjects.finals[version], predicate),
		})
	}

	for _, st := range statements {
		if err := st.statement.Validate(); err != nil {
			return nil, fmt.Errorf("checking %s: %w", st.name, err)
		}
	}

	return statements, nil
}

// provenanceStatement returns the SLSA v1 provenance statement about the
// subjects.
func provenanceStatement(subjects []*intoto.ResourceDescriptor, predicate *structpb.Struct) *intoto.Statement {
	return &intoto.Statement{
		Type:          intoto.StatementTypeUri,
		Subject:       subjects,
		PredicateType: "https://slsa.dev/provenance/v1",
		Predicate:     predicate,
	}
}

// writeStatements writes the statements into dir.
func writeStatements(dir string, statements []*namedStatement) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}

	for _, st := range statements {
		data, err := protojson.Marshal(st.statement)
		if err != nil {
			return fmt.Errorf("serializing %s: %w", st.name, err)
		}

		if err := os.WriteFile(st.localPath(dir), data, 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", st.localPath(dir), err)
		}
	}

	return nil
}

// existingBundles returns the bundles to keep, by the gs:// path of their
// statement. A bundle that exists already, verifies as the signer's and
// holds the same statement is kept, so that a rerun for the same stage build
// signs nothing again; anything else is signed and replaced.
func (s *SigningBuild) existingBundles(statements []*namedStatement) (map[string][]byte, error) {
	existing := map[string][]byte{}

	for _, st := range statements {
		data, err := s.impl.ReadObject(st.remote)

		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, fmt.Errorf("reading %s: %w", st.remote, err)
		case s.keeps(data, st):
			logrus.Infof("Keeping %s, it holds the same signed statement", st.remote)

			existing[st.remote] = data
		default:
			logrus.Infof("Signing %s again, the existing bundle doesn't hold this signed statement", st.remote)
		}
	}

	return existing, nil
}

// keeps returns whether the existing bundle verifies as the signer's and
// holds the statement.
func (s *SigningBuild) keeps(existing []byte, st *namedStatement) bool {
	payload, err := s.impl.VerifyProvenance(existing, s.options.Signer, SigningBuildBuilder)
	if err != nil {
		logrus.Infof("Existing bundle at %s doesn't verify: %v", st.remote, err)

		return false
	}

	signed := &intoto.Statement{}
	if err := protojson.Unmarshal(payload, signed); err != nil {
		return false
	}

	return proto.Equal(signed, st.statement)
}

// publish signs the statements in dir that have no bundle to keep, attaches
// the bundles of the statements to attach to their images below the
// registry, and only then writes the new bundles, so that every bundle in
// the bucket is attached as well: a rerun keeps it and attaching it again
// adds nothing. If writing a bundle fails after it got attached, a rerun
// signs a new one and attaches it as a second referrer next to the first,
// which is harmless since both verify.
func (s *SigningBuild) publish(registry, dir string, statements []*namedStatement, existing map[string][]byte) error {
	bundles := maps.Clone(existing)
	toSign := []string{}

	for _, st := range statements {
		if _, ok := existing[st.remote]; !ok {
			toSign = append(toSign, st.localPath(dir))
		}
	}

	if len(toSign) > 0 {
		signed, err := s.impl.Sign(s.options.Signer, toSign)
		if err != nil {
			return fmt.Errorf("signing: %w", err)
		}

		for _, st := range statements {
			if _, ok := existing[st.remote]; ok {
				continue
			}

			bundle, ok := signed[st.localPath(dir)]
			if !ok {
				return fmt.Errorf("signing gave no bundle for %s", st.name)
			}

			bundles[st.remote] = bundle
		}
	}

	for _, st := range statements {
		if !st.attach {
			continue
		}

		attached, err := s.impl.Attach(registry, st.remote, bundles[st.remote])
		if err != nil {
			return fmt.Errorf("attaching %s to its images: %w", st.remote, err)
		}

		logrus.Infof("Attached %s to %d image(s)", st.remote, attached)
	}

	for _, st := range statements {
		if _, ok := existing[st.remote]; ok {
			continue
		}

		if err := s.impl.WriteObject(st.remote, bundles[st.remote]); err != nil {
			return fmt.Errorf("writing %s: %w", st.remote, err)
		}

		logrus.Infof("Wrote %s", st.remote)
	}

	return nil
}

// parseStageBuild checks that the build is a successful stage, run by the
// stage trigger with the ID triggerID as the service account in account,
// and reads what the signing build needs from its record. Cloud Build
// announces every build of the project, also the ones release managers
// submit by hand, which must not get signed provenance.
func parseStageBuild(build *cloudbuild.Build, triggerID, account string) (stage *stageBuild, err error) {
	if build.Status != buildStatusSuccess {
		return nil, fmt.Errorf("its status is %s, not SUCCESS", build.Status)
	}

	if triggerID == "" {
		return nil, errors.New("no stage trigger ID is set to check it against")
	}

	if build.BuildTriggerId != triggerID {
		return nil, fmt.Errorf("it was started by trigger %q, not by the stage trigger %s", build.BuildTriggerId, triggerID)
	}

	if ranAs := serviceAccountEmail(build.ServiceAccount); ranAs != account {
		return nil, fmt.Errorf("it ran as %q, not as %s", ranAs, account)
	}

	if !slices.Contains(build.Tags, stageBuildTag) {
		return nil, fmt.Errorf("it has no %s tag, so it is not a stage build", stageBuildTag)
	}

	if !slices.ContainsFunc(build.Steps, isKrelStageStep) {
		return nil, errors.New("none of its steps runs krel stage")
	}

	subs := build.Substitutions
	stage = &stageBuild{
		buildVersion:  subs["_BUILDVERSION"],
		registry:      subs["_STAGE_REGISTRY"],
		releaseType:   subs["_TYPE"],
		releaseBranch: subs["_RELEASE_BRANCH"],
		nomock:        stageStepNomock(build.Steps),
	}

	bucket, ok := strings.CutPrefix(subs["_STAGE_BUCKET"], object.GcsPrefix)
	if !ok || bucket == "" || strings.Contains(bucket, "/") {
		return nil, fmt.Errorf("its stage bucket %q is not a gs:// bucket", subs["_STAGE_BUCKET"])
	}

	stage.bucket = bucket

	if stage.started, err = time.Parse(time.RFC3339Nano, build.StartTime); err != nil {
		return nil, fmt.Errorf("parsing its start time: %w", err)
	}

	if stage.finished, err = time.Parse(time.RFC3339Nano, build.FinishTime); err != nil {
		return nil, fmt.Errorf("parsing its finish time: %w", err)
	}

	for _, sub := range []struct{ key, value string }{
		{"_BUILDVERSION", stage.buildVersion},
		{"_STAGE_REGISTRY", stage.registry},
		{"_TYPE", stage.releaseType},
		{"_RELEASE_BRANCH", stage.releaseBranch},
	} {
		if sub.value == "" {
			return nil, fmt.Errorf("it has no %s substitution", sub.key)
		}
	}

	if strings.Contains(stage.buildVersion, "/") || strings.Contains(stage.buildVersion, "..") {
		return nil, fmt.Errorf("its build version %q is not one", stage.buildVersion)
	}

	if stage.k8sCommit, err = stageKubernetesCommit(build, stage.buildVersion); err != nil {
		return nil, err
	}

	return stage, nil
}

// stageKubernetesCommit returns the Kubernetes commit the first step of the
// stage build recorded as its output, if it is the step StageCommitStepID.
// The commit has to be the one of the build version, which krel stage builds,
// so that a moving ref can't record another one. Only the stage trigger's
// fixed config runs that step, it has to succeed, and every other step has to
// wait for it, so nothing of the stage can change the commit it records.
func stageKubernetesCommit(build *cloudbuild.Build, buildVersion string) (string, error) {
	if len(build.Steps) == 0 || build.Steps[0].Id != StageCommitStepID {
		return "", nil
	}

	// krel stage only builds the commit of the build version from
	// kubernetes/kubernetes. A fork's branch tip gets built instead, so its
	// stages keep only the ref.
	if kubernetesURL(build) != fmt.Sprintf("https://github.com/%s/%s", DefaultK8sOrg, DefaultK8sRepo) {
		return "", nil
	}

	if status := build.Steps[0].Status; status != buildStatusSuccess {
		return "", fmt.Errorf("its %s step has status %q, not SUCCESS", StageCommitStepID, status)
	}

	if err := checkStepsWaitForFirst(build.Steps); err != nil {
		return "", err
	}

	var outputs []string
	if build.Results != nil {
		outputs = build.Results.BuildStepOutputs
	}

	if len(outputs) == 0 || outputs[0] == "" {
		return "", fmt.Errorf("its %s step recorded no commit", StageCommitStepID)
	}

	output, err := base64.StdEncoding.DecodeString(outputs[0])
	if err != nil {
		return "", fmt.Errorf("decoding the output of its %s step: %w", StageCommitStepID, err)
	}

	commit := strings.TrimSpace(string(output))
	if !fullCommit.MatchString(commit) {
		return "", fmt.Errorf("its %s step recorded %q, not a full commit", StageCommitStepID, commit)
	}

	if !commitOfBuildVersion(commit, buildVersion) {
		return "", fmt.Errorf("its %s step recorded commit %s, not the one of build version %s", StageCommitStepID, commit, buildVersion)
	}

	// Kubernetes as the Cloud Build source would be another record of the
	// commit, which has to agree.
	if source := kubernetesSourceCommit(build); source != "" && source != commit {
		return "", fmt.Errorf(
			"its %s step recorded commit %s, its Kubernetes source is at %s", StageCommitStepID, commit, source,
		)
	}

	return commit, nil
}

// kubernetesURL returns the URL of the Kubernetes repository a stage build
// checks out: the one of _K8S_ORG and _K8S_REPO, or kubernetes/kubernetes
// like krel stage without them.
func kubernetesURL(build *cloudbuild.Build) string {
	org, repo := build.Substitutions["_K8S_ORG"], build.Substitutions["_K8S_REPO"]
	if org == "" {
		org = DefaultK8sOrg
	}

	if repo == "" {
		repo = DefaultK8sRepo
	}

	return fmt.Sprintf("https://github.com/%s/%s", org, repo)
}

// kubernetesSourceCommit returns the commit Cloud Build checked out as the
// source of the stage build, if that is the Kubernetes repository. A
// trigger's source is otherwise the repository of its config, which is not
// Kubernetes.
func kubernetesSourceCommit(build *cloudbuild.Build) string {
	src := build.SourceProvenance
	if src == nil || src.ResolvedGitSource == nil ||
		strings.TrimSuffix(src.ResolvedGitSource.Url, ".git") != kubernetesURL(build) ||
		!fullCommit.MatchString(src.ResolvedGitSource.Revision) {
		return ""
	}

	return src.ResolvedGitSource.Revision
}

// commitOfBuildVersion returns whether commit is the one of buildVersion,
// whose suffix after the "+" is an abbreviated commit.
func commitOfBuildVersion(commit, buildVersion string) bool {
	_, hash, ok := strings.Cut(buildVersion, "+")

	return ok && len(hash) >= 7 && strings.HasPrefix(commit, hash)
}

// checkStepsWaitForFirst checks that every step after the first one waits
// for it, directly or through other steps: a step without waitFor waits for
// all steps before it, one with "-" starts with the build.
func checkStepsWaitForFirst(steps []*cloudbuild.BuildStep) error {
	index := make(map[string]int, len(steps))
	for i, step := range steps {
		if step.Id != "" {
			index[step.Id] = i
		}
	}

	waits := make([]bool, len(steps))
	waits[0] = true

	for i := 1; i < len(steps); i++ {
		if len(steps[i].WaitFor) == 0 {
			// All steps before it, including the first.
			waits[i] = true

			continue
		}

		// "-" starts the step with the build, also next to IDs.
		for _, id := range steps[i].WaitFor {
			if id == "-" {
				waits[i] = false

				break
			}

			if j, ok := index[id]; ok && j < i && waits[j] {
				waits[i] = true
			}
		}

		if !waits[i] {
			return fmt.Errorf("its step %d doesn't wait for its %s step", i, StageCommitStepID)
		}
	}

	return nil
}

// serviceAccountEmail returns the email of a service account given as email
// or as projects/<project>/serviceAccounts/<email>.
func serviceAccountEmail(account string) string {
	if _, email, ok := strings.Cut(account, "/serviceAccounts/"); ok {
		return email
	}

	return account
}

// stageStepNomock returns whether the krel stage step ran with --nomock, which
// decides the bucket and registry it staged to. The record holds the
// arguments with the substitutions applied.
func stageStepNomock(steps []*cloudbuild.BuildStep) bool {
	for _, step := range steps {
		if isKrelStageStep(step) {
			return slices.Contains(step.Args, "--nomock") || slices.Contains(step.Args, "--nomock=true")
		}
	}

	return false
}

// isKrelStageStep returns whether a build step runs krel stage.
func isKrelStageStep(step *cloudbuild.BuildStep) bool {
	return len(step.Args) >= 2 && filepath.Base(step.Args[0]) == "krel" && step.Args[1] == "stage"
}

// stageVersions returns the versions a stage directory holds artifacts of.
func stageVersions(stageDir string) ([]string, error) {
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return nil, fmt.Errorf("reading the stage directory: %w", err)
	}

	versions := []string{}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		if _, err := os.Stat(filepath.Join(stageDir, entry.Name(), GCSStagePath)); err == nil {
			versions = append(versions, entry.Name())
		}
	}

	if len(versions) == 0 {
		return nil, fmt.Errorf("no staged versions in %s", stageDir)
	}

	return versions, nil
}

// checkFinalSubjects checks that every file of the release of the version
// is a staged file with the same SHA-256 digest, so that the final
// provenance is about digests the signing build computed itself, not only
// the ones the release SBOM of the stage claims.
func checkFinalSubjects(final, files []*intoto.ResourceDescriptor, stage *stageBuild, version string) error {
	staged := make(map[string]string, len(files))
	for _, file := range files {
		staged[file.GetName()] = file.GetDigest()[intoto.AlgorithmSHA256.String()]
	}

	releasePrefix := object.GcsPrefix + path.Join(stage.bucket, "release", version) + "/"
	stagePrefix := stage.gcsPath() + "/" + path.Join(version, GCSStagePath, version) + "/"

	for _, subject := range final {
		file, ok := strings.CutPrefix(subject.GetName(), releasePrefix)
		if !ok {
			return fmt.Errorf("release file %s of %s is not in %s", subject.GetName(), version, releasePrefix)
		}

		digest, ok := staged[stagePrefix+file]
		if !ok {
			return fmt.Errorf("release file %s of %s is not staged", file, version)
		}

		if want := subject.GetDigest()[intoto.AlgorithmSHA256.String()]; want == "" || want != digest {
			return fmt.Errorf("release file %s of %s has SHA-256 %q in the release SBOM, but the staged file %s", file, version, want, digest)
		}
	}

	return nil
}

// sha256Subjects returns copies of the subjects with only their SHA-256
// digest.
func sha256Subjects(subjects []*intoto.ResourceDescriptor) []*intoto.ResourceDescriptor {
	res := make([]*intoto.ResourceDescriptor, 0, len(subjects))

	for _, subject := range subjects {
		trimmed := proto.CloneOf(subject)
		trimmed.Digest = map[string]string{
			intoto.AlgorithmSHA256.String(): subject.GetDigest()[intoto.AlgorithmSHA256.String()],
		}

		res = append(res, trimmed)
	}

	return res
}

// signerLocations are the bucket and registry each signer signs the stage of.
// They are fixed, not taken from the stage build, whose substitutions release
// managers set: otherwise a mock stage could get the provenance of the mock
// signer attached to production images, or the production signer could sign
// files in the public mock bucket.
var signerLocations = map[string]struct{ bucket, registry string }{
	SigningBuildSigner:     {bucket: ProductionBucket, registry: GCRIOPathStaging},
	SigningBuildMockSigner: {bucket: TestBucket, registry: GCRIOPathMock},
}

// checkSignerLocations checks that the stage build staged to the bucket and
// registry of the signer.
func checkSignerLocations(signer string, stage *stageBuild) error {
	want, ok := signerLocations[signer]
	if !ok {
		return fmt.Errorf("%s is neither the production nor the mock signer", signer)
	}

	if stage.bucket != want.bucket {
		return fmt.Errorf("it staged to bucket %s, but %s only signs stages in %s", stage.bucket, signer, want.bucket)
	}

	if stage.registry != want.registry {
		return fmt.Errorf("it staged to registry %s, but %s only signs stages in %s", stage.registry, signer, want.registry)
	}

	return nil
}

// isReleaseSignature reports whether a staged file is a signature or
// certificate krel sign blobs adds to the stage directory during the release,
// after the stage build, which the stage provenance doesn't name either.
func isReleaseSignature(file *intoto.ResourceDescriptor) bool {
	return strings.HasSuffix(file.GetName(), ".sig") || strings.HasSuffix(file.GetName(), ".cert")
}

// inStageWindow reports whether t is within the run of the stage build. The
// times come from Cloud Build, GCS and the registry, with their own clocks
// and precision, hence the second of slack.
func inStageWindow(t time.Time, stage *stageBuild) bool {
	return !t.Before(stage.started.Truncate(time.Second)) && !t.After(stage.finished.Add(time.Second))
}

// checkStagedFiles checks that every staged file was written while the stage
// build ran and not changed since, from the metadata of the objects: someone
// who can write the stage directory could replace a file after the stage
// build, and the provenance would vouch for it. Replacing the content moves
// Created, a change of the metadata alone only Updated. That fails as well:
// nothing changes the metadata of staged files after the stage, and some of
// it, like Content-Encoding, changes what a download returns.
func checkStagedFiles(files []*intoto.ResourceDescriptor, objects map[string]StagedObject, stage *stageBuild) error {
	for _, file := range files {
		obj, ok := objects[file.GetName()]
		if !ok {
			return fmt.Errorf("staged file %s is not in the bucket", file.GetName())
		}

		if !inStageWindow(obj.Created, stage) || !inStageWindow(obj.Updated, stage) {
			return fmt.Errorf(
				"staged file %s was written at %s and updated at %s, outside of the stage build from %s to %s",
				file.GetName(), obj.Created.Format(time.RFC3339), obj.Updated.Format(time.RFC3339),
				stage.started.Format(time.RFC3339), stage.finished.Format(time.RFC3339),
			)
		}
	}

	return nil
}

// checkStagedImages checks that every image the stage tags resolved to was
// uploaded to its repository while the stage build ran: a tag moved to
// another image afterwards, a new one or an older one, fails.
func (s *SigningBuild) checkStagedImages(ctx context.Context, images []*intoto.ResourceDescriptor, stage *stageBuild) error {
	uploads := map[string]map[string]time.Time{}

	for _, image := range images {
		repo := image.GetName()

		if _, ok := uploads[repo]; !ok {
			repoUploads, err := s.impl.ImageUploads(ctx, repo)
			if err != nil {
				return fmt.Errorf("listing the images of %s: %w", repo, err)
			}

			uploads[repo] = repoUploads
		}

		digest := "sha256:" + image.GetDigest()[intoto.AlgorithmSHA256.String()]

		uploaded, ok := uploads[repo][digest]
		if !ok {
			return fmt.Errorf("staged image %s@%s is not in its repository", repo, digest)
		}

		if !inStageWindow(uploaded, stage) {
			return fmt.Errorf(
				"staged image %s@%s was uploaded at %s, outside of the stage build from %s to %s",
				repo, digest, uploaded.Format(time.RFC3339),
				stage.started.Format(time.RFC3339), stage.finished.Format(time.RFC3339),
			)
		}
	}

	return nil
}

// gitCommitDigest is the digest algorithm of git commits in SLSA provenance.
const gitCommitDigest = "gitCommit"

// fullCommit matches a full git commit hash.
var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// signingBuildPredicate returns the SLSA v1 provenance predicate of the stage
// build, from its Cloud Build record.
func signingBuildPredicate(build *cloudbuild.Build, stage *stageBuild) (*structpb.Struct, error) {
	steps := make([]any, 0, len(build.Steps))
	for _, step := range build.Steps {
		args := make([]any, 0, len(step.Args))
		for _, arg := range step.Args {
			args = append(args, arg)
		}

		waitFor := make([]any, 0, len(step.WaitFor))
		for _, id := range step.WaitFor {
			waitFor = append(waitFor, id)
		}

		steps = append(steps, map[string]any{
			"id": step.Id, "name": step.Name, "entrypoint": step.Entrypoint, "args": args,
			"waitFor": waitFor, "script": step.Script,
		})
	}

	// The provenance is public, so it leaves out who submitted the stage.
	substitutions := map[string]any{}

	for _, key := range slices.Sorted(maps.Keys(build.Substitutions)) {
		if key != "_GCP_USER_TAG" {
			substitutions[key] = build.Substitutions[key]
		}
	}

	external, err := structpb.NewStruct(map[string]any{
		"releaseType":   stage.releaseType,
		"releaseBranch": stage.releaseBranch,
		"buildVersion":  stage.buildVersion,
		"nomock":        stage.nomock,
		"entryPoint":    stageEntryPoint,
		"substitutions": substitutions,
		"steps":         steps,
	})
	if err != nil {
		return nil, fmt.Errorf("recording the parameters of the stage build: %w", err)
	}

	internal, err := structpb.NewStruct(map[string]any{"project": build.ProjectId})
	if err != nil {
		return nil, fmt.Errorf("recording the project of the stage build: %w", err)
	}

	predicate := &slsa.Provenance{
		BuildDefinition: &slsa.BuildDefinition{
			BuildType:            SigningBuildType,
			ExternalParameters:   external,
			InternalParameters:   internal,
			ResolvedDependencies: resolvedDependencies(build, stage.k8sCommit),
		},
		RunDetails: &slsa.RunDetails{
			Builder: &slsa.Builder{Id: SigningBuildBuilder},
			Metadata: &slsa.BuildMetadata{
				InvocationId: build.Id,
				StartedOn:    timestamppb.New(stage.started),
				FinishedOn:   timestamppb.New(stage.finished),
			},
		},
	}

	data, err := protojson.Marshal(predicate)
	if err != nil {
		return nil, fmt.Errorf("serializing the provenance predicate: %w", err)
	}

	res := &structpb.Struct{}
	if err := protojson.Unmarshal(data, res); err != nil {
		return nil, fmt.Errorf("converting the provenance predicate: %w", err)
	}

	return res, nil
}

// resolvedDependencies returns the dependencies of the stage build its record
// names: Kubernetes at the commit Cloud Build checked out as source or the
// first step recorded, k8sCommit, the kubernetes/release ref krel came from
// and the images of the steps, by digest.
func resolvedDependencies(build *cloudbuild.Build, k8sCommit string) []*intoto.ResourceDescriptor {
	deps := []*intoto.ResourceDescriptor{}

	subs := build.Substitutions

	// Kubernetes, from the Cloud Build source if that is the Kubernetes
	// repository, which records the commit, or from the commit the first
	// step of the stage recorded, or else from the repository and ref the
	// stage checked out. It always comes first, where the verification of
	// the provenance takes the source from.
	{
		url := kubernetesURL(build)

		if source := kubernetesSourceCommit(build); source != "" {
			deps = append(deps, &intoto.ResourceDescriptor{
				Uri:    "git+" + url,
				Digest: map[string]string{gitCommitDigest: source},
			})
		} else if ref := subs["_K8S_REF"]; k8sCommit != "" && (ref == "" || ref == DefaultK8sRef) {
			deps = append(deps, &intoto.ResourceDescriptor{
				Uri:    "git+" + url,
				Digest: map[string]string{gitCommitDigest: k8sCommit},
			})
		} else {
			dep := &intoto.ResourceDescriptor{Uri: "git+" + url}
			if ref := subs["_K8S_REF"]; ref != "" {
				dep.Uri += "@" + ref
			}

			if fullCommit.MatchString(subs["_K8S_REF"]) {
				dep.Digest = map[string]string{gitCommitDigest: subs["_K8S_REF"]}
			} else {
				logrus.Warn("The stage build records no Kubernetes commit, only the ref it checked out")
			}

			deps = append(deps, dep)
		}
	}

	if org, repo, ref := subs["_TOOL_ORG"], subs["_TOOL_REPO"], subs["_TOOL_REF"]; org != "" && repo != "" && ref != "" {
		dep := &intoto.ResourceDescriptor{Uri: fmt.Sprintf("git+https://github.com/%s/%s@%s", org, repo, ref)}
		if fullCommit.MatchString(ref) {
			dep.Digest = map[string]string{gitCommitDigest: ref}
		}

		deps = append(deps, dep)
	}

	var images []string
	if build.Results != nil {
		images = build.Results.BuildStepImages
	}

	seen := map[string]bool{}

	for i, step := range build.Steps {
		if i >= len(images) {
			break
		}

		digest, ok := strings.CutPrefix(images[i], "sha256:")
		if !ok || seen[step.Name+digest] {
			continue
		}

		seen[step.Name+digest] = true
		deps = append(deps, &intoto.ResourceDescriptor{
			Name:   step.Name,
			Digest: map[string]string{intoto.AlgorithmSHA256.String(): digest},
		})
	}

	return deps
}

type defaultSigningBuildImpl struct{}

func (*defaultSigningBuildImpl) GetBuild(ctx context.Context, project, region, id string) (*cloudbuild.Build, error) {
	service, err := cloudbuild.NewService(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating the Cloud Build client: %w", err)
	}

	build, err := service.Projects.Locations.Builds.Get(
		fmt.Sprintf("projects/%s/locations/%s/builds/%s", project, region, id),
	).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("getting the build: %w", err)
	}

	return build, nil
}

func (*defaultSigningBuildImpl) DownloadStage(gcsPath, dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}

	objStore := object.NewGCS()
	objStore.WithConcurrent(true)
	objStore.WithRecursive(true)

	logrus.Infof("Downloading %s to %s", gcsPath, dir)

	return objStore.CopyToLocal(gcsPath, dir) //nolint:wrapcheck // wrapped by the caller
}

// FileSubjects returns the staged files the provenance of a stage names: the
// source tarball and the staged files and image tarballs of each version.
func (*defaultSigningBuildImpl) FileSubjects(
	bucket, buildVersion, stageDir string, versions []string,
) ([]*intoto.ResourceDescriptor, error) {
	reader := NewProvenanceReader(&ProvenanceReaderOptions{
		Bucket: bucket, BuildVersion: buildVersion, WorkspaceDir: stageDir,
	})

	subjects, err := reader.GetStagingSubjects(filepath.Join(stageDir, SourcesTar))
	if err != nil {
		return nil, err
	}

	for _, version := range versions {
		versionSubjects, err := reader.GetBuildSubjects(filepath.Join(stageDir, version), version)
		if err != nil {
			return nil, err
		}

		subjects = append(subjects, versionSubjects...)
	}

	return subjects, nil
}

func (*defaultSigningBuildImpl) ImageSubjects(registry, version, buildDir string) ([]*intoto.ResourceDescriptor, error) {
	return NewImages().Subjects(registry, version, buildDir)
}

func (*defaultSigningBuildImpl) FinalSubjects(sbom, bucket, version string) ([]*intoto.ResourceDescriptor, error) {
	return finalSubjects(sbom, bucket, version)
}

// StagedObjects lists the objects below gcsPath, by their gs:// path.
func (*defaultSigningBuildImpl) StagedObjects(ctx context.Context, gcsPath string) (map[string]StagedObject, error) {
	bucket, prefix, ok := strings.Cut(strings.TrimPrefix(gcsPath, object.GcsPrefix), "/")
	if !ok || bucket == "" {
		return nil, fmt.Errorf("%s is not a path in a bucket", gcsPath)
	}

	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating the GCS client: %w", err)
	}
	defer client.Close()

	query := &storage.Query{Prefix: prefix}
	if err := query.SetAttrSelection([]string{"Name", "Created", "Updated"}); err != nil {
		return nil, fmt.Errorf("selecting the object attributes: %w", err)
	}

	objects := map[string]StagedObject{}
	it := client.Bucket(bucket).Objects(ctx, query)

	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", gcsPath, err)
		}

		objects[object.GcsPrefix+bucket+"/"+attrs.Name] = StagedObject{Created: attrs.Created, Updated: attrs.Updated}
	}

	return objects, nil
}

// ImageUploads returns when each manifest of the repository was uploaded, by
// digest, from the Google registry API.
func (*defaultSigningBuildImpl) ImageUploads(ctx context.Context, repository string) (map[string]time.Time, error) {
	repo, err := name.NewRepository(repository)
	if err != nil {
		return nil, fmt.Errorf("parsing repository %s: %w", repository, err)
	}

	tags, err := google.List(repo, google.WithContext(ctx), google.WithAuthFromKeychain(google.Keychain))
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", repository, err)
	}

	uploads := make(map[string]time.Time, len(tags.Manifests))
	for digest, info := range tags.Manifests {
		uploads[digest] = info.Uploaded
	}

	return uploads, nil
}

func (*defaultSigningBuildImpl) ReadObject(gcsPath string) ([]byte, error) {
	objStore := object.NewGCS()

	exists, err := objStore.PathExists(gcsPath)
	if err != nil {
		return nil, fmt.Errorf("checking %s: %w", gcsPath, err)
	}

	if !exists {
		return nil, os.ErrNotExist
	}

	dir, err := os.MkdirTemp("", "krel-provenance-")
	if err != nil {
		return nil, fmt.Errorf("creating a temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)

	local := filepath.Join(dir, path.Base(gcsPath))
	if err := objStore.CopyToLocal(gcsPath, local); err != nil {
		return nil, fmt.Errorf("downloading %s: %w", gcsPath, err)
	}

	return os.ReadFile(local) //nolint:gosec,wrapcheck // a file this function created
}

func (*defaultSigningBuildImpl) VerifyProvenance(data []byte, signer, builder string) ([]byte, error) {
	return verifyProvenanceBundle(data, nil, "sigstore::https://accounts.google.com::"+signer, builder, "")
}

// Sign signs the statements in the files as the signer, by impersonating
// it, and returns their serialized bundles by path.
func (*defaultSigningBuildImpl) Sign(signer string, paths []string) (map[string][]byte, error) {
	opts := attestation.DefaultSignerOptions()
	opts.ImpersonateServiceAccount = signer
	sgnr := attestation.NewSigner(opts)

	results, err := sgnr.SignFiles(paths)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}

	bundles := make(map[string][]byte, len(results))

	for _, result := range results {
		var data bytes.Buffer
		if err := sgnr.WriteBundle(result.Bundle, &data); err != nil {
			return nil, fmt.Errorf("serializing the bundle of %s: %w", result.Path, err)
		}

		bundles[result.Path] = data.Bytes()
	}

	return bundles, nil
}

// Attach attaches the serialized bundle at gcsPath to the images below the
// registry its statement is about. Only this bundle counts as attached
// already: anyone who can write to the registry could attach another one
// with the same statement.
func (*defaultSigningBuildImpl) Attach(registry, gcsPath string, bundle []byte) (int, error) {
	bndl := &sbundle.Bundle{}
	if err := bndl.UnmarshalJSON(bundle); err != nil {
		return 0, fmt.Errorf("parsing the bundle of %s: %w", gcsPath, err)
	}

	attacher := attestation.NewAttacher(&attestation.AttacherOptions{Repository: registry, ExactBundle: true})

	return attacher.AttachToImages(&attestation.SignedStatement{Path: gcsPath, Bundle: bndl}, bundle) //nolint:wrapcheck // wrapped by the caller
}

// WriteObject writes the data to gcsPath, replacing the object if it exists.
func (*defaultSigningBuildImpl) WriteObject(gcsPath string, data []byte) error {
	dir, err := os.MkdirTemp("", "krel-provenance-")
	if err != nil {
		return fmt.Errorf("creating a temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)

	local := filepath.Join(dir, path.Base(gcsPath))
	if err := os.WriteFile(local, data, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", local, err)
	}

	return object.NewGCS().CopyToRemote(local, gcsPath) //nolint:wrapcheck // wrapped by the caller
}
