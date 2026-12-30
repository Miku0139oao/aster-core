package constant

import (
	"fmt"
	"strconv"
	"strings"
)

// DNSModeMapping is a mapping for EnhancedMode enum
var DNSModeMapping = map[string]DNSMode{
	DNSNormal.String():  DNSNormal,
	DNSFakeIP.String():  DNSFakeIP,
	DNSMapping.String(): DNSMapping,
}

// dnsModeNames lists the keys of DNSModeMapping in the order error messages show
// them.
var dnsModeNames = []string{DNSNormal.String(), DNSFakeIP.String(), DNSMapping.String()}

const (
	DNSNormal DNSMode = iota
	DNSFakeIP
	DNSMapping
	DNSHosts
)

type DNSMode int

// UnmarshalText unserialize EnhancedMode
func (e *DNSMode) UnmarshalText(data []byte) error {
	mode, exist := DNSModeMapping[strings.ToLower(string(data))]
	if !exist {
		return fmt.Errorf("invalid enhanced-mode %q, expected %s", data, strings.Join(dnsModeNames, ", "))
	}
	*e = mode
	return nil
}

// MarshalText serialize EnhancedMode
func (e DNSMode) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

// AppendText is the allocation-free counterpart of the TextMarshaler path
// encoding/json uses for this field once per connection per snapshot. It must
// emit exactly what json.Marshal of the value emits, which for a TextMarshaler
// is the quoted text; TestAppendTextMatchesMarshalJSON enforces that.
func (e DNSMode) AppendText(b []byte) ([]byte, error) {
	return strconv.AppendQuote(b, e.String()), nil
}

func (e DNSMode) String() string {
	switch e {
	case DNSNormal:
		return "normal"
	case DNSFakeIP:
		return "fake-ip"
	case DNSMapping:
		return "redir-host"
	case DNSHosts:
		return "hosts"
	default:
		return "unknown"
	}
}

type DNSPrefer int

const (
	DualStack DNSPrefer = iota
	IPv4Only
	IPv6Only
	IPv4Prefer
	IPv6Prefer
)

var dnsPreferMap = map[string]DNSPrefer{
	DualStack.String():  DualStack,
	IPv4Only.String():   IPv4Only,
	IPv6Only.String():   IPv6Only,
	IPv4Prefer.String(): IPv4Prefer,
	IPv6Prefer.String(): IPv6Prefer,
}

func (d DNSPrefer) String() string {
	switch d {
	case DualStack:
		return "dual"
	case IPv4Only:
		return "ipv4"
	case IPv6Only:
		return "ipv6"
	case IPv4Prefer:
		return "ipv4-prefer"
	case IPv6Prefer:
		return "ipv6-prefer"
	default:
		return "dual"
	}
}

func (d DNSPrefer) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

func (d *DNSPrefer) UnmarshalText(data []byte) error {
	p, exist := dnsPreferMap[strings.ToLower(string(data))]
	if !exist {
		p = DualStack
	}
	*d = p
	return nil
}

// FilterModeMapping is a mapping for FilterMode enum
var FilterModeMapping = map[string]FilterMode{
	FilterBlackList.String(): FilterBlackList,
	FilterWhiteList.String(): FilterWhiteList,
	FilterRule.String():      FilterRule,
}

// filterModeNames lists the keys of FilterModeMapping in the order error
// messages show them.
var filterModeNames = []string{FilterBlackList.String(), FilterWhiteList.String(), FilterRule.String()}

type FilterMode int

const (
	FilterBlackList FilterMode = iota
	FilterWhiteList
	FilterRule
)

func (e FilterMode) String() string {
	switch e {
	case FilterBlackList:
		return "blacklist"
	case FilterWhiteList:
		return "whitelist"
	case FilterRule:
		return "rule"
	default:
		return "unknown"
	}
}

func (e FilterMode) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

func (e *FilterMode) UnmarshalText(data []byte) error {
	mode, exist := FilterModeMapping[strings.ToLower(string(data))]
	if !exist {
		return fmt.Errorf("invalid fake-ip-filter-mode %q, expected %s", data, strings.Join(filterModeNames, ", "))
	}
	*e = mode
	return nil
}

type HTTPVersion string

const (
	// HTTPVersion11 is HTTP/1.1.
	HTTPVersion11 HTTPVersion = "http/1.1"
	// HTTPVersion2 is HTTP/2.
	HTTPVersion2 HTTPVersion = "h2"
	// HTTPVersion3 is HTTP/3.
	HTTPVersion3 HTTPVersion = "h3"
)
