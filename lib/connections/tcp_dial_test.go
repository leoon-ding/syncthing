// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package connections

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/connections/registry"
	"github.com/syncthing/syncthing/lib/dialer"
	"github.com/syncthing/syncthing/lib/protocol"
)

// A peer acting as a TLS client reproduces the handshake failure without
// depending on whether the kernel happens to accept a simultaneous open.
func TestTCPRetryHandshake(t *testing.T) {
	// x/net/proxy caches the environment during initialization. Even
	// NO_PROXY would select the ordinary dialer and miss the bound path.
	if os.Getenv("ALL_PROXY") != "" || os.Getenv("all_proxy") != "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestTCPRetryHandshake$", "-test.v", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "ALL_PROXY=", "all_proxy=", "NO_PROXY=", "no_proxy=", "ALL_PROXY_NO_FALLBACK=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Logf("%s", out)
		return
	}

	for _, mode := range []string{"ordinary", "reuse", "fallback", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg := net.ListenConfig{Control: dialer.ReusePortControl}
			src, err := cfg.Listen(ctx, "tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			dst, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			deadline, _ := ctx.Deadline()
			if err := dst.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			reg := registry.New()
			if mode == "fallback" {
				// An IPv6 source cannot bind a tcp4 dial.
				reg.Register("tcp4", &net.TCPAddr{IP: net.IPv6loopback})
			} else if mode != "ordinary" {
				reg.Register("tcp4", src.Addr())
			}
			type observed struct {
				bound bool
				err   error
			}
			done := make(chan observed, 1)
			tlsCfg := &tls.Config{ServerName: "localhost"}
			go func() {
				c, err := dst.Accept()
				if err != nil {
					done <- observed{err: err}
					return
				}
				defer c.Close()
				_ = c.SetDeadline(deadline)
				bound := c.RemoteAddr().String() == src.Addr().String()
				if mode == "cancel" {
					_, err = io.ReadFull(c, make([]byte, 1))
					cancel()
				} else {
					err = tls.Client(c, tlsCfg).HandshakeContext(ctx)
					if err != nil && ctx.Err() == nil {
						err = nil
					} else {
						err = errors.New("expected handshake failure before timeout")
					}
				}
				done <- observed{bound, err}
			}()
			d := tcpDialer{registry: reg, commonDialer: commonDialer{tlsCfg: tlsCfg}}
			_, err = d.Dial(ctx, protocol.EmptyDeviceID, &url.URL{Scheme: "tcp4", Host: dst.Addr().String()})
			peer := <-done
			if peer.err != nil || err == nil {
				t.Fatalf("peer: %v, dial: %v", peer.err, err)
			}
			if want := dialer.SupportsReusePort && (mode == "reuse" || mode == "cancel"); peer.bound != want {
				t.Fatalf("listener port reused %t, want %t", peer.bound, want)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("lost cancellation", err)
			}
			var marker reusedTCPHandshakeError
			if errors.As(err, &marker) != (peer.bound && mode != "cancel") {
				t.Fatalf("bound=%v error=%T %v", peer.bound, err, err)
			}
			t.Log("listener port reused", peer.bound)
		})
	}
}
