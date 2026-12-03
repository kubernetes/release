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
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	intoto "github.com/in-toto/attestation/go/v1"
	openvex "github.com/openvex/go-vex/pkg/vex"
	"github.com/stretchr/testify/require"

	"k8s.io/release/pkg/release"
	"k8s.io/release/pkg/vex"
	"k8s.io/release/pkg/vex/vexfakes"
)

// govulncheckScan is the OpenVEX output of a govulncheck source scan, with
// its placeholder product.
const govulncheckScan = `{
  "@context": "https://openvex.dev/ns/v0.2.0",
  "@id": "govulncheck/vex:old-id",
  "author": "Unknown Author",
  "timestamp": "2026-11-08T12:00:00Z",
  "version": 1,
  "tooling": "https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck",
  "statements": [
    {
      "vulnerability": {"name": "GO-2026-0001"},
      "products": [{
        "@id": "Unknown Product",
        "subcomponents": [{"@id": "pkg:golang/example.com/vulnerable@v1.2.3"}]
      }],
      "status": "affected"
    }
  ]
}`

const testImageDigest = "d1045e5c6d2f016797d22143eba7502e1bb712a4681836a7c35763a9c192dd70"

func TestBinaryVEXDocument(t *testing.T) {
	binaryPath := filepath.Join(t.TempDir(), "kube-apiserver")
	require.NoError(t, os.WriteFile(binaryPath, []byte("binary"), 0o600))

	sum := sha256.Sum256([]byte("binary"))
	digest := hex.EncodeToString(sum[:])

	doc, fileName, err := binaryVEXDocument(
		map[string][]byte{binaryPath: []byte(govulncheckScan)},
		struct{ Path, Platform, Arch string }{binaryPath, "linux", "amd64"},
	)
	require.NoError(t, err)
	require.Equal(t, "vex-kube-apiserver-linux-amd64.json", fileName)

	parsed, err := openvex.Parse(doc)
	require.NoError(t, err)
	require.Equal(t, vex.Author, parsed.Author)
	require.Len(t, parsed.Statements, 1)
	require.Equal(t, map[openvex.Algorithm]openvex.Hash{
		openvex.SHA256: openvex.Hash(digest),
	}, parsed.Statements[0].Products[0].Hashes)
	require.Equal(t,
		"pkg:golang/example.com/vulnerable@v1.2.3",
		parsed.Statements[0].Products[0].Subcomponents[0].ID,
	)
}

func TestBinaryVEXDocumentRequiresScan(t *testing.T) {
	_, _, err := binaryVEXDocument(
		map[string][]byte{},
		struct{ Path, Platform, Arch string }{"/build/kube-apiserver", "linux", "amd64"},
	)
	require.ErrorContains(t, err, "no vulnerability scan of kube-apiserver")
}

func TestWindowsBinaryVEXDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubectl.exe")
	require.NoError(t, os.WriteFile(path, []byte("windows binary"), 0o600))

	doc, fileName, err := binaryVEXDocument(
		map[string][]byte{
			path:                   []byte(govulncheckScan),
			"/build/linux/kubectl": []byte(strings.ReplaceAll(govulncheckScan, "GO-2026-0001", "GO-2026-0002")),
		},
		struct{ Path, Platform, Arch string }{path, "windows", "amd64"},
	)
	require.NoError(t, err)
	require.Equal(t, "vex-kubectl-windows-amd64.json", fileName)

	parsed, err := openvex.Parse(doc)
	require.NoError(t, err)
	require.EqualValues(t, "GO-2026-0001", parsed.Statements[0].Vulnerability.Name)

	sum := sha256.Sum256([]byte("windows binary"))
	require.Equal(t, openvex.Hash(hex.EncodeToString(sum[:])),
		parsed.Statements[0].Products[0].Hashes[openvex.SHA256])
}

const kubectlImportPath = "k8s.io/kubernetes/cmd/kubectl"

func testBuildInfo(importPath, goos, arch, cgo string) *buildinfo.BuildInfo {
	return &buildinfo.BuildInfo{Path: importPath, Settings: []debug.BuildSetting{
		{Key: "GOOS", Value: goos}, {Key: "GOARCH", Value: arch}, {Key: "CGO_ENABLED", Value: cgo},
	}}
}

func scanTestBinaries(sourceDir string, names []string, scanner *vex.Scanner) (map[string][]byte, error) {
	binaries := make([]struct{ Path, Platform, Arch string }, 0, len(names))
	for _, name := range names {
		binaries = append(binaries, struct{ Path, Platform, Arch string }{name, "linux", "amd64"})
	}

	return scanBinaries(sourceDir, binaries, scanner, func(name string) (*buildinfo.BuildInfo, error) {
		return testBuildInfo("k8s.io/kubernetes/cmd/"+name, "linux", "amd64", "0"), nil
	})
}

func TestScanBinariesUsesShippedPlatforms(t *testing.T) {
	sourceDir := t.TempDir()

	binaries := []struct{ Path, Platform, Arch string }{
		{"v1/linux-amd64/kubectl", "linux", "amd64"},
		{"v2/linux-amd64/renamed-kubectl", "linux", "amd64"},
		{"v1/windows-amd64/kubectl.exe", "windows", "amd64"},
		{"v1/linux-arm64/kubectl", "linux", "arm64"},
		{"v1/linux-ppc64le/kubectl", "linux", "ppc64le"},
		{"v1/linux-s390x/kubectl", "linux", "s390x"},
		{"v3/linux-amd64/kubectl", "linux", "amd64"},
	}

	fake := &vexfakes.FakeScannerImplementation{}
	fake.ScanSourceCalls(func(_ context.Context, _, _ string, platform vex.Platform) ([]byte, error) {
		finding := platform.GOOS + "-" + platform.GOARCH
		if platform.CGOEnabled {
			finding += "-cgo"
		}

		return []byte(strings.ReplaceAll(govulncheckScan, "GO-2026-0001", finding)), nil
	})

	scanner := vex.NewScanner()
	scanner.SetImpl(fake)

	scans, err := scanBinaries(sourceDir, binaries, scanner, func(path string) (*buildinfo.BuildInfo, error) {
		for _, binary := range binaries {
			if binary.Path == path {
				cgo := "0"
				if binary.Arch == "ppc64le" || strings.HasPrefix(path, "v3/") {
					cgo = "1"
				}

				return testBuildInfo(kubectlImportPath, binary.Platform, binary.Arch, cgo), nil
			}
		}

		return nil, os.ErrNotExist
	})
	require.NoError(t, err)
	require.Len(t, scans, len(binaries))
	require.Equal(t, len(binaries)-1, fake.ScanSourceCallCount())

	for i, expected := range []string{"linux-amd64", "linux-amd64", "windows-amd64", "linux-arm64", "linux-ppc64le-cgo", "linux-s390x", "linux-amd64-cgo"} {
		require.Contains(t, string(scans[binaries[i].Path]), `"name": "`+expected+`"`)
	}

	platforms := make([]vex.Platform, 0, fake.ScanSourceCallCount())
	for i := range fake.ScanSourceCallCount() {
		_, _, pattern, platform := fake.ScanSourceArgsForCall(i)
		require.Equal(t, kubectlImportPath, pattern)

		platforms = append(platforms, platform)
	}

	require.ElementsMatch(t, []vex.Platform{
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
		{GOOS: "linux", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "ppc64le", CGOEnabled: true},
		{GOOS: "linux", GOARCH: "s390x"},
		{GOOS: "linux", GOARCH: "amd64", CGOEnabled: true},
	}, platforms)
}

func TestScanBinariesUsesStagingModuleImportPath(t *testing.T) {
	sourceDir := t.TempDir()

	const importPath = "k8s.io/kube-aggregator"

	binary := struct{ Path, Platform, Arch string }{"/build/kube-aggregator", "linux", "amd64"}
	// Staging modules do not need an entry point under cmd/.
	require.NoError(t, os.MkdirAll(filepath.Join(sourceDir, "staging", "src", importPath), 0o755))

	fake := &vexfakes.FakeScannerImplementation{}
	fake.ScanSourceReturns([]byte(govulncheckScan), nil)

	scanner := vex.NewScanner()
	scanner.SetImpl(fake)

	scans, err := scanBinaries(sourceDir, []struct{ Path, Platform, Arch string }{binary}, scanner, func(path string) (*buildinfo.BuildInfo, error) {
		require.Equal(t, binary.Path, path)

		return testBuildInfo(importPath, binary.Platform, binary.Arch, "0"), nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{binary.Path: []byte(govulncheckScan)}, scans)
	require.Equal(t, 1, fake.ScanSourceCallCount())
	_, dir, pattern, _ := fake.ScanSourceArgsForCall(0)
	require.Equal(t, sourceDir, dir)
	require.Equal(t, importPath, pattern)
}

func TestScanBinariesSkipsEmptyBuildInfoPath(t *testing.T) {
	fake := &vexfakes.FakeScannerImplementation{}
	scanner := vex.NewScanner()
	scanner.SetImpl(fake)

	binaries := []struct{ Path, Platform, Arch string }{{"/build/kubectl", "linux", "amd64"}}

	var readPath string

	scans, err := scanBinaries(t.TempDir(), binaries, scanner, func(path string) (*buildinfo.BuildInfo, error) {
		readPath = path

		return &buildinfo.BuildInfo{}, nil
	})
	require.NoError(t, err)
	require.Equal(t, binaries[0].Path, readPath)
	require.Empty(t, scans)
	require.Zero(t, fake.ScanSourceCallCount())
}

func TestScanBinariesRejectsUnknownBuildSettings(t *testing.T) {
	sourceDir := t.TempDir()

	binaries := []struct{ Path, Platform, Arch string }{{"/build/kubectl.exe", "windows", "amd64"}}

	for _, tc := range []struct {
		info *buildinfo.BuildInfo
		err  error
		want string
	}{
		{err: os.ErrNotExist, want: "file does not exist"},
		{info: testBuildInfo(kubectlImportPath, "linux", "amd64", "0"), want: "built for linux/amd64, expected windows/amd64"},
		{info: testBuildInfo(kubectlImportPath, "windows", "amd64", ""), want: "invalid CGO_ENABLED"},
	} {
		fake := &vexfakes.FakeScannerImplementation{}
		scanner := vex.NewScanner()
		scanner.SetImpl(fake)
		scans, err := scanBinaries(sourceDir, binaries, scanner, func(string) (*buildinfo.BuildInfo, error) {
			return tc.info, tc.err
		})
		require.ErrorContains(t, err, "/build/kubectl.exe")
		require.ErrorContains(t, err, tc.want)
		require.Nil(t, scans)
		require.Zero(t, fake.ScanSourceCallCount())
	}
}

func TestScanBinariesDoesNotPublishPartialScans(t *testing.T) {
	sourceDir := t.TempDir()

	fake := &vexfakes.FakeScannerImplementation{}
	fake.ScanSourceCalls(func(_ context.Context, _, pattern string, _ vex.Platform) ([]byte, error) {
		if pattern == kubectlImportPath {
			return nil, errors.New("vulnerability database unavailable")
		}

		return []byte(govulncheckScan), nil
	})

	scanner := vex.NewScanner()
	scanner.SetImpl(fake)
	scans, err := scanTestBinaries(sourceDir, []string{"kube-apiserver", "kubectl"}, scanner)
	require.ErrorContains(t, err, "vulnerability database unavailable")
	require.Empty(t, scans)
	require.Equal(t, 2, fake.ScanSourceCallCount())
}

func TestScanBinariesCancelsInFlightScanOnError(t *testing.T) {
	sourceDir := t.TempDir()

	binaries := []string{"kube-apiserver", "kubectl"}

	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		scanErr := errors.New("vulnerability database unavailable")

		var peerErr error

		fake := &vexfakes.FakeScannerImplementation{}
		fake.ScanSourceCalls(func(ctx context.Context, _, pattern string, _ vex.Platform) ([]byte, error) {
			if pattern == kubectlImportPath {
				<-started

				return nil, scanErr
			}

			close(started)

			select {
			case <-ctx.Done():
				peerErr = ctx.Err()
			case <-time.After(time.Second):
				// Bound the wait in virtual time if cancellation is not propagated.
				peerErr = errors.New("scan was not canceled")
			}

			return nil, peerErr
		})

		scanner := vex.NewScanner()
		scanner.SetImpl(fake)
		scans, err := scanTestBinaries(sourceDir, binaries, scanner)
		require.ErrorIs(t, err, scanErr)
		require.Nil(t, scans)
		require.ErrorIs(t, peerErr, context.Canceled)
	})
}

func TestScanBinariesDoesNotStartScansOnBuildInfoError(t *testing.T) {
	sourceDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		fake := &vexfakes.FakeScannerImplementation{}
		fake.ScanSourceReturns([]byte(govulncheckScan), nil)

		scanner := vex.NewScanner()
		scanner.SetImpl(fake)

		const invalidBinary = "/build/invalid"

		binaries := []struct{ Path, Platform, Arch string }{
			{"/build/kubectl", "linux", "amd64"},
			{invalidBinary, "linux", "amd64"},
		}
		buildInfoErr := errors.New("invalid Go build info")
		scans, err := scanBinaries(sourceDir, binaries, scanner, func(path string) (*buildinfo.BuildInfo, error) {
			if path == invalidBinary {
				return nil, buildInfoErr
			}

			return testBuildInfo(kubectlImportPath, "linux", "amd64", "0"), nil
		})

		require.ErrorIs(t, err, buildInfoErr)
		require.ErrorContains(t, err, invalidBinary)
		require.Nil(t, scans)

		// Let any scan goroutines launched before the error run before checking.
		synctest.Wait()
		require.Zero(t, fake.ScanSourceCallCount())
	})
}

func TestScanBinariesOmitsCleanScans(t *testing.T) {
	sourceDir := t.TempDir()

	fake := &vexfakes.FakeScannerImplementation{}
	fake.ScanSourceReturns([]byte(`{
		"@context": "https://openvex.dev/ns/v0.2.0",
		"@id": "govulncheck/vex:old-id",
		"author": "Unknown Author",
		"timestamp": "2026-11-08T12:00:00Z",
		"version": 1
	}`), nil)

	scanner := vex.NewScanner()
	scanner.SetImpl(fake)
	scans, err := scanTestBinaries(sourceDir, []string{"kubectl"}, scanner)
	require.NoError(t, err)
	require.Empty(t, scans)
	require.Equal(t, 1, fake.ScanSourceCallCount())
}

func TestScanBinariesRunsConcurrently(t *testing.T) {
	sourceDir := t.TempDir()

	binaries := []string{
		"kube-apiserver", "kube-controller-manager", "kube-scheduler",
		"kube-proxy", "kubelet", "kubectl", "kubectl-convert", "kubeadm",
	}

	wantPatterns := make([]string, 0, len(binaries))
	for _, bin := range binaries {
		wantPatterns = append(wantPatterns, "k8s.io/kubernetes/cmd/"+bin)
	}

	synctest.Test(t, func(t *testing.T) {
		var (
			mu                    sync.Mutex
			inFlight, maxInFlight int
			patterns              []string
		)

		fake := &vexfakes.FakeScannerImplementation{}
		fake.ScanSourceCalls(func(_ context.Context, _, pattern string, _ vex.Platform) ([]byte, error) {
			mu.Lock()
			inFlight++
			maxInFlight = max(maxInFlight, inFlight)

			patterns = append(patterns, pattern)
			mu.Unlock()

			// Fake time advances only once all runnable scans have started.
			time.Sleep(time.Millisecond)

			mu.Lock()
			inFlight--
			mu.Unlock()

			return []byte(govulncheckScan), nil
		})

		scanner := vex.NewScanner()
		scanner.SetImpl(fake)
		scans, err := scanTestBinaries(sourceDir, binaries, scanner)

		require.NoError(t, err)
		require.Equal(t, maxConcurrentScans, maxInFlight)
		require.ElementsMatch(t, wantPatterns, patterns)
		require.Len(t, scans, len(binaries))
	})
}

func TestVersionGCSStageDir(t *testing.T) {
	buildDir := t.TempDir()
	version := "v1.36.0"
	require.Equal(t, filepath.Join(buildDir, release.GCSStagePath, version), versionGCSStageDir(buildDir, version))
}

func TestWriteVEXDocumentsContinuesAfterFailure(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "stage")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "first.json"), 0o755))

	docs := map[string][]byte{"first.json": []byte("first"), "second.json": []byte("second")}
	err := writeVEXDocuments(docs, dir)
	require.ErrorContains(t, err, "staging first.json")

	secondPath := filepath.Join(dir, "second.json")
	second, err := os.ReadFile(secondPath)
	require.NoError(t, err)
	require.Equal(t, []byte("second"), second)

	info, err := os.Stat(secondPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	require.Len(t, entries, 1, "temporary file left behind after staging")
}

func TestWriteVEXDocumentsRequiresStagingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	require.ErrorContains(t, writeVEXDocuments(map[string][]byte{"vex.json": []byte("vex")}, dir), "checking VEX staging directory")
	_, err := os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteVEXDocumentPublishesOnlyCompleteDocument(t *testing.T) {
	writeFailure := errors.New("injected failure after partial write")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "success", want: "new document"},
		{name: "failure", err: writeFailure, want: "old document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "stage")
			require.NoError(t, os.Mkdir(dir, 0o755))

			const fileName = "vex.json"

			path := filepath.Join(dir, fileName)
			require.NoError(t, os.WriteFile(path, []byte("old document"), 0o600))

			doc := []byte("new document")
			writeFile := func(tempPath string, data []byte, mode os.FileMode) error {
				require.Equal(t, parent, filepath.Dir(tempPath))
				require.Equal(t, doc, data)
				require.Equal(t, os.FileMode(0o600), mode)
				require.NoError(t, os.WriteFile(tempPath, data[:len("new ")], mode))

				// After some bytes have been written, the upload tree still
				// contains only the old document, not the temporary file.
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Len(t, entries, 1)

				contents, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, "old document", string(contents))

				if tc.err != nil {
					return tc.err
				}

				return os.WriteFile(tempPath, data, mode)
			}

			err := writeVEXDocumentWith(dir, fileName, doc, writeFile)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				require.ErrorContains(t, err, "writing temporary VEX file")
			} else {
				require.NoError(t, err)
			}

			contents, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(contents))

			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			require.Len(t, entries, 1, "temporary file left behind after staging")
		})
	}
}

func TestImageVEXDocument(t *testing.T) {
	for _, tc := range []struct {
		name     string
		subject  *intoto.ResourceDescriptor
		isIndex  bool
		fileName string
	}{
		{
			name: "one-member index",
			subject: &intoto.ResourceDescriptor{
				Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver",
				Digest: map[string]string{"sha256": testImageDigest},
			},
			isIndex:  true,
			fileName: "image-vex-kube-apiserver.json",
		},
		{
			name: "arch-specific image",
			subject: &intoto.ResourceDescriptor{
				Name:   "gcr.io/k8s-staging-kubernetes/kube-apiserver-amd64",
				Digest: map[string]string{"sha256": testImageDigest},
			},
			fileName: "image-vex-kube-apiserver-amd64.json",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scans := [][]byte{[]byte(govulncheckScan)}

			doc, fileName, err := imageVEXDocument(scans, tc.subject, tc.isIndex)
			require.NoError(t, err)
			require.Equal(t, tc.fileName, fileName)

			parsed, err := openvex.Parse(doc)
			require.NoError(t, err)
			require.Equal(t, vex.Author, parsed.Author)
			require.Len(t, parsed.Statements, 1)
			require.Equal(t,
				"pkg:oci/"+filepath.Base(tc.subject.GetName())+"@sha256:"+testImageDigest, parsed.Statements[0].Products[0].ID,
			)

			negativeScan := []byte(strings.ReplaceAll(govulncheckScan, `"affected"`, `"not_affected"`))
			doc, _, err = imageVEXDocument([][]byte{negativeScan}, tc.subject, tc.isIndex)
			require.NoError(t, err)

			if tc.isIndex {
				require.Empty(t, doc)
			} else {
				parsed, err := openvex.Parse(doc)
				require.NoError(t, err)
				require.Len(t, parsed.Statements, 1)
				require.Equal(t, openvex.StatusNotAffected, parsed.Statements[0].Status)
			}
		})
	}
}

func TestImageVEXDocumentRequiresScan(t *testing.T) {
	_, _, err := imageVEXDocument(
		nil,
		&intoto.ResourceDescriptor{
			Name:   "gcr.io/k8s-staging-kubernetes/conformance",
			Digest: map[string]string{"sha256": testImageDigest},
		},
		true,
	)
	require.ErrorContains(t, err, "no vulnerability scan of conformance")
}

func TestImageBinaryName(t *testing.T) {
	for _, tc := range []struct {
		imageName string
		want      string
		arch      string
	}{
		{imageName: "kube-apiserver", want: "kube-apiserver"},
		{imageName: "kube-apiserver-amd64", want: "kube-apiserver", arch: "amd64"},
		{imageName: "kube-apiserver-arm64", want: "kube-apiserver", arch: "arm64"},
		{imageName: "kube-apiserver-s390x", want: "kube-apiserver", arch: "s390x"},
		{imageName: "kubectl-convert", want: "kubectl-convert"},
		{imageName: "conformance", want: "conformance"},
	} {
		t.Run(tc.imageName, func(t *testing.T) {
			name, arch := imageBinaryName(tc.imageName)
			require.Equal(t, tc.want, name)
			require.Equal(t, tc.arch, arch)
		})
	}
}

func TestImageSourceScansMatchesIndexMembers(t *testing.T) {
	const repo = "gcr.io/k8s-staging-kubernetes/kube-apiserver"

	subject := func(repo, id string) *intoto.ResourceDescriptor {
		return &intoto.ResourceDescriptor{Name: repo, Digest: map[string]string{"sha256": id}}
	}
	subjects := []*intoto.ResourceDescriptor{
		subject(repo, testImageDigest),
		subject(repo+"-amd64", "a"), subject(repo, "a"),
		subject(repo+"-arm64", "b"), subject(repo, "b"),
		subject(repo+"-s390x", "c"), // Not a member of this index.
	}
	amd := []byte(strings.ReplaceAll(govulncheckScan, `"affected"`, `"not_affected"`))
	arm := []byte(strings.ReplaceAll(govulncheckScan, "GO-2026-0001", "GO-2026-0002"))
	s390x := []byte(govulncheckScan)
	scans := imageSourceScans(map[[2]string][]byte{
		{"kube-apiserver", "amd64"}: amd,
		{"kube-apiserver", "arm64"}: arm,
		{"kube-apiserver", "s390x"}: s390x,
	}, subjects)
	require.Equal(t, [][]byte{amd}, scans[repo+"-amd64"])
	require.Equal(t, [][]byte{arm}, scans[repo+"-arm64"])
	require.Equal(t, [][]byte{s390x}, scans[repo+"-s390x"])
	require.Equal(t, [][]byte{amd, arm}, scans[repo])

	doc, _, err := imageVEXDocument(scans[repo], subjects[0], true)
	require.NoError(t, err)
	parsed, err := openvex.Parse(doc)
	require.NoError(t, err)
	require.Len(t, parsed.Statements, 1)
	require.EqualValues(t, "GO-2026-0002", parsed.Statements[0].Vulnerability.Name)
	require.Equal(t, openvex.StatusAffected, parsed.Statements[0].Status)
}

func TestFileDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubectl")
	require.NoError(t, os.WriteFile(path, []byte("kubectl"), 0o600))

	sum := sha256.Sum256([]byte("kubectl"))

	digest, err := fileDigest(path)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(sum[:]), digest)
}
