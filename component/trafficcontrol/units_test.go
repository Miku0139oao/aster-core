package trafficcontrol

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/Miku0139oao/aster-core/common/yaml"

	"github.com/stretchr/testify/require"
)

func TestBitRateUnits(t *testing.T) {
	for _, test := range []struct {
		value string
		want  BitRate
	}{
		{"0", 0},
		{"0mbps", 0},
		{"64000", 64_000},
		{"64000bps", 64_000},
		{"64kbps", 64_000},
		{"64Kbps", 64_000},
		{"100mbps", 100_000_000},
		{"100Mbps", 100_000_000},
		{"100 mbps", 100_000_000},
		{" 100mbps ", 100_000_000},
		{"1gbps", 1_000_000_000},
		{"1Gbps", 1_000_000_000},
		{"9223372036854775807", math.MaxInt64},
		{"9223372036854775807bps", math.MaxInt64},
		{"9223372036gbps", 9_223_372_036_000_000_000},
	} {
		t.Run("accept "+test.value, func(t *testing.T) {
			parsed, err := ParseBitRate(test.value)
			require.NoError(t, err)
			require.Equal(t, test.want, parsed)

			var fromYAML RawPolicy
			require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("upload-bps: %q\n", test.value)), &fromYAML))
			require.Equal(t, test.want, fromYAML.UploadBPS)

			var fromJSON RawPolicy
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"upload-bps":%q}`, test.value)), &fromJSON))
			require.Equal(t, test.want, fromJSON.UploadBPS)
		})
	}

	for _, value := range []string{
		"", "   ", "mbps",
		"-1", "-1mbps", "+1", "+1mbps",
		"1.5", "1.5mbps", "1e6", "0x10", "1,000kbps", "1_000kbps",
		"100Bps", "100KBps", "100kBps", "100MBps", "100mBps", "100GBps", "100MiBps",
		"100B/s", "100KB/s", "100MB/s", "100GB/s", "100MiB/s",
		"100BPS", "100MBPS", "100mb", "100Mb/s", "100MB", "100MiB", "100tbps", "100mbps!", "100 m bps",
		"9223372036854775808", "9223372036854775808bps", "9223372037gbps", "99999999999999999999mbps",
	} {
		t.Run("reject "+value, func(t *testing.T) {
			_, err := ParseBitRate(value)
			require.Error(t, err)

			var fromYAML RawPolicy
			err = yaml.Unmarshal([]byte(fmt.Sprintf("id: edge\nupload-bps: %q\n", value)), &fromYAML)
			require.ErrorContains(t, err, "line 2:")
			require.Zero(t, fromYAML.UploadBPS)

			var fromJSON RawPolicy
			require.Error(t, json.Unmarshal([]byte(fmt.Sprintf(`{"upload-bps":%q}`, value)), &fromJSON))
			require.Zero(t, fromJSON.UploadBPS)
		})
	}

	t.Run("bytes per second names the bit unit", func(t *testing.T) {
		for value, unit := range map[string]string{
			"100Bps": "bps", "100KBps": "kbps", "100MBps": "mbps", "100MB/s": "mbps", "100MiB/s": "mbps", "1GB/s": "gbps",
		} {
			_, err := ParseBitRate(value)
			require.ErrorContains(t, err, "bytes per second", value)
			require.ErrorContains(t, err, "use "+unit+",", value)
		}
	})
}

func TestByteSizeUnits(t *testing.T) {
	for _, test := range []struct {
		value string
		want  ByteSize
	}{
		{"0", 0},
		{"0B", 0},
		{"42", 42},
		{"42B", 42},
		{"1KB", 1_000},
		{"1MB", 1_000_000},
		{"100GB", 100_000_000_000},
		{"1TB", 1_000_000_000_000},
		{"1KiB", 1 << 10},
		{"64MiB", 64 << 20},
		{"100GiB", 107_374_182_400},
		{"100 GiB", 107_374_182_400},
		{" 100GiB ", 107_374_182_400},
		{"1TiB", 1 << 40},
		{"9223372036854775807B", math.MaxInt64},
		{"8388607TiB", 8_388_607 << 40},
	} {
		t.Run("accept "+test.value, func(t *testing.T) {
			parsed, err := ParseByteSize(test.value)
			require.NoError(t, err)
			require.Equal(t, test.want, parsed)

			var fromYAML RawQuotaConfig
			require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("total-bytes: %q\n", test.value)), &fromYAML))
			require.Equal(t, test.want, fromYAML.TotalBytes)

			var fromJSON RawQuotaConfig
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"total-bytes":%q}`, test.value)), &fromJSON))
			require.Equal(t, test.want, fromJSON.TotalBytes)
		})
	}

	for _, value := range []string{
		"", "   ", "GiB",
		"-1", "-1GB", "+1GB",
		"1.5GiB", "1e6", "1,000MB", "1_000MB",
		"100b", "100kb", "100kB", "100Kb", "100gb", "100Gb", "100gib", "100Gib", "100GIB", "100G", "100Gi", "100PB",
		"100Bps", "100KBps", "100MBps", "100GBps", "100KB/s", "100MB/s", "100mbps",
		"9223372036854775808", "9223372036854775808B", "9223373TB", "8388608TiB",
	} {
		t.Run("reject "+value, func(t *testing.T) {
			_, err := ParseByteSize(value)
			require.Error(t, err)

			var fromYAML RawQuotaConfig
			err = yaml.Unmarshal([]byte(fmt.Sprintf("window: 1d\ntotal-bytes: %q\n", value)), &fromYAML)
			require.ErrorContains(t, err, "line 2:")
			require.Zero(t, fromYAML.TotalBytes)

			var fromJSON RawQuotaConfig
			require.Error(t, json.Unmarshal([]byte(fmt.Sprintf(`{"total-bytes":%q}`, value)), &fromJSON))
			require.Zero(t, fromJSON.TotalBytes)
		})
	}
}

// Plain YAML scalars are typed by the YAML resolver before they reach the unit
// parser, so unquoted values need their own cases.
func TestUnitsFromPlainYAML(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int64
	}{
		{"100000000", 100_000_000},
		{"1_000_000", 1_000_000},
		{"0x10", 16},
		{"1e6", 1_000_000},
		{"1.5e3", 1_500},
		{"0", 0},
		{"null", 0},
		{"-5", -5}, // rejected later, together with the rest of the policy
	} {
		t.Run("accept "+test.value, func(t *testing.T) {
			var rate RawPolicy
			require.NoError(t, yaml.Unmarshal([]byte("upload-bps: "+test.value+"\n"), &rate))
			require.Equal(t, BitRate(test.want), rate.UploadBPS)

			var quota RawQuotaConfig
			require.NoError(t, yaml.Unmarshal([]byte("total-bytes: "+test.value+"\n"), &quota))
			require.Equal(t, ByteSize(test.want), quota.TotalBytes)
		})
	}

	t.Run("accept units", func(t *testing.T) {
		var policy RawPolicy
		require.NoError(t, yaml.Unmarshal([]byte("upload-bps: 20 mbps\ndownload-bps: 100mbps\nquota:\n  total-bytes: 100GiB\n  upload-bytes: 0B\n"), &policy))
		require.Equal(t, BitRate(20_000_000), policy.UploadBPS)
		require.Equal(t, BitRate(100_000_000), policy.DownloadBPS)
		require.Equal(t, ByteSize(107_374_182_400), policy.Quota.TotalBytes)
		require.Zero(t, policy.Quota.UploadBytes)
	})

	for _, value := range []string{
		"1.5", "1e30", ".inf", "-.inf", ".nan", "true", "[1]", "{a: 1}",
		"9223372036854775808", "99999999999999999999", "!!int abc",
	} {
		t.Run("reject "+value, func(t *testing.T) {
			var rate RawPolicy
			require.ErrorContains(t, yaml.Unmarshal([]byte("id: edge\nupload-bps: "+value+"\n"), &rate), "line 2:")
			require.Zero(t, rate.UploadBPS)

			var quota RawQuotaConfig
			require.ErrorContains(t, yaml.Unmarshal([]byte("window: 1d\ntotal-bytes: "+value+"\n"), &quota), "line 2:")
			require.Zero(t, quota.TotalBytes)
		})
	}

	t.Run("every invalid value is reported", func(t *testing.T) {
		var policy RawPolicy
		err := yaml.Unmarshal([]byte("upload-bps: 10MBps\ndownload-bps: 100mbps\nquota:\n  total-bytes: 10gb\n"), &policy)
		require.ErrorContains(t, err, "line 1:")
		require.ErrorContains(t, err, "line 4:")
		require.Equal(t, BitRate(100_000_000), policy.DownloadBPS)
	})
}

func TestUnitsFromJSONNumbers(t *testing.T) {
	var policy RawPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"upload-bps":100000000,"download-bps":-5,"quota":{"total-bytes":107374182400}}`), &policy))
	require.Equal(t, BitRate(100_000_000), policy.UploadBPS)
	require.Equal(t, BitRate(-5), policy.DownloadBPS)
	require.Equal(t, ByteSize(107_374_182_400), policy.Quota.TotalBytes)

	rate, size := BitRate(7), ByteSize(7)
	require.NoError(t, rate.UnmarshalJSON([]byte("null")))
	require.NoError(t, size.UnmarshalJSON([]byte("null")))
	require.Equal(t, BitRate(7), rate, "null must leave the value untouched")
	require.Equal(t, ByteSize(7), size, "null must leave the value untouched")

	for _, value := range []string{"1.5", "true", "{}", "[1]", "9223372036854775808"} {
		require.Error(t, json.Unmarshal([]byte(`{"upload-bps":`+value+`}`), &RawPolicy{}), value)
		require.Error(t, json.Unmarshal([]byte(`{"total-bytes":`+value+`}`), &RawQuotaConfig{}), value)
	}
}

func TestUnitsEncodeAsIntegers(t *testing.T) {
	var policy RawPolicy
	require.NoError(t, yaml.Unmarshal([]byte("download-bps: 100mbps\nquota:\n  total-bytes: 100GiB\n"), &policy))

	encodedJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.JSONEq(t, `{"download-bps":100000000,"quota":{"total-bytes":107374182400}}`, string(encodedJSON))

	encodedYAML, err := yaml.Marshal(policy)
	require.NoError(t, err)
	require.Contains(t, string(encodedYAML), "download-bps: 100000000\n")
	require.Contains(t, string(encodedYAML), "total-bytes: 107374182400\n")
	require.NotContains(t, string(encodedYAML), "upload-bps", "unset values must stay omitted")
}
