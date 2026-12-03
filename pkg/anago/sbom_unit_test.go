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

package anago

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/bom/pkg/bom"
	"sigs.k8s.io/bom/pkg/spdx"
)

// sourceDocument writes a source SBOM like the stage run does and returns its
// path and its package.
func sourceDocument(t *testing.T) (string, *spdx.Package) {
	t.Helper()

	doc := spdx.NewDocument()
	doc.Name = "kubernetes-v1.36.0"
	doc.Namespace = "https://sbom.k8s.io/v1.36.0/source"

	pkg := spdx.NewPackage()
	pkg.Name = "k8s.io/kubernetes"
	pkg.Version = "v1.36.0"
	pkg.BuildID(pkg.Name, pkg.Version)
	pkg.ExternalRefs = []spdx.ExternalRef{{
		Category: "PACKAGE-MANAGER",
		Type:     "purl",
		Locator:  "pkg:golang/k8s.io/kubernetes@v1.36.0",
	}}
	require.NoError(t, doc.AddPackage(pkg))

	path := filepath.Join(t.TempDir(), "source-bom-v1.36.0.spdx")
	require.NoError(t, doc.Write(path))

	return path, pkg
}

func TestSourcePackage(t *testing.T) {
	t.Parallel()

	path, pkg := sourceDocument(t)

	source, err := sourcePackage(path)
	require.NoError(t, err)
	require.Equal(t, pkg.SPDXID(), source.SPDXID())
	require.Equal(t, "k8s.io/kubernetes", source.Name)
	require.NotEqual(t, kubernetesPackageRef, source.SPDXID())

	// A package that isn't related to the described one, which the
	// conversion promotes to the top level too, doesn't count
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("\nPackageName: orphan\nSPDXID: SPDXRef-Package-orphan\n" +
		"PackageDownloadLocation: NOASSERTION\nFilesAnalyzed: false\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	source, err = sourcePackage(path)
	require.NoError(t, err)
	require.Equal(t, pkg.SPDXID(), source.SPDXID())

	// A missing source SBOM fails
	_, err = sourcePackage(filepath.Join(t.TempDir(), "missing.spdx"))
	require.Error(t, err)
}

func TestSetSourceReference(t *testing.T) {
	t.Parallel()

	doc := spdx.NewDocument()
	pkg := spdx.NewPackage()
	pkg.Name = "registry.k8s.io/kube-apiserver-amd64:v1.36.0"
	pkg.AddRelationship(&spdx.Relationship{
		PeerReference:    kubernetesPackageRef,
		PeerExtReference: "kubernetes-v1.36.0",
		Type:             spdx.GENERATED_FROM,
	})
	pkg.AddRelationship(&spdx.Relationship{
		PeerReference: "SPDXRef-Package-other",
		Type:          spdx.DEPENDS_ON,
	})
	require.NoError(t, doc.AddPackage(pkg))

	setSourceReference(doc, "kubernetes-v1.36.0", "SPDXRef-Package-k8s.io-kubernetes-v1.36.0")

	rels := *pkg.GetRelationships()
	require.Equal(t, "SPDXRef-Package-k8s.io-kubernetes-v1.36.0", rels[0].PeerReference)
	require.Equal(t, "SPDXRef-Package-other", rels[1].PeerReference)
}

func TestWriteSPDX3(t *testing.T) {
	t.Parallel()

	sourcePath, source := sourceDocument(t)
	extRef := spdx.ExternalDocumentRef{ID: "kubernetes-v1.36.0", URI: "https://sbom.k8s.io/v1.36.0/source"}
	require.NoError(t, extRef.ReadSourceFile(sourcePath))

	doc := spdx.NewDocument()
	doc.Name = "Kubernetes Release v1.36.0"
	doc.Namespace = "https://sbom.k8s.io/v1.36.0/release"

	pkg := spdx.NewPackage()
	pkg.Name = "registry.k8s.io/kube-apiserver-amd64:v1.36.0"
	pkg.AddRelationship(&spdx.Relationship{
		PeerReference:    source.SPDXID(),
		PeerExtReference: "kubernetes-v1.36.0",
		Type:             spdx.GENERATED_FROM,
	})
	require.NoError(t, doc.AddPackage(pkg))

	file := spdx.NewFile()
	file.Name = "bin/linux/amd64/kubectl"
	file.Checksum = map[string]string{"SHA256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	file.AddRelationship(&spdx.Relationship{
		PeerReference:    source.SPDXID(),
		PeerExtReference: "kubernetes-v1.36.0",
		Type:             spdx.GENERATED_FROM,
	})
	require.NoError(t, doc.AddFile(file))

	path := filepath.Join(t.TempDir(), "release-bom-v1.36.0.spdx3.json")
	require.NoError(t, writeSPDX3(doc, path, "v1.36.0", extRef, source))

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var written struct {
		Context string           `json:"@context"`
		Graph   []map[string]any `json:"@graph"`
	}

	require.NoError(t, json.Unmarshal(data, &written))
	require.Equal(t, "https://spdx.org/rdf/3.0.1/spdx-context.jsonld", written.Context)

	names := map[string][]any{}
	ids := map[string]string{}
	purls := map[string]any{}
	generates := map[string][][]any{}

	var sourceElement map[string]any

	for _, element := range written.Graph {
		typ, ok := element["type"].(string)
		if !ok {
			continue
		}

		names[typ] = append(names[typ], element["name"])

		if name, ok := element["name"].(string); ok {
			ids[name], _ = element["spdxId"].(string)
			purls[name] = element["software_packageUrl"]

			if name == "k8s.io/kubernetes" {
				sourceElement = element
			}
		}

		if typ == "Relationship" && element["relationshipType"] == "generates" {
			from, _ := element["from"].(string)
			to, ok := element["to"].([]any)
			require.True(t, ok)

			generates[from] = append(generates[from], to)
		}
	}

	// The document has an IRI of its own
	require.Equal(t, []any{"Kubernetes Release v1.36.0"}, names["SpdxDocument"])
	require.Equal(t, "https://sbom.k8s.io/v1.36.0/release.spdx3.json", ids["Kubernetes Release v1.36.0"])
	require.Contains(t, names["software_Package"], "registry.k8s.io/kube-apiserver-amd64:v1.36.0")
	require.Contains(t, names["software_File"], "bin/linux/amd64/kubectl")

	// The source package generates the image and the binary, like in the
	// SPDX 2.3 document, in one relationship, and has the release version
	sourceIRI := ids["k8s.io/kubernetes"]
	require.NotEmpty(t, sourceIRI)
	require.Len(t, generates[sourceIRI], 1)
	require.ElementsMatch(t, []any{
		ids["registry.k8s.io/kube-apiserver-amd64:v1.36.0"],
		ids["bin/linux/amd64/kubectl"],
	}, generates[sourceIRI][0])
	require.Equal(t, "pkg:golang/k8s.io/kubernetes@v1.36.0", purls["k8s.io/kubernetes"])

	// The reference to the source SBOM carries its checksum, which the SPDX
	// 2.3 document pins it by
	require.NotEmpty(t, extRef.Checksums["SHA1"])

	refs, ok := sourceElement["externalRef"].([]any)
	require.True(t, ok, sourceElement)
	require.Len(t, refs, 1)
	ref, ok := refs[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"https://sbom.k8s.io/v1.36.0/source"}, ref["locator"])
	require.Equal(t,
		"SBOM of the source code, SHA1: "+extRef.Checksums["SHA1"]+", SHA256: "+extRef.Checksums["SHA256"],
		ref["comment"],
	)

	// A path that can't be created fails
	require.Error(t, writeSPDX3(doc, filepath.Join(t.TempDir(), "missing", "sbom.spdx3.json"), "v1.36.0", extRef, source))
}

func TestSetImageDigests(t *testing.T) {
	t.Parallel()

	computed := strings.Repeat("a", 64)
	pushed := strings.Repeat("b", 64)
	index := strings.Repeat("c", 64)

	// image returns an image package as bom generates it from the image
	// archive of the repository, with the digest it computes.
	image := func(repository, version string) *spdx.Package {
		pkg := spdx.NewPackage()
		pkg.Name = "registry.k8s.io/" + repository + ":v1.38.0"
		pkg.BuildID(pkg.Name)
		pkg.Checksum = map[string]string{"SHA256": computed}
		pkg.ExternalRefs = []spdx.ExternalRef{{
			Category: spdx.CatPackageManager,
			Type:     spdx.ExtRefTypePurl,
			Locator: "pkg:oci/" + repository + "@" + version +
				"?arch=amd64&repository_url=registry.k8s.io%2F" + repository + "&tag=v1.38.0",
		}}

		return pkg
	}

	// The pushed images as GetImageSubjects returns them: the manifest list,
	// and the arch-specific image in its own repository and in the one of
	// the manifest list.
	subjects := []*intoto.ResourceDescriptor{
		{Name: "gcr.io/k8s-staging-kubernetes/kube-apiserver", Digest: map[string]string{"sha256": index}},
		{Name: "gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64", Digest: map[string]string{"sha256": pushed}},
		{Name: "gcr.io/k8s-staging-kubernetes/kube-apiserver", Digest: map[string]string{"sha256": pushed}},
	}

	for _, tc := range []struct {
		name     string
		packages []*spdx.Package
		subjects []*intoto.ResourceDescriptor
		wantErr  string
	}{
		{
			name:     "arch-specific image",
			packages: []*spdx.Package{image("kube-apiserver-amd64", "sha256%3A"+computed)},
			subjects: subjects,
		},
		{
			// The repository of the manifest list holds several images.
			name:     "image in the repository of a manifest list",
			packages: []*spdx.Package{image("kube-apiserver", "sha256%3A"+computed)},
			subjects: subjects,
			wantErr:  "2 pushed images",
		},
		{
			name:     "image not pushed",
			packages: []*spdx.Package{image("kube-proxy-amd64", "sha256%3A"+computed)},
			subjects: subjects,
			wantErr:  "no pushed image",
		},
		{
			name:     "pushed image without digest",
			packages: []*spdx.Package{image("kube-apiserver-amd64", "sha256%3A"+computed)},
			subjects: []*intoto.ResourceDescriptor{{Name: "gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64"}},
			wantErr:  "no sha256 digest",
		},
		{
			name:     "package URL without digest",
			packages: []*spdx.Package{image("kube-apiserver-amd64", "v1.38.0")},
			subjects: subjects,
			wantErr:  "no sha256 digest",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc := spdx.NewDocument()
			for _, pkg := range tc.packages {
				require.NoError(t, doc.AddPackage(pkg))
			}

			// Packages without an OCI package URL keep their checksum.
			other := spdx.NewPackage()
			other.Name = "k8s.io/kubernetes"
			other.BuildID(other.Name)
			other.Checksum = map[string]string{"SHA256": computed}
			other.ExternalRefs = []spdx.ExternalRef{{
				Category: spdx.CatPackageManager,
				Type:     spdx.ExtRefTypePurl,
				Locator:  "pkg:golang/k8s.io/kubernetes@v1.38.0",
			}}
			require.NoError(t, doc.AddPackage(other))

			err := setImageDigests(doc, tc.subjects)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)

			pkg := tc.packages[0]
			require.Equal(t, pushed, pkg.Checksum["SHA256"])
			require.Equal(t,
				"pkg:oci/kube-apiserver-amd64@sha256%3A"+pushed+
					"?arch=amd64&repository_url=registry.k8s.io%2Fkube-apiserver-amd64&tag=v1.38.0",
				pkg.ExternalRefs[0].Locator,
				"only the digest changes",
			)

			require.Equal(t, computed, other.Checksum["SHA256"])
			require.Equal(t, "pkg:golang/k8s.io/kubernetes@v1.38.0", other.ExternalRefs[0].Locator)
		})
	}

	// bom writes the package URL of an image reference with the registry
	// only as repository_url, the package matches by its name
	t.Run("repository URL without the image name", func(t *testing.T) {
		t.Parallel()

		pkg := image("kube-apiserver-amd64", "sha256%3A"+computed)
		pkg.ExternalRefs[0].Locator = "pkg:oci/kube-apiserver-amd64@sha256%3A" + computed +
			"?arch=amd64&repository_url=registry.k8s.io&tag=v1.38.0"

		doc := spdx.NewDocument()
		require.NoError(t, doc.AddPackage(pkg))
		require.NoError(t, setImageDigests(doc, subjects))
		require.Equal(t, pushed, pkg.Checksum["SHA256"])
		require.Equal(t,
			"pkg:oci/kube-apiserver-amd64@sha256%3A"+pushed+"?arch=amd64&repository_url=registry.k8s.io&tag=v1.38.0",
			pkg.ExternalRefs[0].Locator,
		)
	})
}

// TestWriteVersionArtifactsBOM runs on its own: the SBOMs are written to the
// temporary directory of the process.
func TestWriteVersionArtifactsBOM(t *testing.T) { //nolint:paralleltest // sets TMPDIR
	const version = "v1.36.0"

	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	sourcePath, source := sourceDocument(t)
	extRef := spdx.ExternalDocumentRef{ID: sourceDocumentID(version), URI: "https://sbom.k8s.io/v1.36.0/source"}
	require.NoError(t, extRef.ReadSourceFile(sourcePath))

	doc := spdx.NewDocument()
	doc.Name = "Kubernetes Release " + version
	doc.Namespace = "https://sbom.k8s.io/" + version + "/release"
	doc.ExternalDocRefs = append(doc.ExternalDocRefs, extRef)

	pkg := spdx.NewPackage()
	pkg.Name = "registry.k8s.io/kube-apiserver-amd64:" + version
	pkg.BuildID(pkg.Name)
	pkg.AddRelationship(&spdx.Relationship{
		PeerReference:    source.SPDXID(),
		PeerExtReference: extRef.ID,
		Type:             spdx.GENERATED_FROM,
	})
	require.NoError(t, doc.AddPackage(pkg))

	sbom := &ArtifactsBOM{Doc: doc, SourceRef: extRef, Source: source}
	impl := &defaultStageImpl{}
	require.NoError(t, impl.WriteVersionArtifactsBOM(sbom, version))

	// Both formats are written where staging the artifacts picks them up
	spdx2, err := os.ReadFile(filepath.Join(tmpDir, "release-bom-"+version+".spdx"))
	require.NoError(t, err)
	require.Contains(t, string(spdx2), "ExternalDocumentRef: DocumentRef-"+extRef.ID+" "+extRef.URI)

	spdx3, err := os.ReadFile(filepath.Join(tmpDir, "release-bom-"+version+".spdx3.json"))
	require.NoError(t, err)
	require.Contains(t, string(spdx3), extRef.URI)

	// A temporary directory that doesn't exist fails
	t.Setenv("TMPDIR", filepath.Join(tmpDir, "missing"))
	require.Error(t, impl.WriteVersionArtifactsBOM(sbom, version))
}

// TestGenerateSourceTreeBOMBranchCut generates the source SBOM in a repository
// laid out like the one of a branch cut: the prime version is tagged on a
// release commit on the new release branch, the newest tagged commit, while
// master, with the next alpha tag and the CHANGELOG commit, is checked out.
func TestGenerateSourceTreeBOMBranchCut(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/k\n\ngo 1.24\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600))

	start := time.Now().Add(-time.Hour)
	git := func(at time.Duration, args ...string) {
		t.Helper()

		date := start.Add(at).Format(time.RFC3339)
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir

		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_AUTHOR_DATE="+date,
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_COMMITTER_DATE="+date,
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}

	git(0, "init", "-q", "-b", "master")
	git(0, "add", ".")
	git(0, "commit", "-q", "-m", "build commit")
	git(0, "tag", "-a", "-m", "alpha", "v1.39.0-alpha.0")
	git(time.Minute, "checkout", "-q", "-b", "release-1.38")
	git(time.Minute, "commit", "-q", "--allow-empty", "-m", "release commit")
	git(time.Minute, "tag", "-a", "-m", "rc", "v1.38.0-rc.0")
	git(2*time.Minute, "checkout", "-q", "master")
	git(2*time.Minute, "commit", "-q", "--allow-empty", "-m", "CHANGELOG commit")

	_, err := (&defaultStageImpl{}).GenerateSourceTreeBOM(&bom.GenerateOptions{
		Namespace:   "https://sbom.k8s.io/REPLACE/source",
		Directories: []string{dir},
	})
	require.NoError(t, err)
}
