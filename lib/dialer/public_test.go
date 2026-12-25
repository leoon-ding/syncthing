// Copyright (C) 2016 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package dialer

import (
	"fmt"
	"net"
	"testing"

	"golang.org/x/net/ipv4"
)

func TestSetTrafficClassDirectTCP(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tcp, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()

	// NO_PROXY keeps both wrappers. Try that path first so a successful
	// native call cannot hide a missing socket option on the wrapped path.
	const class = 0x20
	ip := ipv4.NewConn(tcp)
	gotErr := SetTrafficClass(dialerConn{Conn: directTCP{tcp}}, class)
	got, gotReadErr := ip.TOS()
	wantErr := SetTrafficClass(tcp, class)
	want, wantReadErr := ip.TOS()

	// The IPv6 option can fail even when IPv4 TOS was set. Compare with
	// the native socket on this platform, including any unsupported options.
	if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || got != want || fmt.Sprint(gotReadErr) != fmt.Sprint(wantReadErr) {
		t.Fatalf("wrapped: set=%v TOS=%d read=%v; native: set=%v TOS=%d read=%v", gotErr, got, gotReadErr, wantErr, want, wantReadErr)
	}
}
