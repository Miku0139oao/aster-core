package constant

import (
	"fmt"
	"strings"
)

var StackTypeMapping = map[string]TUNStack{
	strings.ToLower(TunGvisor.String()): TunGvisor,
	strings.ToLower(TunSystem.String()): TunSystem,
	strings.ToLower(TunMixed.String()):  TunMixed,
	strings.ToLower(TunMips.String()):   TunMips,
}

// tunStackNames lists the keys of StackTypeMapping in the order error messages
// show them.
var tunStackNames = []string{
	strings.ToLower(TunGvisor.String()),
	strings.ToLower(TunSystem.String()),
	strings.ToLower(TunMixed.String()),
	strings.ToLower(TunMips.String()),
}

const (
	TunGvisor TUNStack = iota
	TunSystem
	TunMixed
	TunMips
)

type TUNStack int

// UnmarshalText unserialize TUNStack
func (e *TUNStack) UnmarshalText(data []byte) error {
	mode, exist := StackTypeMapping[strings.ToLower(string(data))]
	if !exist {
		return fmt.Errorf("invalid tun stack %q, expected %s", data, strings.Join(tunStackNames, ", "))
	}
	*e = mode
	return nil
}

// MarshalText serialize TUNStack with json
func (e TUNStack) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

func (e TUNStack) String() string {
	switch e {
	case TunGvisor:
		return "gVisor"
	case TunSystem:
		return "System"
	case TunMixed:
		return "Mixed"
	case TunMips:
		return "Mips"
	default:
		return "unknown"
	}
}
