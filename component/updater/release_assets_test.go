package updater

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type releaseTarget struct {
	goos, goarch, goamd64, goarm, gomips string
	asset                                string
}

func readReleaseTargets(t *testing.T) []releaseTarget {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "build-targets.txt"))
	require.NoError(t, err)

	var targets []releaseTarget
	for i, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// group goos goarch goamd64 go386 goarm gomips output deb rpm pacman ndk
		fields := strings.Fields(line)
		require.Lenf(t, fields, 12, "line %d", i+1)
		for j, field := range fields {
			if field == "-" {
				fields[j] = ""
			}
		}
		require.NotEmptyf(t, fields[7], "line %d has no output name", i+1)
		targets = append(targets, releaseTarget{
			goos:    fields[1],
			goarch:  fields[2],
			goamd64: fields[3],
			goarm:   fields[5],
			gomips:  fields[6],
			asset:   "aster-core-" + fields[1] + "-" + fields[7],
		})
	}
	return targets
}

func TestBuildTargets(t *testing.T) {
	targets := readReleaseTargets(t)
	require.Len(t, targets, 45)

	assets := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		require.NotContains(t, assets, target.asset)
		assets[target.asset] = struct{}{}
	}

	// A build without an embedded asset name has to find its update as well.
	for _, target := range targets {
		goarm := target.goarm
		if goarm == "" {
			goarm = "7" // default of the Go toolchain
		}
		name := coreBaseName(target.goos, target.goarch, goarm, target.gomips, target.goamd64)
		require.Containsf(t, assets, name, "%s/%s", target.goos, target.goarch)
	}
}

// The unpacked name comes from the gzip header, which is why the release build
// must keep the original name there. Without one, the name of the archive is
// used, and that includes the version.
func TestGzipWithoutName(t *testing.T) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := writer.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	dir := t.TempDir()
	archive := filepath.Join(dir, "aster-core-linux-amd64-v1-alpha-main-0000000.gz")
	require.NoError(t, os.WriteFile(archive, buf.Bytes(), 0o600))

	outputName, err := DefaultCoreUpdater.gzFileUnpack(archive, dir, 0o600)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "aster-core-linux-amd64-v1-alpha-main-0000000"), outputName)
	require.NotEqual(t, coreBaseName("linux", "amd64", "", "", "v1"), filepath.Base(outputName))
	requireUpdaterFile(t, outputName, "payload")
}
