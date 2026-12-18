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
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	plattestation "github.com/policylabs/attestation"
	"github.com/sirupsen/logrus"
	"google.golang.org/api/cloudbuild/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"sigs.k8s.io/release-sdk/object"
)

// ReleaseSigningBuildProvenanceFilename is the name krel release publishes
// the final provenance of the signing build of SLSA build level 3 as, in the
// release directory of a version next to provenance.json, which stays the
// one of level 1 until that is retired.
const ReleaseSigningBuildProvenanceFilename = "provenance-v2.json"

// ErrNoSigningBuildProvenance is returned when there is no complete
// provenance of the signing build for a stage: the stage didn't run from a
// stage trigger, or the signing build didn't finish in time.
var ErrNoSigningBuildProvenance = errors.New("no complete provenance of the signing build")

// SigningBuildProvenanceError is a provenance of the signing build that
// doesn't verify, which fails mock releases too, unlike a stage provenance
// that doesn't verify in some cases.
type SigningBuildProvenanceError struct {
	Err error
}

func (e *SigningBuildProvenanceError) Error() string {
	return "verifying the provenance of the signing build: " + e.Err.Error()
}

func (e *SigningBuildProvenanceError) Unwrap() error {
	return e.Err
}

// signingBuildWait bounds how long krel release waits for the signing build
// of a stage that ran from a stage trigger, and signingBuildPoll is how
// often it looks for its provenance in the meantime.
var (
	signingBuildWait = 30 * time.Minute
	signingBuildPoll = 30 * time.Second
)

// getBuildTimeout bounds the lookup of the stage build in Cloud Build.
const getBuildTimeout = time.Minute

// cloudBuildID matches the ID of a Cloud Build job.
var cloudBuildID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SigningBuildSignerFor returns the sigstore identity spec of the signer of
// the signing build for the stages in bucket: SigningBuildSigner for the
// production bucket, the untrusted SigningBuildMockSigner for every other
// one.
func SigningBuildSignerFor(bucket string) string {
	signer := SigningBuildMockSigner
	if strings.TrimPrefix(bucket, object.GcsPrefix) == ProductionBucket {
		signer = SigningBuildSigner
	}

	return "sigstore::https://accounts.google.com::" + signer
}

// signingBuildDeps are the remote calls of CheckSigningBuildProvenance, which
// tests replace.
type signingBuildDeps struct {
	getBuild func(ctx context.Context, project, region, id string) (*cloudbuild.Build, error)
	exists   func(gcsPath string) (bool, error)
	download func(gcsPath, localPath string) error
	sleep    func(ctx context.Context, d time.Duration) error

	// verify checks the signatures, against the sigstore public good
	// instance when nil.
	verify func(plattestation.Envelope) error
}

func (pc *ProvenanceChecker) signingBuildDeps() *signingBuildDeps {
	if pc.signingBuild != nil {
		return pc.signingBuild
	}

	return &signingBuildDeps{
		getBuild: (&defaultSigningBuildImpl{}).GetBuild,
		exists:   pc.objStore.PathExists,
		download: pc.objStore.CopyToLocal,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
	}
}

// CheckSigningBuildProvenance checks the provenance the signing build of SLSA
// build level 3 wrote for the stage of buildVersion, after
// CheckStageProvenance verified the stage provenance and downloaded the
// staged files. It waits for the signing build only if the stage ran from a
// stage trigger, which starts one, and returns ErrNoSigningBuildProvenance if
// its provenance isn't complete. It verifies the stage provenance of the
// signing build against the staged files, and its final provenance of each
// version against the release files, and writes the final provenance for
// PushArtifacts in pkg/anago, which publishes it as
// ReleaseSigningBuildProvenanceFilename.
func (pc *ProvenanceChecker) CheckSigningBuildProvenance(ctx context.Context, buildVersion string, versions *Versions) error {
	if pc.stage == nil {
		return errors.New("the stage provenance is not verified")
	}

	deps := pc.signingBuildDeps()
	stagePath := object.GcsPrefix + path.Join(
		strings.TrimPrefix(pc.options.StageBucket, object.GcsPrefix), StagePath, buildVersion,
	)

	// The signing build writes its files one after the other, the final
	// provenance last, so the release waits for all of them and looks for
	// those first.
	remotes := map[string]string{}
	order := []string{}

	for _, version := range versions.Ordered() {
		remote := stagePath + "/" + version + "/" + SigningBuildFinalProvenanceFilename
		remotes[remote] = filepath.Join(pc.options.StageDirectory, buildVersion, version, SigningBuildFinalProvenanceFilename)
		order = append(order, remote)
	}

	remote := stagePath + "/" + SigningBuildProvenanceFilename
	remotes[remote] = filepath.Join(pc.options.StageDirectory, buildVersion, SigningBuildProvenanceFilename)
	order = append(order, remote)

	complete, err := pc.waitForSigningBuild(ctx, deps, order)
	if err != nil {
		return err
	}

	if !complete {
		return ErrNoSigningBuildProvenance
	}

	for remote, local := range remotes {
		// The sync of the stage directory may have fetched an earlier
		// version, which the download doesn't overwrite.
		if err := os.Remove(local); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing the earlier copy of %s: %w", remote, err)
		}

		if err := deps.download(remote, local); err != nil {
			return fmt.Errorf("downloading %s: %w", remote, err)
		}
	}

	//nolint:contextcheck // the verification has its own timeout, like the one of the stage provenance
	finals, err := verifySigningBuildProvenance(pc.options, buildVersion, versions, pc.stage, deps.verify)
	if err != nil {
		return &SigningBuildProvenanceError{Err: err}
	}

	for version, data := range finals {
		// PushArtifacts in pkg/anago publishes it from there.
		if err := os.WriteFile( //nolint:gosec // G303: a fixed name the release copies
			SigningBuildFinalProvenancePath(version), data, 0o600,
		); err != nil {
			return fmt.Errorf("writing the final provenance of the signing build for %s: %w", version, err)
		}
	}

	logrus.Infof("Verified the provenance of the signing build of %s", buildVersion)

	return nil
}

// SigningBuildFinalProvenancePath is where CheckSigningBuildProvenance writes
// the verified final provenance of the signing build of version.
func SigningBuildFinalProvenancePath(version string) string {
	return filepath.Join(os.TempDir(), "provenance-v2-"+version+".json")
}

// waitForSigningBuild returns whether all remotes of the signing build
// exist, waiting up to signingBuildWait for them if the stage build ran from
// a stage trigger. The ID of the stage build is the invocation ID of the
// verified stage provenance. Lookups that fail count as missing files, so
// that a release goes on with level 1 only during the transition.
func (pc *ProvenanceChecker) waitForSigningBuild(ctx context.Context, deps *signingBuildDeps, remotes []string) (bool, error) {
	if signingBuildComplete(deps, remotes) {
		return true, nil
	}

	buildID := stageInvocationID(pc.stage)
	if !cloudBuildID.MatchString(buildID) {
		logrus.Infof("The stage provenance names no stage build (%q), so no signing build is expected", buildID)

		return false, nil
	}

	getCtx, cancel := context.WithTimeout(ctx, getBuildTimeout)
	build, err := deps.getBuild(getCtx, DefaultKubernetesStagingProject, "us-central1", buildID)

	cancel()

	if err != nil {
		logrus.Warnf("Unable to read stage build %s to check for a signing build: %v", buildID, err)

		return false, nil
	}

	if !signedBySigningBuild(build, pc.options.StageBucket) {
		logrus.Infof("Stage build %s isn't a successful stage from a stage trigger, so no signing build is expected", buildID)

		return false, nil
	}

	logrus.Infof("Waiting up to %s for the signing build of stage build %s", signingBuildWait, buildID)

	for waited := time.Duration(0); waited < signingBuildWait; waited += signingBuildPoll {
		if err := deps.sleep(ctx, signingBuildPoll); err != nil {
			return false, fmt.Errorf("waiting for the signing build: %w", err)
		}

		if signingBuildComplete(deps, remotes) {
			return true, nil
		}
	}

	logrus.Warnf("The signing build of stage build %s didn't finish within %s", buildID, signingBuildWait)

	return false, nil
}

// signedBySigningBuild returns whether the signing build signs the stage
// build, from the checks of parseStageBuild that need nothing but the build
// and the bucket: a successful stage, started by a trigger, run as the stage
// account of the bucket.
func signedBySigningBuild(build *cloudbuild.Build, bucket string) bool {
	account := MockStageServiceAccount
	if strings.TrimPrefix(bucket, object.GcsPrefix) == ProductionBucket {
		account = StageServiceAccount
	}

	return build.Status == buildStatusSuccess && build.BuildTriggerId != "" &&
		serviceAccountEmail(build.ServiceAccount) == account &&
		slices.Contains(build.Tags, stageBuildTag)
}

// signingBuildComplete returns whether all remotes exist.
func signingBuildComplete(deps *signingBuildDeps, remotes []string) bool {
	for _, remote := range remotes {
		found, err := deps.exists(remote)
		if err != nil {
			logrus.Warnf("Looking for %s: %v", remote, err)

			return false
		}

		if !found {
			return false
		}
	}

	return true
}

// stepKubernetesCommit returns the commit of the first resolved dependency
// of a provenance statement of the signing build, which is Kubernetes, if the
// first step of the stage is StageCommitStepID, which recorded it.
func stepKubernetesCommit(statement *intoto.Statement) string {
	definition := statement.GetPredicate().GetFields()["buildDefinition"].GetStructValue().GetFields()

	steps := definition["externalParameters"].GetStructValue().GetFields()["steps"].GetListValue().GetValues()
	if len(steps) == 0 || steps[0].GetStructValue().GetFields()["id"].GetStringValue() != StageCommitStepID {
		return ""
	}

	deps := definition["resolvedDependencies"].GetListValue().GetValues()
	if len(deps) == 0 {
		return ""
	}

	// A custom _K8S_REF keeps its ref in the URI, and its commit isn't the
	// one the step recorded.
	if strings.Contains(deps[0].GetStructValue().GetFields()["uri"].GetStringValue(), "@") {
		return ""
	}

	return deps[0].GetStructValue().GetFields()["digest"].GetStructValue().
		GetFields()[gitCommitDigest].GetStringValue()
}

// stageInvocationID returns the invocation ID of a provenance statement of
// the stage, the ID of the Cloud Build job of the stage.
func stageInvocationID(stage *intoto.Statement) string {
	return stage.GetPredicate().GetFields()["runDetails"].GetStructValue().
		GetFields()["metadata"].GetStructValue().
		GetFields()["invocationId"].GetStringValue()
}

// verifySigningBuildProvenance verifies the provenance of the signing build
// in the local copy of the stage directory, against level1, the verified
// stage provenance with the bucket prefix stripped from its subjects. Both
// files have to be signed by the signer of the bucket, by the builder of the
// signing build, from the source of the release. The stage provenance has
// to be about the stage build of level1 and cover its subjects, which get
// checked against the staged files. The final provenance of each version has
// to be about exactly the files of the release SBOM of the stage, which the
// level 1 final provenance takes its subjects from, with the SHA-256 digests
// of the staged files. It returns the bundles of the final provenance by
// version. verify checks the signatures, against the sigstore public good
// instance when nil.
func verifySigningBuildProvenance(
	opts *ProvenanceCheckerOptions, buildVersion string, versions *Versions,
	level1 *intoto.Statement, verify func(plattestation.Envelope) error,
) (map[string][]byte, error) {
	signer := SigningBuildSignerFor(opts.StageBucket)
	stageDir := filepath.Join(opts.StageDirectory, buildVersion)
	bucket := strings.TrimPrefix(opts.StageBucket, object.GcsPrefix)

	stage, _, err := readSigningBuildProvenance(filepath.Join(stageDir, SigningBuildProvenanceFilename), signer, verify)
	if err != nil {
		return nil, fmt.Errorf("verifying %s: %w", SigningBuildProvenanceFilename, err)
	}

	// The commit of Kubernetes the first step of the stage recorded has to
	// be the one of the build version.
	if commit := stepKubernetesCommit(stage); commit != "" && !commitOfBuildVersion(commit, buildVersion) {
		return nil, fmt.Errorf(
			"%s records Kubernetes at %s, not the commit of %s", SigningBuildProvenanceFilename, commit, buildVersion,
		)
	}

	if id := stageInvocationID(level1); id == "" || stageInvocationID(stage) != id {
		return nil, fmt.Errorf(
			"%s is about stage build %q, not %q", SigningBuildProvenanceFilename, stageInvocationID(stage), id,
		)
	}

	staged, err := checkSigningBuildStageSubjects(opts, stage, level1, bucket)
	if err != nil {
		return nil, err
	}

	finals := make(map[string][]byte, len(versions.Ordered()))

	for _, version := range versions.Ordered() {
		final, data, err := readSigningBuildProvenance(
			filepath.Join(stageDir, version, SigningBuildFinalProvenanceFilename), signer, verify,
		)
		if err != nil {
			return nil, fmt.Errorf("verifying the %s of %s: %w", SigningBuildFinalProvenanceFilename, version, err)
		}

		// The signing build writes all its statements with one predicate, so
		// the final provenance is about the same stage build.
		if !proto.Equal(final.GetPredicate(), stage.GetPredicate()) {
			return nil, fmt.Errorf(
				"the %s of %s has another predicate than %s",
				SigningBuildFinalProvenanceFilename, version, SigningBuildProvenanceFilename,
			)
		}

		want, err := finalSubjects(
			filepath.Join(stageDir, version, GCSStagePath, version, releaseSBOMFilename), bucket, version,
		)
		if err != nil {
			return nil, err
		}

		stagedRelease := "/" + path.Join(buildVersion, version, GCSStagePath, version) + "/"
		if err := checkSigningBuildFinalSubjects(final.GetSubject(), want, staged, stagedRelease, bucket, version); err != nil {
			return nil, fmt.Errorf("checking the %s of %s: %w", SigningBuildFinalProvenanceFilename, version, err)
		}

		finals[version] = data
	}

	return finals, nil
}

// checkSigningBuildStageSubjects checks the subjects of the stage provenance
// of the signing build, named by their path in the bucket, against level1:
// it has to cover its subjects with the same SHA-256 digests, which level 1
// verified against the local copies already. Other subjects get checked
// against the local copies here. It returns the verified SHA-256 digests by
// subject name, without the bucket prefix.
func checkSigningBuildStageSubjects(
	opts *ProvenanceCheckerOptions, stage, level1 *intoto.Statement, bucket string,
) (map[string]string, error) {
	sha256 := intoto.AlgorithmSHA256.String()

	verified := make(map[string]string, len(level1.GetSubject()))
	for _, subject := range level1.GetSubject() {
		verified[subject.GetName()] = subject.GetDigest()[sha256]
	}

	stagePrefix := object.GcsPrefix + path.Join(bucket, StagePath)
	staged := make(map[string]string, len(stage.GetSubject()))
	unchecked := &intoto.Statement{}

	for _, subject := range stage.GetSubject() {
		name := strings.TrimPrefix(subject.GetName(), stagePrefix)
		digest := subject.GetDigest()[sha256]

		if digest == "" {
			return nil, fmt.Errorf("%s has no SHA-256 digest for %s", SigningBuildProvenanceFilename, name)
		}

		if want, ok := verified[name]; ok && want != "" {
			if digest != want {
				return nil, fmt.Errorf(
					"%s has SHA-256 %s for %s, the stage provenance %s", SigningBuildProvenanceFilename, digest, name, want,
				)
			}
		} else {
			unchecked.Subject = append(unchecked.Subject, &intoto.ResourceDescriptor{
				Name: name, Digest: map[string]string{sha256: digest},
			})
		}

		staged[name] = digest
	}

	if len(staged) == 0 {
		return nil, fmt.Errorf("%s has no subjects", SigningBuildProvenanceFilename)
	}

	for name := range verified {
		if _, ok := staged[name]; !ok {
			return nil, fmt.Errorf("%s doesn't cover the staged file %s", SigningBuildProvenanceFilename, name)
		}
	}

	if len(unchecked.GetSubject()) > 0 {
		if err := (&defaultProvenanceCheckerImpl{}).checkProvenance(opts, unchecked); err != nil {
			return nil, fmt.Errorf("checking the staged files against %s: %w", SigningBuildProvenanceFilename, err)
		}
	}

	return staged, nil
}

// readSigningBuildProvenance reads the bundle at file and verifies it as
// provenance of the signing build signed by signer, returning its statement
// and the bundle.
func readSigningBuildProvenance(
	file, signer string, verify func(plattestation.Envelope) error,
) (*intoto.Statement, []byte, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", file, err)
	}

	payload, err := verifyProvenanceBundle(data, verify, signer, SigningBuildBuilder, stageProvenanceSource())
	if err != nil {
		return nil, nil, err
	}

	statement := &intoto.Statement{}
	if err := protojson.Unmarshal(payload, statement); err != nil {
		return nil, nil, fmt.Errorf("parsing %s: %w", file, err)
	}

	return statement, data, nil
}

// checkSigningBuildFinalSubjects checks that the final provenance of the
// signing build is about exactly the files of want, from the release SBOM,
// each once and with only a SHA-256 digest, the one of the SBOM and the
// verified one of the staged file below stagedRelease in staged.
func checkSigningBuildFinalSubjects(
	final, want []*intoto.ResourceDescriptor, staged map[string]string, stagedRelease, bucket, version string,
) error {
	sha256 := intoto.AlgorithmSHA256.String()

	wanted := make(map[string]string, len(want))
	for _, subject := range want {
		wanted[subject.GetName()] = subject.GetDigest()[sha256]
	}

	releasePrefix := object.GcsPrefix + path.Join(bucket, "release", version) + "/"
	seen := make(map[string]bool, len(final))

	for _, subject := range final {
		name := subject.GetName()

		sbomDigest, ok := wanted[name]
		if !ok {
			return fmt.Errorf("%s is not a file of the release", name)
		}

		if seen[name] {
			return fmt.Errorf("%s is listed twice", name)
		}

		seen[name] = true

		digest := subject.GetDigest()[sha256]
		if len(subject.GetDigest()) != 1 || digest == "" {
			return fmt.Errorf("%s doesn't have exactly a SHA-256 digest", name)
		}

		if digest != sbomDigest {
			return fmt.Errorf("%s has SHA-256 %q, the release SBOM %q", name, digest, sbomDigest)
		}

		file, ok := strings.CutPrefix(name, releasePrefix)
		if !ok || file == "" || strings.Contains(file, "..") {
			return fmt.Errorf("%s is not in %s", name, releasePrefix)
		}

		stagedDigest, ok := staged[stagedRelease+file]
		if !ok {
			return fmt.Errorf("%s is not staged", name)
		}

		if stagedDigest != digest {
			return fmt.Errorf("%s has SHA-256 %s, the staged file %s", name, digest, stagedDigest)
		}
	}

	if len(seen) != len(wanted) {
		return fmt.Errorf("it has %d of the %d files of the release", len(seen), len(wanted))
	}

	return nil
}
