package updater

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

func TestCoreBaseName(t *testing.T) {
	fmt.Println("Core base name =", DefaultCoreUpdater.CoreBaseName())
}

func TestCoreBaseNameUsesEmbeddedReleaseAsset(t *testing.T) {
	previous := C.ReleaseAsset
	C.ReleaseAsset = "aster-core-linux-386-softfloat"
	t.Cleanup(func() { C.ReleaseAsset = previous })
	require.Equal(t, "aster-core-linux-386-softfloat", DefaultCoreUpdater.CoreBaseName())
}

func TestCoreBaseNameAndroidAMD64(t *testing.T) {
	tests := []struct {
		goos, goarch, goarm, gomips, goamd64 string
		want                                 string
	}{
		{goos: "android", goarch: "amd64", goamd64: "v1", want: "aster-core-android-amd64"},
		{goos: "android", goarch: "arm64", want: "aster-core-android-arm64-v8"},
		{goos: "android", goarch: "arm", goarm: "7", want: "aster-core-android-armv7"},
		{goos: "android", goarch: "386", want: "aster-core-android-386"},
		{goos: "linux", goarch: "amd64", goamd64: "v3", want: "aster-core-linux-amd64-v3"},
		{goos: "windows", goarch: "amd64", goamd64: "v1", want: "aster-core-windows-amd64-v1"},
		{goos: "linux", goarch: "arm64", want: "aster-core-linux-arm64"},
		{goos: "linux", goarch: "arm", goarm: "5", want: "aster-core-linux-armv5"},
		{goos: "linux", goarch: "mips", gomips: "softfloat", want: "aster-core-linux-mips-softfloat"},
		{goos: "linux", goarch: "mipsle", gomips: "hardfloat", want: "aster-core-linux-mipsle-hardfloat"},
		{goos: "linux", goarch: "riscv64", want: "aster-core-linux-riscv64"},
	}
	for _, test := range tests {
		t.Run(test.want, func(t *testing.T) {
			require.Equal(t, test.want, coreBaseName(test.goos, test.goarch, test.goarm, test.gomips, test.goamd64))
		})
	}
}

func TestOpenWrtVersionUsesPrerelease(t *testing.T) {
	tests := []struct {
		name        string
		channel     string
		version     string
		wantRelease bool
	}{
		{name: "OpenWrt package", version: "alpha-openwrt-20261227"},
		{name: "OpenWrt package from a commit", version: "alpha-main-f4b466d"},
		{name: "unknown channel", channel: "auto", version: "alpha-openwrt-20261227"},
		{name: "OpenWrt package with release channel", channel: "release", version: "alpha-openwrt-20261227", wantRelease: true},
		{name: "stable version", version: "v1.2.3", wantRelease: true},
		{name: "stable version with alpha channel", channel: "Alpha", version: "v1.2.3"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.wantRelease, useReleaseChannel(test.channel, test.version))
		})
	}
}

// newReleaseServer serves a release that contains content as the executable for
// the current platform.
func newReleaseServer(t *testing.T, version string, content []byte) *httptest.Server {
	t.Helper()
	baseName := DefaultCoreUpdater.CoreBaseName()
	packageName := baseName + "-" + version
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		packageName += ".zip"
		writer := zip.NewWriter(&buf)
		entry, err := writer.Create(baseName + ".exe")
		require.NoError(t, err)
		_, err = entry.Write(content)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
	} else {
		packageName += ".gz"
		writer := gzip.NewWriter(&buf)
		writer.Header.Name = baseName
		_, err := writer.Write(content)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
	}
	checksum := sha256.Sum256(buf.Bytes())
	files := map[string][]byte{
		"/version.txt":    []byte(version + "\n"),
		"/checksums.txt":  []byte(hex.EncodeToString(checksum[:]) + "  ./" + packageName + "\n"),
		"/" + packageName: buf.Bytes(),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestUpdateReplacesExecutable(t *testing.T) {
	const version = "alpha-main-1234567"
	_, currentPath, backupPath := newExecutableFixture(t)
	updateDir := filepath.Join(filepath.Dir(currentPath), "aster-update")
	server := newReleaseServer(t, version, []byte("downloaded"))
	updater := &CoreUpdater{}

	// newExecutableFixture leaves an update directory behind, like an update that
	// was interrupted. It must not block the next one.
	require.DirExists(t, updateDir)

	errCheck := errors.New("cannot run")
	stubExecutableHooks(t, func(path string) error {
		requireUpdaterFile(t, path, "downloaded")
		return errCheck
	})
	err := updater.update(currentPath, server.URL+"/", server.URL+"/version.txt", false, false)
	require.ErrorIs(t, err, errCheck)
	requireUpdaterFile(t, currentPath, "old")
	require.NoDirExists(t, updateDir)

	stubExecutableHooks(t, acceptExecutable)
	require.NoError(t, updater.update(currentPath, server.URL+"/", server.URL+"/version.txt", false, false))
	requireUpdaterFile(t, currentPath, "downloaded")
	requireUpdaterFile(t, backupPath, "old")
	require.NoDirExists(t, updateDir)
}

func TestCleanInterruptedKeepsRecentAndUnrelatedDirectories(t *testing.T) {
	workDir := t.TempDir()
	old := time.Now().Add(-interruptedUpdateAge - time.Minute)
	for name, modTime := range map[string]time.Time{
		"aster-update":        time.Now(),
		"aster-update-123":    old,
		"aster-update-456":    time.Now(),
		"aster-update-backup": old,
	} {
		dir := filepath.Join(workDir, name)
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "core"), []byte("x"), 0o600))
		require.NoError(t, os.Chtimes(dir, modTime, modTime))
	}

	new(CoreUpdater).cleanInterrupted(workDir)

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.Equal(t, []string{"aster-update-456", "aster-update-backup"}, names)
}

func TestParsePackageChecksum(t *testing.T) {
	content := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  ./aster-core.zip\n")
	checksum, err := parsePackageChecksum(content, "aster-core.zip")
	require.NoError(t, err)
	require.Equal(t, [sha256.Size]byte{
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
	}, checksum)
	require.Error(t, func() error {
		_, err := parsePackageChecksum(content, "missing.zip")
		return err
	}())
}

// The gzip header name comes from the downloaded archive, so it must never be
// able to place the unpacked file outside the update directory.
func TestGzFileUnpackContainsPathTraversal(t *testing.T) {
	outDir := t.TempDir()
	escaped := filepath.Join(filepath.Dir(outDir), "escaped-core")

	archive := filepath.Join(outDir, "core.gz")
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	writer.Header.Name = "../../../escaped-core"
	_, err := writer.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, os.WriteFile(archive, buf.Bytes(), 0o600))

	outputName, err := DefaultCoreUpdater.gzFileUnpack(archive, outDir, 0o600)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(outDir, "escaped-core"), outputName)
	require.NoFileExists(t, escaped)
}

func TestGzFileUnpackUsesArchiveName(t *testing.T) {
	outDir := t.TempDir()
	archive := filepath.Join(outDir, "core.gz")
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	writer.Header.Name = "aster-core"
	_, err := writer.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, os.WriteFile(archive, buf.Bytes(), 0o600))

	outputName, err := DefaultCoreUpdater.gzFileUnpack(archive, outDir, 0o600)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(outDir, "aster-core"), outputName)
	content, err := os.ReadFile(outputName)
	require.NoError(t, err)
	require.Equal(t, "payload", string(content))
}

func TestZipFileUnpackKeepsOutputInsideDirectory(t *testing.T) {
	outDir := t.TempDir()
	archive := filepath.Join(outDir, "core.zip")
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	entry, err := writer.Create("../../../escaped-core")
	require.NoError(t, err)
	_, err = entry.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, os.WriteFile(archive, buf.Bytes(), 0o600))

	outputName, err := DefaultCoreUpdater.zipFileUnpack(archive, outDir, 0o600)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(outDir, "escaped-core"), outputName)
	require.NoFileExists(t, filepath.Join(filepath.Dir(outDir), "escaped-core"))
}

func TestArchiveOutputPathRejectsUnusableNames(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../..", "/", "foo/..", "./"} {
		_, err := archiveOutputPath("/tmp/update", name)
		require.Errorf(t, err, "name %q must be rejected", name)
	}
}

func TestValidateReleaseUpdate(t *testing.T) {
	tests := []struct {
		name           string
		currentVersion string
		latestVersion  string
		force          bool
		wantError      bool
	}{
		{name: "upgrade", currentVersion: "v1.2.3", latestVersion: "v1.2.4"},
		{name: "upgrade without v prefix", currentVersion: "1.2.3", latestVersion: "1.3.0"},
		{name: "development build", currentVersion: "alpha-abcdef", latestVersion: "v1.2.3"},
		{name: "downgrade", currentVersion: "v1.2.3", latestVersion: "v1.2.2", wantError: true},
		{name: "forced downgrade", currentVersion: "v1.2.3", latestVersion: "v1.2.2", force: true},
		{name: "prerelease on stable channel", currentVersion: "v1.2.3", latestVersion: "v1.3.0-rc.1", wantError: true},
		{name: "build metadata on stable channel", currentVersion: "v1.2.3", latestVersion: "v1.3.0+build", wantError: true},
		{name: "invalid latest version", currentVersion: "v1.2.3", latestVersion: "latest", wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateReleaseUpdate(test.currentVersion, test.latestVersion, test.force)
			if test.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
