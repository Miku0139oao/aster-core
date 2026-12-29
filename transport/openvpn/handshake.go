package openvpn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"
)

// startControlRetransmit resends unacknowledged control messages every
// ControlRetransmitDelay until stop is called or ctx ends. It covers one TLS
// epoch and does nothing over TCP. A transport failure is passed to fail; a
// failure caused by stop or ctx is not. stop returns when nothing is being resent
// anymore, and may be called more than once.
func (c *Client) startControlRetransmit(ctx context.Context, fail context.CancelCauseFunc) (stop func()) {
	if c.config.Proto != ProtoUDP {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(ControlRetransmitDelay)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := c.control.RetransmitPending(ctx); err != nil {
				if ctx.Err() == nil {
					fail(fmt.Errorf("retransmit openvpn control message: %w", err))
				}
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (c *Client) waitServerReset(ctx context.Context) error {
	retransmits := 0
	for {
		readCtx := ctx
		cancel := func() {}
		if c.config.Proto == ProtoUDP {
			readCtx, cancel = context.WithTimeout(ctx, ControlRetransmitDelay)
		}
		packet, err := c.control.Read(readCtx)
		cancel()
		if err != nil {
			if c.config.Proto == ProtoUDP && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				if err := c.control.RetransmitPending(ctx); err != nil {
					return fmt.Errorf("retransmit hard reset: %w", err)
				}
				retransmits++
				continue
			}
			return fmt.Errorf("read hard reset response after %d retransmits: %w", retransmits, err)
		}
		switch packet.Opcode {
		case PControlHardResetServerV2:
			return c.control.SendAck(ctx)
		case PControlHardResetServerV1:
			return fmt.Errorf("openvpn server replied with unsupported key method 1 reset")
		}
	}
}

// readServerKeyMethod reads the server's key method 2 record from the current
// TLS session. It records controlEstablishedAt, and leaves bytes that follow
// the record in leftoverTLS for readPushReply or the rekey push.
func (c *Client) readServerKeyMethod(ctx context.Context) (*KeyMethod2Record, error) {
	conn := c.tlsConn.Load()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	}
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		// Read may return data together with an error. Handle the data first.
		n, readErr := conn.Read(tmp)
		var err error
		if buf, err = appendTLSControl(buf, tmp[:n]); err != nil {
			return nil, err
		}
		record, size, err := parseServerKeyMethod2Record(buf)
		if err == nil {
			c.controlEstablishedAt = time.Now()
			c.leftoverTLS = bytes.Clone(buf[size:])
			return record, nil
		}
		if !errors.Is(err, errKeyMethod2Truncated) {
			return nil, err
		}
		if readErr != nil {
			return nil, fmt.Errorf("read key method 2 server record: %w", readErr)
		}
	}
}

// readPushReply waits for the complete PUSH_REPLY of the initial handshake. A
// rekey reuses the cached reply and never calls it.
//
// The reply may come in several segments and after other messages. AUTH_PENDING
// means that the user still has to confirm the login elsewhere. The server gives
// up after the announced time, so waiting longer is pointless. ctx ends the wait
// in any case.
func (c *Client) readPushReply(ctx context.Context) (*PushReply, error) {
	conn := c.tlsConn.Load()
	buf := c.leftoverTLS
	c.leftoverTLS = nil
	tmp := make([]byte, 4096)
	var (
		reply   *PushReply
		readErr error
		total   = len(buf)
	)
	for {
		next, rest, complete, err := consumeControlMessages(buf)
		if err != nil {
			return nil, err
		}
		reply = mergePushReply(reply, next)
		if complete {
			if len(reply.Prefixes) == 0 {
				return nil, errPushReplyNoAddress
			}
			c.leftoverTLS = bytes.Clone(rest)
			return reply, nil
		}

		authPending := reply != nil && reply.AuthPending
		if readErr != nil {
			if authPending {
				return nil, fmt.Errorf("read push reply: the server is still waiting for the login to be confirmed: %w", readErr)
			}
			return nil, fmt.Errorf("read push reply: %w", readErr)
		}
		deadline, hasDeadline := ctx.Deadline()
		if authPending {
			pendingUntil := c.controlEstablishedAt.Add(reply.AuthPendingTimeout)
			if !hasDeadline || pendingUntil.Before(deadline) {
				deadline, hasDeadline = pendingUntil, true
			}
		}
		if hasDeadline {
			_ = conn.SetReadDeadline(deadline)
		}

		var n int
		n, readErr = conn.Read(tmp)
		if total += n; total > maxPushReplyTotal {
			return nil, fmt.Errorf("openvpn push reply exceeds %d bytes", maxPushReplyTotal)
		}
		if buf, err = appendTLSControl(rest, tmp[:n]); err != nil {
			return nil, err
		}
	}
}
