package mmdb

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/oschwald/maxminddb-golang"
)

type geoip2Country struct {
	Country struct {
		IsoCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
}

// IPReader queries an IP database. An IPReader returned by IPInstance resolves
// the live global reader under the package lock for every lookup, so a
// concurrent update cannot close it mid-lookup. An IPReader built directly with
// a Reader uses that reader as-is.
type IPReader struct {
	*maxminddb.Reader
	databaseType
}

// ASNReader queries an ASN database. See IPReader for the two forms.
type ASNReader struct {
	*maxminddb.Reader
}

type GeoLite2 struct {
	AutonomousSystemNumber       uint32 `maxminddb:"autonomous_system_number"`
	AutonomousSystemOrganization string `maxminddb:"autonomous_system_organization"`
}

type IPInfo struct {
	ASN  string `maxminddb:"asn"`
	Name string `maxminddb:"name"`
}

func (r IPReader) LookupCode(ipAddress net.IP) []string {
	if r.Reader != nil {
		return lookupCode(r.Reader, r.databaseType, ipAddress)
	}
	ipMu.RLock()
	if !ipLoaded {
		ipMu.RUnlock()
		if err := ensureIPLoaded(); err != nil {
			return []string{}
		}
		ipMu.RLock()
	}
	defer ipMu.RUnlock()
	if !ipLoaded || ipReader == nil {
		return []string{}
	}
	return lookupCode(ipReader, ipType, ipAddress)
}

func lookupCode(reader *maxminddb.Reader, dbType databaseType, ipAddress net.IP) []string {
	switch dbType {
	case typeMaxmind:
		var country geoip2Country
		_ = reader.Lookup(ipAddress, &country)
		if country.Country.IsoCode == "" {
			return []string{}
		}
		return []string{strings.ToLower(country.Country.IsoCode)}

	case typeSing:
		var code string
		_ = reader.Lookup(ipAddress, &code)
		if code == "" {
			return []string{}
		}
		return []string{code}

	case typeMetaV0:
		var record any
		_ = reader.Lookup(ipAddress, &record)
		switch record := record.(type) {
		case string:
			return []string{record}
		case []any: // lookup returned type of slice is []any
			result := make([]string, 0, len(record))
			for _, item := range record {
				if code, ok := item.(string); ok {
					result = append(result, code)
				}
			}
			return result
		}
		return []string{}

	default:
		panic(fmt.Sprint("unknown geoip database type:", dbType))
	}
}

func (r ASNReader) LookupASN(ip net.IP) (string, string) {
	if r.Reader != nil {
		return lookupASN(r.Reader, ip)
	}
	asnMu.RLock()
	if !asnLoaded {
		asnMu.RUnlock()
		if err := ensureASNLoaded(); err != nil {
			return "", ""
		}
		asnMu.RLock()
	}
	defer asnMu.RUnlock()
	if !asnLoaded || asnReader == nil {
		return "", ""
	}
	return lookupASN(asnReader, ip)
}

func lookupASN(reader *maxminddb.Reader, ip net.IP) (string, string) {
	switch reader.Metadata.DatabaseType {
	case "GeoLite2-ASN", "DBIP-ASN-Lite (compat=GeoLite2-ASN)":
		var result GeoLite2
		_ = reader.Lookup(ip, &result)
		return strconv.FormatUint(uint64(result.AutonomousSystemNumber), 10), result.AutonomousSystemOrganization
	case "ipinfo generic_asn_free.mmdb":
		var result IPInfo
		if err := reader.Lookup(ip, &result); err != nil {
			return "", ""
		}
		asn := strings.TrimPrefix(result.ASN, "AS")
		if asn == "" {
			return "", ""
		}
		return asn, result.Name
	default:
		log.Warnln("Unsupported ASN type: %s", reader.Metadata.DatabaseType)
	}
	return "", ""
}
