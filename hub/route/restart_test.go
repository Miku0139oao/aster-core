package route

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactArgs(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "no arguments", args: nil, want: []string{}},
		{
			name: "separate value",
			args: []string{"-secret", "value", "-d", "/etc/aster"},
			want: []string{"-secret", "***", "-d", "/etc/aster"},
		},
		{
			name: "two dashes",
			args: []string{"--secret", "value", "--age-secret-key=value"},
			want: []string{"--secret", "***", "--age-secret-key=***"},
		},
		{
			name: "every sensitive flag",
			args: []string{"-secret=a", "-age-secret-key=b", "-config=Yzo=", "-post-up=d e", "-post-down=f=g"},
			want: []string{"-secret=***", "-age-secret-key=***", "-config=***", "-post-up=***", "-post-down=***"},
		},
		{
			name: "every sensitive flag with a separate value",
			args: []string{"-secret", "a", "-age-secret-key", "b", "-config", "Yzo=", "-post-up", "d e", "-post-down", "f=g"},
			want: []string{"-secret", "***", "-age-secret-key", "***", "-config", "***", "-post-up", "***", "-post-down", "***"},
		},
		{
			name: "last flag without a value",
			args: []string{"-m", "-secret"},
			want: []string{"-m", "-secret"},
		},
		{
			name: "empty value",
			args: []string{"-secret=", "-config", "", "-t"},
			want: []string{"-secret=***", "-config", "***", "-t"},
		},
		{
			name: "flag in the place of a value",
			args: []string{"-secret", "-config", "Yzo=", "-m"},
			want: []string{"-secret", "***", "***", "-m"},
		},
		{
			name: "other flags are kept",
			args: []string{"-d", "/etc/aster", "-f", "config.yaml", "-ext-ctl=127.0.0.1:9090", "-secrets", "x", "secret", "y", "-m"},
			want: []string{"-d", "/etc/aster", "-f", "config.yaml", "-ext-ctl=127.0.0.1:9090", "-secrets", "x", "secret", "y", "-m"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := slices.Clone(test.args)
			require.Equal(t, test.want, redactArgs(test.args))
			require.Equal(t, original, test.args, "the arguments used for the restart must not change")
		})
	}
}
