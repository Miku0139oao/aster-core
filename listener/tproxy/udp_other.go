//go:build !linux

package tproxy

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
)

func parseUDPOOB(oob []byte) (netip.AddrPort, uint8, error) {
	return netip.AddrPort{}, 0, errors.New("UDP redir not supported on current platform")
}

func dialUDP(network string, lAddr, rAddr netip.AddrPort) (*net.UDPConn, error) {
	return nil, errors.New("UDP redir not supported on current platform")
}

func readLocalUDP(rc syscall.RawConn, acquire func() []byte, release func([]byte)) ([]byte, error) {
	return nil, errors.New("UDP redir not supported on current platform")
}
