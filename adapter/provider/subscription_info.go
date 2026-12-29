package provider

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/log"
)

type SubscriptionInfo struct {
	Upload   int64
	Download int64
	Total    int64
	Expire   int64
}

func NewSubscriptionInfo(userinfo string) (si *SubscriptionInfo) {
	userinfo = strings.ReplaceAll(strings.ToLower(userinfo), " ", "")
	si = new(SubscriptionInfo)

	for _, field := range strings.Split(userinfo, ";") {
		name, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}

		intValue, err := parseValue(value)
		if err != nil {
			log.Warnln("[Provider] get subscription-userinfo: %s", err)
			continue
		}

		switch name {
		case "upload":
			si.Upload = intValue
		case "download":
			si.Download = intValue
		case "total":
			si.Total = intValue
		case "expire":
			si.Expire = intValue
		}
	}
	return si
}

func parseValue(value string) (int64, error) {
	if intValue, err := strconv.ParseInt(value, 10, 64); err == nil {
		return intValue, nil
	}

	if floatValue, err := strconv.ParseFloat(value, 64); err == nil {
		// 2^63 is the first float64 value above math.MaxInt64, so the check is
		// exclusive on the upper bound.
		const maxInt64ExclusiveFloat = 9223372036854775808.0
		if math.IsNaN(floatValue) || math.IsInf(floatValue, 0) || floatValue < math.MinInt64 || floatValue >= maxInt64ExclusiveFloat || math.Trunc(floatValue) != floatValue {
			return 0, fmt.Errorf("failed to parse value '%s'", value)
		}
		return int64(floatValue), nil
	}

	return 0, fmt.Errorf("failed to parse value '%s'", value)
}
