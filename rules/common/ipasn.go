package common

import (
	"net/netip"
	"strings"

	"github.com/Miku0139oao/aster-core/component/geodata"
	"github.com/Miku0139oao/aster-core/component/mmdb"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

// lookupASN queries the live ASN database. Tests replace it.
var lookupASN = func(ip netip.Addr) (asn, organization string) {
	return mmdb.ASNInstance().LookupASN(ip.AsSlice())
}

type ASN struct {
	Base
	asn         string
	adapter     string
	noResolveIP bool
	isSourceIP  bool
}

func (a *ASN) Match(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string) {
	if !a.noResolveIP && !a.isSourceIP && helper.ResolveIP != nil {
		helper.ResolveIP()
	}

	ip, resolved := metadata.DstIP, &metadata.DstIPASN
	if a.isSourceIP {
		ip, resolved = metadata.SrcIP, &metadata.SrcIPASN
	}
	if !ip.IsValid() {
		return false, ""
	}

	// An earlier rule may have looked this address up already. The value is
	// "<asn> <organization>" and is not empty even when the address is unknown.
	if *resolved == "" {
		asn, aso := lookupASN(ip)
		*resolved = asn + " " + aso
	}
	asn, _, _ := strings.Cut(*resolved, " ")
	return a.asn == asn, a.adapter
}

func (a *ASN) RuleType() C.RuleType {
	if a.isSourceIP {
		return C.SrcIPASN
	}
	return C.IPASN
}

func (a *ASN) Adapter() string {
	return a.adapter
}

func (a *ASN) Payload() string {
	return a.asn
}

func (a *ASN) GetASN() string {
	return a.asn
}

func NewIPASN(asn string, adapter string, isSrc, noResolveIP bool) (*ASN, error) {
	return NewIPASNWithSettings(geodata.CurrentSettings(), asn, adapter, isSrc, noResolveIP)
}

// NewIPASNWithSettings builds an IP-ASN rule initializing the ASN database
// with the given settings. Configuration parsing passes the candidate settings
// here so parsing never depends on (or publishes) live globals.
func NewIPASNWithSettings(settings geodata.Settings, asn string, adapter string, isSrc, noResolveIP bool) (*ASN, error) {
	if err := settings.InitASN(); err != nil {
		log.Errorln("can't initial ASN: %s", err)
		return nil, err
	}

	return &ASN{
		Base:        Base{},
		asn:         asn,
		adapter:     adapter,
		noResolveIP: noResolveIP,
		isSourceIP:  isSrc,
	}, nil
}

var _ C.Rule = (*ASN)(nil)
