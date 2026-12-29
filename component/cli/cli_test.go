package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/aster-core/component/age"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// environment lists every variable that sets a flag.
var environment = []string{
	"CLASH_HOME_DIR",
	"CLASH_CONFIG_FILE",
	"CLASH_CONFIG_STRING",
	"CLASH_AGE_SECRET_KEY",
	"CLASH_OVERRIDE_EXTERNAL_UI_DIR",
	"CLASH_OVERRIDE_EXTERNAL_CONTROLLER",
	"CLASH_OVERRIDE_EXTERNAL_CONTROLLER_TLS",
	"CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX",
	"CLASH_OVERRIDE_EXTERNAL_CONTROLLER_PIPE",
	"CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK",
	"CLASH_OVERRIDE_SECRET",
	"CLASH_POST_UP",
	"CLASH_POST_DOWN",
	"CLASH_KEEP_RUNNING",
}

// logBuffer can be written to by background logging while a test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newTestHome returns an empty home directory, clears the environment and
// restores the process-wide settings that a run changes.
func newTestHome(t *testing.T) string {
	t.Helper()
	for _, name := range environment {
		t.Setenv(name, "")
	}
	home, configFile := C.Path.HomeDir(), C.Path.Config()
	t.Cleanup(func() {
		C.SetHomeDir(home)
		C.SetConfig(configFile)
		age.SetGlobalSecretKeys()
	})
	return t.TempDir()
}

func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stdout) })
	return logs
}

func runCLI(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errOut logBuffer
	code = Run(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestUnknownCommand(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		hint string
	}{
		{"misspelled", []string{"genrate", "uuid"}, `unknown command "genrate" (did you mean "generate"?)`},
		{"separator", []string{"convert_links"}, `unknown command "convert_links" (did you mean "convert-links"?)`},
		{"unrelated", []string{"config.yaml"}, `unknown command "config.yaml"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := filepath.Join(newTestHome(t), "home")
			t.Setenv("CLASH_HOME_DIR", home)

			code, stdout, stderr := runCLI("", test.args...)
			assert.Equal(t, exitUsage, code)
			assert.Empty(t, stdout)
			assert.Equal(t, test.hint+"\nRun 'aster-core help' for usage.\n", stderr)
			assert.NoDirExists(t, home, "the core must not start")
		})
	}
}

func TestCommandExitCodes(t *testing.T) {
	home := newTestHome(t)
	missing := filepath.Join(home, "missing.yaml")
	target := filepath.Join(home, "target.mrs")

	for _, test := range []struct {
		name string
		args []string
		code int
	}{
		{"generate", []string{"generate", "uuid"}, exitOK},
		{"generate without kind", []string{"generate"}, exitUsage},
		{"generate unknown kind", []string{"generate", "uuidd"}, exitUsage},
		{"age without command", []string{"age"}, exitUsage},
		{"age missing arguments", []string{"age", "convert"}, exitUsage},
		{"age invalid key", []string{"age", "convert", "invalid"}, exitFailure},
		{"convert-ruleset missing arguments", []string{"convert-ruleset", "domain"}, exitUsage},
		{"convert-ruleset missing source", []string{"convert-ruleset", "domain", "yaml", missing, target}, exitFailure},
		{"convert-links without source", []string{"convert-links"}, exitUsage},
		{"convert-links missing source", []string{"convert-links", missing}, exitFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, stdout, stderr := runCLI("", test.args...)
			assert.Equal(t, test.code, code)
			if test.code == exitOK {
				assert.NotEmpty(t, stdout)
				assert.Empty(t, stderr)
			} else {
				assert.Empty(t, stdout)
				assert.NotEmpty(t, stderr)
			}
		})
	}
	assert.NoFileExists(t, target)
}

func TestHelpListsCommandsAndFlags(t *testing.T) {
	newTestHome(t)

	code, help, stderr := runCLI("", "help")
	assert.Equal(t, exitOK, code)
	assert.Empty(t, stderr)
	for _, text := range []string{
		"generate <kind>", "age <command>", "convert-ruleset ", "convert-links ", "help", "version",
		"-ext-ctl ", "-keep-running", "-strict", "-test-format format",
	} {
		assert.Contains(t, help, text)
	}

	code, stdout, stderr := runCLI("", "-h")
	assert.Equal(t, exitOK, code)
	assert.Empty(t, stdout)
	assert.Equal(t, help, stderr)
}

func TestHelpHidesCredentials(t *testing.T) {
	newTestHome(t)
	t.Setenv("CLASH_OVERRIDE_SECRET", "environment-secret")
	t.Setenv("CLASH_AGE_SECRET_KEY", "environment-key")
	t.Setenv("CLASH_CONFIG_STRING", "environment-config")

	_, help, _ := runCLI("", "help")
	assert.NotContains(t, help, "environment-")

	opts, err := parseOptions(nil, &logBuffer{})
	require.NoError(t, err)
	assert.Equal(t, "environment-secret", opts.secret)
	assert.Equal(t, "environment-key", opts.ageSecretKey)
	assert.Equal(t, "environment-config", opts.configString)
}

func TestVersion(t *testing.T) {
	newTestHome(t)
	code, stdout, _ := runCLI("", "-v")
	assert.Equal(t, exitOK, code)
	assert.True(t, strings.HasPrefix(stdout, "Mihomo Meta "+C.Version+" "), stdout)

	code, fromCommand, _ := runCLI("", "version")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, stdout, fromCommand)
}

func TestInvalidFlags(t *testing.T) {
	newTestHome(t)
	for _, args := range [][]string{
		{"-no-such-flag"},
		{"-ext-ctl-routing-mark", "text"},
		{"-t", "-test-format", "xml"},
	} {
		code, stdout, stderr := runCLI("", args...)
		assert.Equal(t, exitUsage, code, args)
		assert.Empty(t, stdout, args)
		assert.NotEmpty(t, stderr, args)
	}
}

func TestOptionsFromEnvironment(t *testing.T) {
	newTestHome(t)
	t.Setenv("CLASH_HOME_DIR", "from-environment")
	t.Setenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER", "127.0.0.1:9090")
	t.Setenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK", "42")
	t.Setenv("CLASH_KEEP_RUNNING", "true")

	opts, err := parseOptions([]string{"-d", "from-flag"}, &logBuffer{})
	require.NoError(t, err)
	assert.Equal(t, "from-flag", opts.homeDir)
	assert.Equal(t, "127.0.0.1:9090", opts.externalController)
	assert.Equal(t, 42, opts.externalControllerRoutingMark)
	assert.True(t, opts.keepRunning)
	assert.Len(t, opts.overrides(), 2)

	opts, err = parseOptions([]string{"-keep-running=false"}, &logBuffer{})
	require.NoError(t, err)
	assert.Equal(t, "from-environment", opts.homeDir)
	assert.False(t, opts.keepRunning)
}

func TestExtraArgumentsAreIgnored(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	writeConfig(t, home, "config.yaml", validConfig)

	code, _, _ := runCLI("", "-d", home, "-t", "leftover")
	assert.Equal(t, exitOK, code)
	assert.Contains(t, logs.String(), "leftover")
}
