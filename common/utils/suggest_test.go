package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestClosestName(t *testing.T) {
	general := []string{"port", "allow-lan", "mode", "log-level", "external-controller", "external-controller-tls"}
	for _, test := range []struct {
		name       string
		input      string
		candidates []string
		want       string
	}{
		{"underscore", "allow_lan", general, "allow-lan"},
		{"no separator", "allowlan", general, "allow-lan"},
		{"upper case", "Allow-LAN", general, "allow-lan"},
		{"missing letter", "external-controler", general, "external-controller"},
		{"swapped letters", "skip-cert-verfiy", []string{"sni", "skip-cert-verify", "fingerprint"}, "skip-cert-verify"},
		{"command", "genrate", []string{"generate", "age", "convert-ruleset"}, "generate"},
		{"two extra letters", "modeee", general, "mode"},
		{"already correct", "mode", general, "mode"},

		{"three edits", "external-contrlr", general, ""},
		{"unrelated", "made-up-section", general, ""},
		{"short and unrelated", "ab", []string{"cd"}, ""},
		{"empty", "", general, ""},
		{"only separators", "-_", []string{"a", "--"}, ""},
		{"no candidates", "mode", nil, ""},
		{"empty candidate", "a", []string{""}, ""},

		{"nearest wins", "prot", []string{"port", "proto"}, "proto"},
		{"first of equals wins", "porx", []string{"port", "pore"}, "port"},
		{"separators beat edits", "allow_lan", []string{"allow-lam", "allow_lam", "allow-lan"}, "allow-lan"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, ClosestName(test.input, test.candidates))
		})
	}
}
