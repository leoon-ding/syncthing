// Copyright (C) 2015 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package dialer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/syncthing/syncthing/lib/connections/registry"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/net/proxy"
)

var errUnexpectedInterfaceType = errors.New("unexpected interface type")

// SetTCPOptions sets our default TCP options on a TCP connection, possibly
// digging through dialerConn to extract the *net.TCPConn
func SetTCPOptions(conn net.Conn) error {
	switch conn := conn.(type) {
	case dialerConn:
		return SetTCPOptions(conn.Conn)
	case directTCP:
		return SetTCPOptions(conn.TCPConn)
	case *net.TCPConn:
		var err error
		if err = conn.SetLinger(0); err != nil {
			return err
		}
		if err = conn.SetNoDelay(false); err != nil {
			return err
		}
		if err = conn.SetKeepAlivePeriod(60 * time.Second); err != nil {
			return err
		}
		if err = conn.SetKeepAlive(true); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown connection type %T", conn)
	}
}

func SetTrafficClass(conn net.Conn, class int) error {
	switch conn := conn.(type) {
	case dialerConn:
		return SetTrafficClass(conn.Conn, class)
	case directTCP:
		return SetTrafficClass(conn.TCPConn, class)
	case *net.TCPConn:
		e1 := ipv4.NewConn(conn).SetTOS(class)
		e2 := ipv6.NewConn(conn).SetTrafficClass(class)

		if e1 != nil {
			return e1
		}
		return e2
	default:
		return fmt.Errorf("unknown connection type %T", conn)
	}
}

// The environment selector also invokes its forward dialer for NO_PROXY.
// Mark only a native socket opened to the original destination, and only
// trust the mark if the selector returns it without another wrapper.
type directTCP struct{ *net.TCPConn }

type targetDialer struct {
	net.Dialer

	target string
}

func (d *targetDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, addr)
	if tcp, ok := conn.(*net.TCPConn); ok && addr == d.target {
		return directTCP{tcp}, nil
	}
	return conn, err
}

// IsDirectTCP recognizes native sockets and direct proxy exceptions without
// inferring a route from the (possibly substituted) remote address.
func IsDirectTCP(conn net.Conn) bool {
	switch c := conn.(type) {
	case *net.TCPConn:
		return true
	case dialerConn:
		_, direct := c.Conn.(directTCP)
		return direct
	default:
		return false
	}
}

func dialContextWithFallback(ctx context.Context, fallback proxy.ContextDialer, network, addr string) (net.Conn, error) {
	forward := &targetDialer{target: addr}
	dialer, ok := proxy.FromEnvironmentUsing(forward).(proxy.ContextDialer)
	if !ok {
		return nil, errUnexpectedInterfaceType
	}
	if dialer == forward {
		conn, err := fallback.DialContext(ctx, network, addr)
		l.Debugf("Dialing direct result %s %s: %v %v", network, addr, conn, err)
		return conn, err
	}
	proxyDialFudgeAddress := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return dialerConn{conn, newDialerAddr(network, address)}, nil
	}
	if noFallback {
		conn, err := proxyDialFudgeAddress(ctx, network, addr)
		l.Debugf("Dialing no fallback result %s %s: %v %v", network, addr, conn, err)
		return conn, err
	}

	conn, _, err := dialTwicePreferFirst(ctx, proxyDialFudgeAddress, fallback.DialContext, "proxy", "fallback", network, addr)
	return conn, err
}

// DialContext dials via context and/or directly, depending on how it is configured.
// If dialing via proxy and allowing fallback, dialing for both happens simultaneously
// and the proxy connection is returned if successful.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return dialContextWithFallback(ctx, proxy.Direct, network, addr)
}

// DialContextReusePortFunc adapts DialContextReusePort for HTTP transports.
func DialContextReusePortFunc(registry *registry.Registry) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, _, err := DialContextReusePort(ctx, registry, network, addr)
		return conn, err
	}
}

// DialContextReusePort reports whether the returned socket was dialed from
// the registered listener. Proxy and ordinary fallback sockets never qualify.
func DialContextReusePort(ctx context.Context, registry *registry.Registry, network, addr string) (net.Conn, bool, error) {
	if proxy.FromEnvironment() == proxy.Direct {
		local := registry.Get(network, func(addr interface{}) bool {
			return addr.(*net.TCPAddr).IP.IsUnspecified()
		})
		if local != nil {
			laddr, ok := local.(*net.TCPAddr)
			if !ok {
				return nil, false, errUnexpectedInterfaceType
			}
			d := net.Dialer{Control: ReusePortControl, LocalAddr: laddr}
			// Retain a non-reuse fallback for routing decisions affected by binding.
			return dialTwicePreferFirst(ctx, d.DialContext, (&net.Dialer{}).DialContext, "reuse", "non-reuse", network, addr)
		}
	}
	conn, err := DialContext(ctx, network, addr)
	return conn, false, err
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func dialTwicePreferFirst(ctx context.Context, first, second dialFunc, firstName, secondName, network, address string) (net.Conn, bool, error) {
	// Delay second dial by some time.
	sleep := time.Second
	if deadline, ok := ctx.Deadline(); ok {
		timeout := time.Until(deadline)
		if timeout > 0 {
			sleep = timeout / 3
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var firstConn, secondConn net.Conn
	var firstErr, secondErr error
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	go func() {
		firstConn, firstErr = first(ctx, network, address)
		l.Debugf("Dialing %s result %s %s: %v %v", firstName, network, address, firstConn, firstErr)
		close(firstDone)
	}()
	go func() {
		select {
		case <-firstDone:
			if firstErr == nil {
				// First succeeded, no point doing anything in second
				secondErr = errors.New("didn't dial")
				close(secondDone)
				return
			}
		case <-ctx.Done():
			secondErr = ctx.Err()
			close(secondDone)
			return
		case <-time.After(sleep):
		}
		secondConn, secondErr = second(ctx, network, address)
		l.Debugf("Dialing %s result %s %s: %v %v", secondName, network, address, secondConn, secondErr)
		close(secondDone)
	}()
	<-firstDone
	if firstErr == nil {
		go func() {
			<-secondDone
			if secondConn != nil {
				_ = secondConn.Close()
			}
		}()
		return firstConn, true, nil
	}
	<-secondDone
	return secondConn, false, secondErr
}
