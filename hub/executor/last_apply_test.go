package executor

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// failingStore makes applying fail after parsing succeeded: the store cannot be
// opened because its path is a directory, see newFailingStore.
const failingStore = `traffic-control:
  enabled: true
  store: tc-store
`

func newFailingStore(t *testing.T, home string) {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(home, "tc-store"), 0o700))
}

func TestApplyResultIsRecorded(t *testing.T) {
	home := newApplyTest(t)
	newFailingStore(t, home)
	valid := testGeneral + matchDirect
	validPath := filepath.Join(home, "valid.yaml")
	require.NoError(t, os.WriteFile(validPath, []byte(valid), 0o600))

	tests := []struct {
		name       string
		apply      func() error
		wantOK     bool
		parseError bool
	}{
		{
			name:       "invalid content",
			apply:      func() error { return ApplyFromBytes([]byte("port: [not-an-int\n"), false) },
			parseError: true,
		},
		{
			name:   "valid content",
			apply:  func() error { return ApplyFromBytes([]byte(valid), false) },
			wantOK: true,
		},
		{
			name:       "missing file",
			apply:      func() error { return ApplyFromPath(filepath.Join(home, "missing.yaml"), false) },
			parseError: true,
		},
		{
			name:   "valid file",
			apply:  func() error { return ApplyFromPath(validPath, false) },
			wantOK: true,
		},
		{
			name:  "valid content that cannot be applied",
			apply: func() error { return ApplyFromBytes([]byte(valid+failingStore), false) },
		},
		{
			name:   "parsed configuration",
			apply:  func() error { return ApplyConfig(parseYAML(t, valid), false) },
			wantOK: true,
		},
		{
			name:  "parsed configuration that cannot be applied",
			apply: func() error { return ApplyConfig(parseYAML(t, valid+failingStore), false) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lastApply.Store(nil)
			require.Zero(t, LastApply())

			before := time.Now().Unix()
			err := test.apply()
			result := LastApply()
			require.GreaterOrEqual(t, result.At, before)
			require.LessOrEqual(t, result.At, time.Now().Unix())
			require.Equal(t, test.wantOK, result.OK)
			if test.wantOK {
				require.NoError(t, err)
				require.Empty(t, result.Error)
				return
			}
			require.Error(t, err)
			require.Equal(t, err.Error(), result.Error)
			var parseErr *ParseError
			if test.parseError {
				require.ErrorAs(t, err, &parseErr)
			} else {
				require.NotErrorAs(t, err, &parseErr)
			}
		})
	}
}

func TestShutdownAfterFailedApply(t *testing.T) {
	home := newApplyTest(t)
	newFailingStore(t, home)
	stopped := 0
	previousStop := stopGeoUpdater
	stopGeoUpdater = func() { stopped++ }
	t.Cleanup(func() { stopGeoUpdater = previousStop })

	shutdown := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			Shutdown()
		}()
		select {
		case <-done:
		case <-time.After(eventTimeout):
			t.Fatal("shutdown did not finish in time")
		}
	}

	shutdown() // before anything was applied
	require.Error(t, ApplyConfig(parseYAML(t, testGeneral+matchDirect+failingStore), false))
	shutdown()
	shutdown()
	require.Equal(t, 3, stopped)

	applyYAML(t, testGeneral+matchDirect)
}
