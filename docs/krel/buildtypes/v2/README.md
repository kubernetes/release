# krel signing build type

Build type URI: `https://git.k8s.io/release/docs/krel/buildtypes/v2`

This build type describes a Kubernetes stage build, as recorded by Cloud
Build and attested by the signing build of
[`gcb/provenance/cloudbuild.yaml`](/gcb/provenance/cloudbuild.yaml), which
runs `krel provenance` outside of the stage build. Unlike the
[v1](../v1/README.md) provenance, which `krel stage` writes and signs
itself, this provenance is written from the Cloud Build record of the stage
and from digests the signing build computes, and signed by an identity the
stage can't use, for SLSA build level 3. The stage keeps writing its v1
provenance next to it.

## Build definition

### External parameters

The externally controlled inputs of the stage build, from its Cloud Build
record:

| Field           | Description                                                              |
|-----------------|--------------------------------------------------------------------------|
| `releaseType`   | Type of release to build: `alpha`, `beta`, `rc` or `official` (`_TYPE`). |
| `releaseBranch` | Kubernetes branch the release is built from (`_RELEASE_BRANCH`).         |
| `buildVersion`  | Build version to release (`_BUILDVERSION`).                              |
| `nomock`        | Whether the stage staged to the production locations (`_NOMOCK`).        |
| `entryPoint`    | Cloud Build configuration of a stage.                                    |
| `substitutions` | The substitutions the stage build was submitted with, without `_GCP_USER_TAG`, which names who submitted it. |
| `steps`         | The steps of the stage build: their `id`, image `name`, `entrypoint`, `args`, `script` and `waitFor`. |

### Internal parameters

| Field     | Description                              |
|-----------|------------------------------------------|
| `project` | Google Cloud project of the stage build. |

### Resolved dependencies

- Kubernetes, always first, at `_K8S_ORG` and `_K8S_REPO`, or
  kubernetes/kubernetes like `krel stage` without them, recorded from the
  first of these that the stage build has:
  - The commit Cloud Build checked out, when that repository is the source
    of the stage build.
  - The commit the first step recorded, when it has the ID
    `kubernetes-commit`, Kubernetes is kubernetes/kubernetes and `_K8S_REF`
    is empty or `HEAD`: the stage trigger config clones Kubernetes in it,
    outside of `/workspace`, with an image pinned by digest and without
    running anything of the stage, resolves the commit of `_BUILDVERSION`
    on `_RELEASE_BRANCH`, and writes it to `$BUILDER_OUTPUT/output`. Cloud Build keeps that in the
    build record by step index (`results.buildStepOutputs`). The signing
    build refuses the stage if that step didn't succeed, if a later step
    doesn't wait for it, directly or through other steps (`-` in `waitFor`
    doesn't), if the commit isn't the one of `_BUILDVERSION`, which needs
    its `+commit` suffix, or if Kubernetes as the Cloud Build source is at
    another one. `krel release` checks the commit against the build version
    again, and `krel stage` fails on a release branch of Kubernetes whose tip
    isn't that commit, so it is the one that got built.
  - Otherwise, the `_K8S_REF` the stage checked out itself, with the commit
    only when `_K8S_REF` is one. Stages that clone Kubernetes later, as
    `gcb/stage` does today, record the ref, usually `HEAD`, and the commit
    only through `_BUILDVERSION`.
- kubernetes/release at the `_TOOL_ORG`, `_TOOL_REPO` and `_TOOL_REF` the
  stage ran krel from, with the commit when `_TOOL_REF` is one.
- The image of each step, by the SHA-256 digest Cloud Build resolved, once
  per image and digest.

## Run details

- `builder.id`: `https://git.k8s.io/release/gcb/provenance`
- `metadata.invocationId`: the Cloud Build build ID of the stage build.
- `metadata.startedOn` / `metadata.finishedOn`: start and end of the stage
  build.

## Attestations

The signing build writes three statements with this predicate, signed as
`krel-provenance@k8s-releng-prod.iam.gserviceaccount.com` for nomock stages,
or as the untrusted `krel-provenance-mock@k8s-releng-prod.iam.gserviceaccount.com`
for mock stages, into the stage directory in the bucket. Each signer is
pinned to its bucket and registry, the production ones or the mock ones, and
the signing build fails for a stage build whose substitutions name others:

- `provenance-v2.json` is about the staged files, the same subjects as
  `provenance.json` of the stage, with digests the signing build computed.
- `image-provenance-v2.json` is about the pushed container images, the same
  subjects as `image-provenance.json`. Its bundle is also attached to the
  images as an OCI referrer, like the v1 one.
- `<version>/final-provenance-v2.json` is about the files of the release of
  the version, named by their path in the `release` directory of the bucket.
  They are the files the release SBOM lists, and each has to be staged with
  the digest the SBOM claims.

The signature and certificate files `krel release` adds to the stage
directory later (`.sig`, `.cert`) are not subjects, like in `provenance.json`.

The signing build only signs stage builds started by the stage trigger of
their kind: production stages that ran as
`krel-stage@k8s-release.iam.gserviceaccount.com` and mock stages that ran as
`krel-stage-mock@k8s-release.iam.gserviceaccount.com`. Cloud Build announces
every build of the project, also ones submitted by hand.

Before it signs, the signing build checks that the staged files and images
are the ones the stage build wrote: every staged file has to have been
created and last updated while the stage build ran, from the metadata of its
object, listed after the download, and every image the tags of the stage
resolve to has to have been uploaded to its repository while the stage build
ran. A file replaced or an image tag moved after the stage build fails the
signing build. This doesn't cover writes by another build that runs at the
same time as the stage build. A stage clears the stage directory of its
build version first, so that a rerun of the same build version leaves no
older files there.

Running the signing build again for the same stage build keeps a bundle that
verifies as the signer's and holds the same statement, and signs it again
otherwise.

## Release

`krel release` verifies the provenance of the signing build next to the one
of the stage. After a successful stage from a stage trigger, it waits up to
30 minutes for `provenance-v2.json` and the `final-provenance-v2.json` of
each version; after any other stage, it expects none.

They have to be signed as the signer of the bucket, by the builder above,
from the source of the release, with one predicate. `provenance-v2.json` has
to be about the same stage build as `provenance.json` and cover its files,
which get checked against it. Each `<version>/final-provenance-v2.json` has
to be about exactly the files the release SBOM of the version lists, with
the SHA-256 digests of the staged files.

`krel release` publishes the final provenance unchanged as
`provenance-v2.json` in the release directory of the version, next to
`provenance.json`. During the transition from level 1, a release without the
provenance of the signing build goes on, and one with a provenance that
doesn't verify fails, mock releases too.

## Example

```json
{
  "buildDefinition": {
    "buildType": "https://git.k8s.io/release/docs/krel/buildtypes/v2",
    "externalParameters": {
      "releaseType": "beta",
      "releaseBranch": "master",
      "buildVersion": "v1.38.0-beta.0.899+9f140ee0061e18",
      "nomock": true,
      "entryPoint": "https://git.k8s.io/release/gcb/stage/cloudbuild.yaml",
      "substitutions": {
        "_BUILDVERSION": "v1.38.0-beta.0.899+9f140ee0061e18",
        "_RELEASE_BRANCH": "master",
        "_TYPE": "beta"
      },
      "steps": [
        {
          "name": "gcr.io/k8s-staging-releng/k8s-cloud-builder:v1.38.0-go1.27.4-trixie.0",
          "entrypoint": "",
          "args": ["bin/krel", "stage", "--nomock"]
        }
      ]
    },
    "internalParameters": {
      "project": "k8s-release"
    },
    "resolvedDependencies": [
      {
        "uri": "git+https://github.com/kubernetes/kubernetes@HEAD"
      },
      {
        "uri": "git+https://github.com/kubernetes/release@9c79ae380875188f191f7d30ee01389772a10f3d",
        "digest": {"gitCommit": "9c79ae380875188f191f7d30ee01389772a10f3d"}
      },
      {
        "name": "gcr.io/k8s-staging-releng/k8s-cloud-builder:v1.38.0-go1.27.4-trixie.0",
        "digest": {"sha256": "8073326e165640d2ed25688ffd1b6eaffc4841c54e4664ed3ba551b6a236884d"}
      }
    ]
  },
  "runDetails": {
    "builder": {
      "id": "https://git.k8s.io/release/gcb/provenance"
    },
    "metadata": {
      "invocationId": "54ef86d9-5a89-4e0e-a008-10904a0f5a34",
      "startedOn": "2026-11-25T15:56:49.360329688Z",
      "finishedOn": "2026-11-25T16:26:50.339390Z"
    }
  }
}
```
