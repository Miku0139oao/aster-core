package xhttp

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBrowserVersionWithOldClock(t *testing.T) {
	// The generators are randomized, so every clock is sampled many times.
	const samples = 500

	testCases := []struct {
		now       time.Time
		chrome    Range
		firefox   Range
		curlMinor Range
	}{
		{
			now:       time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
			chrome:    Range{Min: 144, Max: 144},
			firefox:   Range{Min: 128, Max: 128},
			curlMinor: Range{Min: 0, Max: 0},
		},
		{
			now:       time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC),
			chrome:    Range{Min: 144, Max: 144},
			firefox:   Range{Min: 128, Max: 128},
			curlMinor: Range{Min: 0, Max: 0},
		},
		{
			// A correct clock is not affected by the lower bounds.
			now:       time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC),
			chrome:    Range{Min: 149, Max: 152},
			firefox:   Range{Min: 154, Max: 156},
			curlMinor: Range{Min: 20, Max: 23},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.now.Format(time.DateOnly), func(t *testing.T) {
			for range samples {
				chrome := chromeVersionAt(testCase.now)
				require.GreaterOrEqual(t, chrome, testCase.chrome.Min)
				require.LessOrEqual(t, chrome, testCase.chrome.Max)

				firefox := firefoxVersionAt(testCase.now)
				require.GreaterOrEqual(t, firefox, testCase.firefox.Min)
				require.LessOrEqual(t, firefox, testCase.firefox.Max)

				curl := curlVersionAt(testCase.now)
				var curlMinor int
				_, err := fmt.Sscanf(curl, "8.%d.0", &curlMinor)
				require.NoError(t, err, curl)
				require.GreaterOrEqual(t, curlMinor, testCase.curlMinor.Min)
				require.LessOrEqual(t, curlMinor, testCase.curlMinor.Max)

				for forkName, brand := range map[string]string{
					"chrome": "Google Chrome",
					"edge":   "Microsoft Edge",
				} {
					var brands string
					require.NotPanics(t, func() {
						brands = getGreasedChUa(chrome, forkName)
					})
					require.Contains(t, brands, fmt.Sprintf(`"Chromium";v="%d"`, chrome))
					require.Contains(t, brands, fmt.Sprintf(`"%s";v="%d"`, brand, chrome))
				}
			}
		})
	}
}
