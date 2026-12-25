// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package connections

import (
	"crypto/tls"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/connections/registry"
	"github.com/syncthing/syncthing/lib/dialer"
)

func TestConnectionPathEvidence(t *testing.T) {
	for _, tc := range []struct {
		kind connType
		want ConnectionPath
	}{
		{connTypeTCPClient, ConnectionPath{"tcp", false, PathDirect}},
		{connTypeTCPServer, ConnectionPath{"tcp", true, PathDirect}},
		{connTypeQUICClient, ConnectionPath{"quic", false, PathNonRelay}},
		{connTypeQUICServer, ConnectionPath{"quic", true, PathNonRelay}},
		{connTypeRelayClient, ConnectionPath{"relay", false, PathRelay}},
		{connTypeRelayServer, ConnectionPath{"relay", true, PathRelay}},
		{connType(-1), ConnectionPath{"unknown", false, PathUnknown}},
	} {
		for _, local := range []bool{false, true} {
			// A relay may itself use TLS over a TCP socket. The connection
			// kind takes precedence, even without a private relay marker.
			c := internalConn{tlsConn: tls.Client(new(net.TCPConn), &tls.Config{}), connType: tc.kind, isLocal: local}
			if got := c.path(); got != tc.want {
				t.Errorf("%v local=%v: got %+v, want %+v", tc.kind, local, got, tc.want)
			}
		}
	}
	// Do not infer direct TCP through wrappers (including proxy dials).
	wrapped := struct{ net.Conn }{new(net.TCPConn)}
	c := internalConn{tlsConn: tls.Client(wrapped, &tls.Config{}), connType: connTypeTCPClient, isLocal: true}
	if got := c.path(); got.Evidence != PathUnknown {
		t.Fatal(got)
	}
}

// x/net/proxy caches its environment during initialization. Exercise the
// production TCP dialer in fresh processes using only loopback endpoints.
func TestConnectionPathProxy(t *testing.T) {
	if mode := os.Getenv("ST_TEST_PATH_PROXY"); mode != "" {
		dial := dialer.DialContextReusePortFunc(registry.New())
		conn, err := dial(t.Context(), "tcp", os.Getenv("ST_TEST_PATH_TARGET"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		c := newInternalConn(tls.Client(conn, &tls.Config{}), connTypeTCPClient, false, 0)
		want := PathDirect
		if mode == "proxy" {
			want = PathUnknown
		}
		if got := c.path().Evidence; got != want {
			t.Fatalf("path %d, want %d", got, want)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"direct", "bypass", "bypass-strict", "proxy", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			target, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			proxyAddr, noProxy, strict := "", "", ""
			if mode != "direct" {
				// A SOCKS5 peer that accepts a CONNECT or refuses it to force fallback.
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				proxyAddr = "socks5://" + listener.Addr().String()
				if mode == "bypass" || mode == "bypass-strict" {
					noProxy = "127.0.0.1"
				}
				if mode == "bypass-strict" || mode == "proxy" {
					strict = "1"
				}
				if mode == "proxy" || mode == "fallback" {
					done := make(chan error, 1)
					go func() { done <- servePathProxy(listener, mode == "fallback") }()
					defer func() {
						listener.Close()
						if err := <-done; err != nil {
							t.Error(err)
						}
					}()
				}
			}
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestConnectionPathProxy$", "-test.timeout=15s")
			// Windows folds environment keys by case and keeps the last value.
			cmd.Env = append(os.Environ(),
				"ST_TEST_PATH_PROXY="+mode, "ST_TEST_PATH_TARGET="+target.Addr().String(),
				"ALL_PROXY="+proxyAddr, "all_proxy="+proxyAddr,
				"NO_PROXY="+noProxy, "no_proxy="+noProxy,
				"ALL_PROXY_NO_FALLBACK="+strict,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}

func servePathProxy(ln net.Listener, refuse bool) error {
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	var req [10]byte
	if _, err := io.ReadFull(conn, req[:3]); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, req[:]); err != nil {
		return err
	}
	if refuse {
		req[1] = 5
	} else {
		req[1] = 0
	}
	_, err = conn.Write(req[:])
	return err
}
