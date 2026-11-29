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

package vex

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

type scanSourceFunc func(context.Context, string, string, Platform) ([]byte, error)

func (f scanSourceFunc) ScanSource(ctx context.Context, dir, pattern string, platform Platform) ([]byte, error) {
	return f(ctx, dir, pattern, platform)
}

func scanPlatform(goos, goarch string, cgo bool) Platform {
	return Platform{GOOS: goos, GOARCH: goarch, CGOEnabled: cgo}
}

var linuxScan = scanPlatform("linux", "amd64", false)

func TestScanSource(t *testing.T) {
	t.Parallel()

	var gotSourceDir, gotPattern string

	scanner := NewScanner()
	scanner.SetImpl(scanSourceFunc(func(_ context.Context, sourceDir, pattern string, platform Platform) ([]byte, error) {
		gotSourceDir, gotPattern = sourceDir, pattern

		require.Equal(t, linuxScan, platform)

		return []byte(`{"@context":"https://openvex.dev/ns/v0.2.0"}`), nil
	}))

	result, err := scanner.RunScan(context.Background(), " /src/kubernetes ", " ./cmd/kube-apiserver ", linuxScan)
	require.NoError(t, err)
	require.JSONEq(t, `{"@context":"https://openvex.dev/ns/v0.2.0"}`, string(result))
	require.Equal(t, "/src/kubernetes", gotSourceDir)
	require.Equal(t, "./cmd/kube-apiserver", gotPattern)
}

func TestScanSourceError(t *testing.T) {
	t.Parallel()

	scanErr := errors.New("scan failed")
	scanner := NewScanner()
	scanner.SetImpl(scanSourceFunc(func(context.Context, string, string, Platform) ([]byte, error) {
		return nil, scanErr
	}))

	_, err := scanner.RunScan(context.Background(), "/src/kubernetes", "./cmd/kube-apiserver", linuxScan)
	require.ErrorIs(t, err, scanErr)
}

func TestScanSourceRequiresInputs(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		sourceDir string
		pattern   string
		platform  Platform
		want      string
		calls     int
	}{
		"source directory": {pattern: "./cmd/kube-apiserver", want: "source directory is required"},
		"source pattern":   {sourceDir: "/src/kubernetes", want: "source pattern is required"},
		"empty platform":   {sourceDir: "/src/kubernetes", pattern: "./cmd/kube-apiserver", want: "scan GOOS and GOARCH are required"},
		"missing GOOS":     {sourceDir: "/src/kubernetes", pattern: "./cmd/kube-apiserver", platform: Platform{GOARCH: "amd64"}, want: "scan GOOS and GOARCH are required"},
		"missing GOARCH":   {sourceDir: "/src/kubernetes", pattern: "./cmd/kube-apiserver", platform: Platform{GOOS: "linux"}, want: "scan GOOS and GOARCH are required"},
		"no errors":        {sourceDir: "/src/kubernetes", pattern: "./cmd/kube-apiserver", platform: linuxScan, calls: 1},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			scanner := NewScanner()
			scanner.SetImpl(scanSourceFunc(func(context.Context, string, string, Platform) ([]byte, error) {
				calls++

				return nil, nil
			}))

			_, err := scanner.RunScan(context.Background(), tc.sourceDir, tc.pattern, tc.platform)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.want)
			}

			require.Equal(t, tc.calls, calls)
		})
	}
}

func TestGovulncheckEnv(t *testing.T) {
	t.Setenv("GOOS", "darwin")
	t.Setenv("GOARCH", "arm64")
	t.Setenv("CGO_ENABLED", "1")
	t.Setenv("GOPROXY", "off")
	t.Setenv("CC", "host-cc")
	t.Setenv("KUBE_LINUX_PPC64LE_CC", "release-ppc64le-cc")

	env := govulncheckEnv(scanPlatform("windows", "amd64", false))
	require.Subset(t, env, []string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0", "CC=host-cc", "GOPROXY=off"})

	for _, host := range []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=1"} {
		require.NotContains(t, env, host)
	}

	// A target compiler override only applies when cgo is enabled.
	env = govulncheckEnv(scanPlatform("linux", "ppc64le", false))
	require.Contains(t, env, "CC=host-cc")
	require.NotContains(t, env, "CC=release-ppc64le-cc")

	env = govulncheckEnv(scanPlatform("linux", "ppc64le", true))
	require.Subset(t, env, []string{"GOOS=linux", "GOARCH=ppc64le", "CGO_ENABLED=1", "CC=release-ppc64le-cc"})
	require.NotContains(t, env, "CC=host-cc")
}

func TestGovulncheckEnvCrossCompiler(t *testing.T) {
	t.Setenv("CC", "host-cc")
	t.Setenv("KUBE_LINUX_ARM64_CC", "")
	t.Setenv("KUBE_LINUX_PPC64LE_CC", "")

	arch, cc := "arm64", "aarch64-linux-gnu-gcc"
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		arch, cc = "ppc64le", "powerpc64le-linux-gnu-gcc"
	}

	env := govulncheckEnv(scanPlatform("linux", arch, true))
	require.Contains(t, env, "CC="+cc)
	require.NotContains(t, env, "CC=host-cc")
}

func TestGovulncheckSelectsPlatformSource(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/platform\n\ngo 1.24.0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main_windows_amd64.go"), []byte("package main\nfunc main() {}\n"), 0o600))
	db := (&url.URL{Scheme: "file", Path: filepath.ToSlash(t.TempDir())}).String()
	args := append([]string{"-db", db}, govulncheckArgs(root, ".")...)

	var stdout, stderr bytes.Buffer

	err := runGovulncheck(context.Background(), args, govulncheckEnv(scanPlatform("windows", "amd64", false)), &stdout, &stderr)
	require.NoError(t, err, stderr.String())
	require.Contains(t, stdout.String(), "https://openvex.dev/ns/v0.2.0")

	err = runGovulncheck(context.Background(), args, govulncheckEnv(linuxScan), &stdout, &stderr)
	require.ErrorContains(t, err, "build constraints exclude all Go files")
}

func TestGovulncheckArgs(t *testing.T) {
	t.Parallel()

	require.Equal(t, []string{
		"-format=openvex",
		"-mode=source",
		"-C", "/src/kubernetes",
		"./cmd/kube-apiserver",
	}, govulncheckArgs("/src/kubernetes", "./cmd/kube-apiserver"))
}

func TestScanError(t *testing.T) {
	t.Parallel()

	err := scanError("./cmd/kube-apiserver", errors.New("scan failed"), "scanner details\n")
	require.ErrorContains(t, err, `running govulncheck for "./cmd/kube-apiserver"`)
	require.ErrorContains(t, err, "scan failed")
	require.ErrorContains(t, err, "scanner details")

	err = scanError("./cmd/kube-apiserver", errors.New("scan failed"), "  ")
	require.ErrorContains(t, err, `running govulncheck for "./cmd/kube-apiserver"`)
	require.NotContains(t, err.Error(), "scanner details")
}
