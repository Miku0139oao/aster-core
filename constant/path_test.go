package constant

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPath(t *testing.T) {
	assert.False(t, (&path{}).IsSafePath("/usr/share/metacubexd/"))
	assert.True(t, (&path{
		safePaths: []string{"/usr/share/metacubexd"},
	}).IsSafePath("/usr/share/metacubexd/"))

	assert.False(t, (&path{}).IsSafePath("../metacubexd/"))
	assert.True(t, (&path{
		homeDir:   "/usr/share/mihomo",
		safePaths: []string{"/usr/share/metacubexd"},
	}).IsSafePath("../metacubexd/"))
	assert.False(t, (&path{
		homeDir:   "/usr/share/mihomo",
		safePaths: []string{"/usr/share/ycad"},
	}).IsSafePath("../metacubexd/"))

	assert.False(t, (&path{}).IsSafePath("/opt/mykeys/key1.key"))
	assert.True(t, (&path{
		safePaths: []string{"/opt/mykeys"},
	}).IsSafePath("/opt/mykeys/key1.key"))
	assert.True(t, (&path{
		safePaths: []string{"/opt/mykeys/"},
	}).IsSafePath("/opt/mykeys/key1.key"))
	assert.True(t, (&path{
		safePaths: []string{"/opt/mykeys/key1.key"},
	}).IsSafePath("/opt/mykeys/key1.key"))

	assert.True(t, (&path{}).IsSafePath("key1.key"))
	assert.True(t, (&path{}).IsSafePath("./key1.key"))
	assert.True(t, (&path{}).IsSafePath("./mykey/key1.key"))
	assert.True(t, (&path{}).IsSafePath("./mykey/../key1.key"))
	assert.False(t, (&path{}).IsSafePath("./mykey/../../key1.key"))
}

func TestContainsCoreFiles(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configDir := filepath.Join(root, "etc", "aster")
	safePath := filepath.Join(root, "share", "dashboard")
	for _, dir := range []string{filepath.Join(home, "ui"), configDir, safePath} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	configFile := filepath.Join(configDir, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, nil, 0o600))

	contained := []string{
		"", ".", "./", "ui/..", "..",
		home, home + string(filepath.Separator), root, filepath.Dir(root),
		configDir, filepath.Dir(configDir),
	}
	if runtime.GOOS == "windows" {
		contained = append(contained, strings.ToUpper(home))
	}
	separate := []string{
		"ui", "./ui", "missing", "missing/ui",
		filepath.Join(home, "ui"),
		home + "-ui",
		filepath.Join(configDir, "ui"),
		safePath, filepath.Join(safePath, "dist"), filepath.Dir(safePath),
	}

	for _, allowUnsafePath := range []bool{false, true} {
		p := &path{
			homeDir:         home,
			configFile:      configFile,
			allowUnsafePath: allowUnsafePath,
			safePaths:       []string{safePath},
		}
		for _, dir := range contained {
			assert.True(t, p.ContainsCoreFiles(dir), "%q with allowUnsafePath=%t", dir, allowUnsafePath)
		}
		for _, dir := range separate {
			assert.False(t, p.ContainsCoreFiles(dir), "%q with allowUnsafePath=%t", dir, allowUnsafePath)
		}
	}

	t.Run("safe path above home", func(t *testing.T) {
		p := &path{homeDir: home, configFile: "config.yaml", safePaths: []string{root}}
		assert.True(t, p.ContainsCoreFiles(root))
		// Only the home directory counts while the configuration file is relative.
		assert.False(t, p.ContainsCoreFiles(configDir))
	})

	t.Run("symbolic links", func(t *testing.T) {
		links := t.TempDir()
		link := func(name, target string) string {
			path := filepath.Join(links, name)
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("symbolic links are not available: %v", err)
			}
			return path
		}
		homeLink := link("home", home)
		rootLink := link("root", root)
		uiLink := link("ui", filepath.Join(home, "ui"))

		p := &path{homeDir: home, configFile: configFile}
		assert.True(t, p.ContainsCoreFiles(homeLink))
		assert.True(t, p.ContainsCoreFiles(rootLink))
		assert.False(t, p.ContainsCoreFiles(uiLink))

		p = &path{homeDir: homeLink, configFile: "config.yaml"}
		assert.True(t, p.ContainsCoreFiles("."))
		assert.True(t, p.ContainsCoreFiles(home))
		assert.True(t, p.ContainsCoreFiles(root))
		assert.False(t, p.ContainsCoreFiles("ui"))
		assert.False(t, p.ContainsCoreFiles(filepath.Join(home, "ui")))

		// The secrets are where the configuration file really is.
		p = &path{homeDir: home, configFile: link("config.yaml", configFile)}
		assert.True(t, p.ContainsCoreFiles(configDir))
		assert.True(t, p.ContainsCoreFiles(links))
		assert.False(t, p.ContainsCoreFiles(safePath))
	})
}
