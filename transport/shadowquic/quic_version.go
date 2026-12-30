package shadowquic

import (
	"fmt"
	"strings"

	"github.com/metacubex/jls-quic-go"
)

func DefaultQUICVersions() []quic.Version {
	return []quic.Version{quic.Version1}
}

func ParseQUICVersionProfile(values []string) ([]quic.Version, []quic.Version, error) {
	versions := make([]quic.Version, 0, len(values))
	for _, value := range values {
		version, err := ParseQUICVersion(value)
		if err != nil {
			return nil, nil, err
		}
		versions = append(versions, version)
	}
	supported, versionNegotiation := NormalizeQUICVersionProfile(versions)
	return supported, versionNegotiation, nil
}

func CloneQUICVersions(versions []quic.Version) []quic.Version {
	if len(versions) == 0 {
		return nil
	}
	cloned := make([]quic.Version, len(versions))
	copy(cloned, versions)
	return cloned
}

func NormalizeQUICVersionProfile(versions []quic.Version) ([]quic.Version, []quic.Version) {
	supported := supportedQUICVersions(versions)
	if len(supported) == 0 {
		supported = DefaultQUICVersions()
	}
	return supported, CloneQUICVersions(supported)
}

func supportedQUICVersions(versions []quic.Version) []quic.Version {
	var supported []quic.Version
	for _, version := range versions {
		if !isSupportedQUICVersion(version) {
			continue
		}
		if !containsQUICVersion(supported, version) {
			supported = append(supported, version)
		}
	}
	return supported
}

func ParseQUICVersion(value string) (quic.Version, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case "v1", "1", "rfc9000", "rfc-9000":
		return quic.Version1, nil
	case "v2", "2", "rfc9369", "rfc-9369":
		return quic.Version2, nil
	}
	return 0, fmt.Errorf("unsupported QUIC version %q (supported: v1, v2)", value)
}

func isSupportedQUICVersion(version quic.Version) bool {
	return version == quic.Version1 || version == quic.Version2
}

func containsQUICVersion(versions []quic.Version, version quic.Version) bool {
	for _, v := range versions {
		if v == version {
			return true
		}
	}
	return false
}
