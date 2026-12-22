// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package client

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	native "github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/relay/protocol"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPrivateClientStringTracksRegistration(t *testing.T) {
	uri := &url.URL{Scheme: "relay", Host: "relay.example:22067"}
	c := &staticClient{uri: uri, permit: func(context.Context) (protocol.PermitToken, error) {
		panic("formatting must not request a permit")
	}}
	prefix := fmt.Sprintf("StaticClient:%p@", c)
	check := func(want string) {
		t.Helper()
		if got := c.String(); got != prefix+want {
			t.Fatalf("got %q, want %q", got, prefix+want)
		}
	}
	check("<unjoined>")
	c.joined.Store(true)
	check(uri.String())
	c.joined.Store(false)
	check("<unjoined>")
	c.permit = nil // Public static clients always expose their configured URI.
	check(uri.String())
}

func TestPrivateRegistrationCancelAndIdentityPin(t *testing.T) {
	cert := func() tls.Certificate {
		pub, key, _ := ed25519.GenerateKey(rand.Reader)
		template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
		raw, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}
	}
	serverCert, clientCert := cert(), cert()
	for _, mode := range []string{"cancel-drain", "silent-relay", "issuer-clock-ahead", "issuer-clock-ahead-renewal", "wrong-pin", "renewal-failure", "renewal-temporary-expiry", "renewal-result-at-expiry", "renewal-rejected", "automatic-renewal", "cancel-renewal", "renewal-deadline"} {
		badPin := mode == "wrong-pin"
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ready := make(chan struct{})
			joined := make(chan struct{})
			renewed := make(chan struct{})
			issuerEntered := make(chan struct{})
			serverDone := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					serverDone <- err
					return
				}
				defer conn.Close()
				tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequireAnyClientCert, NextProtos: []string{protocol.ControlledProtocolName}, MinVersion: tls.VersionTLS12})
				tc.SetDeadline(time.Now().Add(5 * time.Second))
				msg, err := protocol.ReadMessage(tc)
				if err != nil {
					serverDone <- err
					return
				}
				join, ok := msg.(protocol.PrivateJoinRequest)
				if !ok || len(join.Permit) == 0 {
					serverDone <- protocol.ErrPermit
					return
				}
				if err = protocol.WriteMessage(tc, protocol.ResponseSuccess); err != nil {
					serverDone <- err
					return
				}
				close(ready)
				if mode == "issuer-clock-ahead-renewal" {
					msg, e := protocol.ReadMessage(tc)
					if e != nil {
						serverDone <- e
						return
					}
					if _, ok := msg.(protocol.PrivateJoinRequest); !ok {
						serverDone <- protocol.ErrPermit
						return
					}
					if e := protocol.WriteMessage(tc, protocol.ResponseSuccess); e != nil {
						serverDone <- e
						return
					}
					close(renewed)
				}
				if mode == "automatic-renewal" {
					for range 3 {
						expiry, e := privatePermitExpiry(join.Permit, time.Now())
						if e != nil {
							serverDone <- e
							return
						}
						// A renewal must arrive before the currently accepted permit
						// expires, including after the issuer changes its lifetime.
						tc.SetReadDeadline(expiry)
						message, e := protocol.ReadMessage(tc)
						if e != nil {
							serverDone <- e
							return
						}
						var ok bool
						join, ok = message.(protocol.PrivateJoinRequest)
						if !ok {
							serverDone <- protocol.ErrPermit
							return
						}
						if e := protocol.WriteMessage(tc, protocol.ResponseSuccess); e != nil {
							serverDone <- e
							return
						}
					}
					close(renewed)
				}
				if mode == "renewal-rejected" {
					msg, e := protocol.ReadMessage(tc)
					if e != nil {
						serverDone <- e
						return
					}
					if _, ok := msg.(protocol.PrivateJoinRequest); !ok {
						serverDone <- protocol.ErrPermit
						return
					}
					if e := protocol.WriteMessage(tc, protocol.ResponseNotFound); e != nil {
						serverDone <- e
						return
					}
				}
				_, err = protocol.ReadMessage(tc)
				serverDone <- err
			}()
			pin := native.NewDeviceID(serverCert.Certificate[0])
			if badPin {
				pin = native.NewDeviceID([]byte("wrong"))
			}
			uri, _ := url.Parse("relay://" + listener.Addr().String() + "?id=" + pin.String())
			calls := 0
			cl, err := NewPrivateClient(uri, []tls.Certificate{clientCert}, time.Second, func(permitCtx context.Context) (protocol.PermitToken, error) {
				calls++
				if mode == "renewal-result-at-expiry" && calls > 1 {
					deadline, ok := permitCtx.Deadline()
					if !ok {
						return "", errors.New("renewal has no deadline")
					}
					return "", transientPermitTestError{classify: func() {
						// Hold the selected issuer result until the old lease expires.
						close(issuerEntered)
						<-time.After(time.Until(deadline))
					}}
				}
				if mode == "renewal-temporary-expiry" && calls > 1 {
					return "", transientPermitTestError{}
				}
				if mode == "renewal-failure" && calls > 1 {
					return "", errors.New("injected issuer failure")
				}
				if (mode == "cancel-renewal" || mode == "renewal-deadline") && calls > 1 {
					close(issuerEntered)
					<-permitCtx.Done()
					return "", permitCtx.Err()
				}
				ttl := 60 * time.Second
				if mode == "renewal-deadline" || mode == "renewal-temporary-expiry" || mode == "renewal-result-at-expiry" {
					ttl = 2 * time.Second
				}
				if mode == "automatic-renewal" {
					ttl = []time.Duration{2 * time.Second, 4 * time.Second, time.Second, 60 * time.Second}[calls-1]
				}
				issued := time.Now()
				if strings.HasPrefix(mode, "issuer-clock-ahead") {
					issued = issued.Add(time.Hour)
				}
				return testJoinPermit(issued, ttl), nil
			}, func() { close(joined) })
			if err != nil {
				t.Fatal(err)
			}
			if mode == "silent-relay" {
				if cl.(*staticClient).messageTimeout != time.Minute || newStaticClient(uri, nil, nil, time.Second).messageTimeout != 2*time.Minute {
					t.Fatal("private recovery bound changed public relay behavior")
				}
				// Exercise real silent TLS I/O and reader drain without a minute-long unit test.
				cl.(*staticClient).messageTimeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			renew := make(chan time.Time, 1)
			if mode == "automatic-renewal" {
				renew = nil
			}
			go func() { done <- cl.(*staticClient).serveWithRenewal(ctx, renew) }()
			if !badPin {
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Fatal("registration not acknowledged")
				}
				select {
				case <-joined:
				case <-time.After(3 * time.Second):
					t.Fatal("Join ACK did not notify listener owner")
				}
				switch mode {
				case "silent-relay":
					// Keep the socket open without replying to the admitted registration.
				case "cancel-drain", "issuer-clock-ahead":
					cancel()
				case "issuer-clock-ahead-renewal":
					renew <- time.Now()
					select {
					case <-renewed:
					case err := <-serverDone:
						t.Fatalf("future-issued renewal failed: %v", err)
					case <-time.After(3 * time.Second):
						t.Fatal("future-issued renewal stalled")
					}
					cancel()
				case "automatic-renewal":
					select {
					case <-renewed:
					case err := <-serverDone:
						t.Fatalf("renewal did not precede expiry: %v", err)
					case <-time.After(6 * time.Second):
						t.Fatal("automatic renewal stalled")
					}
					cancel()
				case "cancel-renewal":
					renew <- time.Now()
					select {
					case <-issuerEntered:
					case <-time.After(time.Second):
						t.Fatal("issuer not called")
					}
					cancel()
				default:
					renew <- time.Now()
				}
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected stopped or rejected client")
				}
				if mode == "silent-relay" && err.Error() != "timed out" {
					t.Fatalf("silent relay was not detected: %v", err)
				}
				if (mode == "renewal-deadline" || mode == "renewal-temporary-expiry" || mode == "renewal-result-at-expiry") && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("issuer was not bounded by permit expiry: %v", err)
				}
				if (mode == "renewal-temporary-expiry" || mode == "renewal-result-at-expiry") && calls != 2 {
					t.Fatalf("issuer called %d times for a lease shorter than the retry interval", calls)
				}
				if mode == "renewal-result-at-expiry" {
					select {
					case <-issuerEntered:
					default:
						t.Fatal("issuer result did not overlap lease expiry")
					}
				}
				if mode == "cancel-renewal" && !errors.Is(err, context.Canceled) {
					t.Fatalf("issuer cancellation: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("client did not drain")
			}
			if badPin {
				select {
				case <-joined:
					t.Fatal("unverified relay notified ready")
				default:
				}
			}
			if cl.URI() != nil {
				t.Fatal("failed registration kept publishing relay")
			}
			select {
			case err := <-serverDone:
				if err == nil {
					t.Fatal("connection remained open")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("server reader did not drain")
			}
		})
	}
}

func testJoinPermit(now time.Time, ttl time.Duration) protocol.PermitToken {
	raw, _ := json.Marshal(protocol.Permit{Purpose: "join", IssuedAt: now.Unix(), ExpiresAt: now.Add(ttl).Unix()})
	return protocol.PermitToken(base64.RawURLEncoding.EncodeToString(raw) + ".test-signature")
}

func TestPrivatePermitRenewalSchedule(t *testing.T) {
	now := time.Unix(1000, 0)
	for ttl, want := range map[time.Duration]time.Duration{time.Second: 500 * time.Millisecond, 30 * time.Second: 15 * time.Second, 2 * time.Minute: time.Minute, 5 * time.Minute: 200 * time.Second} {
		expiry, err := privatePermitExpiry(testJoinPermit(now, ttl), now)
		if err != nil {
			t.Fatal(err)
		}
		delay, err := permitRenewalDelay(expiry, now)
		if err != nil || delay <= 0 || delay >= ttl {
			t.Fatalf("ttl=%v delay=%v err=%v", ttl, delay, err)
		}
		if delay != want {
			t.Fatalf("got %v want %v", delay, want)
		}
	}
	for _, token := range []protocol.PermitToken{"", "malformed", testJoinPermit(now, -time.Second), testJoinPermit(now, 301*time.Second)} {
		if _, err := privatePermitExpiry(token, now); !errors.Is(err, protocol.ErrPermit) {
			t.Fatalf("accepted invalid expiry: %v", err)
		}
	}
	if _, err := permitRenewalDelay(now, now); !errors.Is(err, protocol.ErrPermit) {
		t.Fatal("accepted expired permit")
	}
}

func TestPrivatePermitRenewalScheduleIssuerClock(t *testing.T) {
	now := time.Unix(1000, 250000000)
	for _, tc := range []struct {
		name   string
		issued time.Time
		ttl    time.Duration
		want   time.Time
	}{
		{"issuer ahead two seconds", now.Add(2 * time.Second), 5 * time.Minute, now.Add(5 * time.Minute)},
		{"issuer far ahead", now.Add(time.Hour), time.Minute, now.Add(time.Minute)},
		{"short future permit", now.Add(2 * time.Second), time.Second, now.Add(time.Second)},
		{"same clock", now, time.Minute, time.Unix(1060, 0)},
		{"aged receipt", now.Add(-40 * time.Second), time.Minute, time.Unix(1020, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expires, err := privatePermitExpiry(testJoinPermit(tc.issued, tc.ttl), now)
			if err != nil {
				t.Fatalf("valid issuer-clock permit rejected before relay validation: %v", err)
			}
			if !expires.Equal(tc.want) {
				t.Fatalf("expiry = %v, want %v", expires, tc.want)
			}
			delay, err := permitRenewalDelay(expires, now)
			if err != nil || delay <= 0 || delay >= expires.Sub(now) || expires.Sub(now) > tc.ttl {
				t.Fatalf("renewal must stay inside bounded lifetime: expiry=%v delay=%v err=%v", expires, delay, err)
			}
		})
	}
	for _, token := range []protocol.PermitToken{
		testJoinPermit(now.Add(-time.Minute), time.Minute),
		testJoinPermit(now.Add(time.Hour), 301*time.Second),
		testJoinPermit(now.Add(time.Hour), 0),
	} {
		if _, err := privatePermitExpiry(token, now); !errors.Is(err, protocol.ErrPermit) {
			t.Fatalf("accepted invalid or already expired lifetime: %v", err)
		}
	}
}

func TestPrivateSetupFailureDiagnostics(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	c := &staticClient{permit: func(context.Context) (protocol.PermitToken, error) { return "", nil }}
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{protocol.ErrPermit, "permit_invalid"},
		{&incorrectResponseCodeErr{code: 1, msg: "SECRET_SERVER_RESPONSE"}, "relay_rejected"},
		{context.DeadlineExceeded, "timeout"},
		{io.EOF, "connection_closed"},
		{errors.New("SECRET_SIGNED_PERMIT"), "transport_or_protocol"},
	} {
		output.Reset()
		c.logPrivateSetupFailure(context.Background(), "join", tc.err)
		var entry map[string]any
		if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		if entry["stage"] != "join" || entry["reason"] != tc.reason || strings.Contains(output.String(), "SECRET") {
			t.Fatalf("missing classification or leaked error content: %s", output.String())
		}
	}
	output.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.logPrivateSetupFailure(ctx, "connect", context.Canceled)
	c.permit = nil
	c.logPrivateSetupFailure(context.Background(), "connect", errors.New("legacy failure"))
	if output.Len() != 0 {
		t.Fatalf("normal cancellation or legacy client emitted private failure: %s", output.String())
	}
}

func TestPrivateRenewalConservativeClockWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	expiry := now.Add(295 * time.Second) // Discovery backdates iat by five seconds.
	for _, skew := range []time.Duration{-5 * time.Second, 0, 5 * time.Second} {
		delay, err := permitRenewalDelay(expiry, now.Add(skew))
		if err != nil {
			t.Fatal(err)
		}
		conservative := expiry.Sub(now.Add(delay)) - 5*time.Second
		if conservative < 90*time.Second || conservative > 100*time.Second {
			t.Fatalf("clock %s renewed with conservative lifetime %s", skew, conservative)
		}
	}
}

type transientPermitTestError struct{ classify func() }

func (transientPermitTestError) Error() string { return "temporary permit issuer loss" }
func (e transientPermitTestError) Temporary() bool {
	if e.classify != nil {
		e.classify()
	}
	return true
}

func TestPrivateRenewalRetriesWithoutBlockingHeartbeat(t *testing.T) {
	certificate := func() tls.Certificate {
		pub, key, _ := ed25519.GenerateKey(rand.Reader)
		template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
		raw, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}
	}
	serverCert, clientCert := certificate(), certificate()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	joined, temporary, blocked, heartbeat, renewed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	allow := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequireAnyClientCert, NextProtos: []string{protocol.ControlledProtocolName}, MinVersion: tls.VersionTLS12})
		tc.SetDeadline(time.Now().Add(8 * time.Second))
		if _, err = protocol.ReadMessage(tc); err != nil {
			serverDone <- err
			return
		}
		if err = protocol.WriteMessage(tc, protocol.ResponseSuccess); err != nil {
			serverDone <- err
			return
		}
		select {
		case <-blocked:
		case <-ctx.Done():
			serverDone <- ctx.Err()
			return
		}
		if err = protocol.WriteMessage(tc, protocol.Ping{}); err != nil {
			serverDone <- err
			return
		}
		msg, err := protocol.ReadMessage(tc)
		if err == nil {
			if _, ok := msg.(protocol.Pong); !ok {
				err = fmt.Errorf("expected heartbeat, got %T", msg)
			}
		}
		if err != nil {
			serverDone <- err
			return
		}
		close(heartbeat)
		msg, err = protocol.ReadMessage(tc)
		if err == nil {
			if _, ok := msg.(protocol.PrivateJoinRequest); !ok {
				err = fmt.Errorf("expected renewal, got %T", msg)
			}
		}
		if err != nil {
			serverDone <- err
			return
		}
		if err = protocol.WriteMessage(tc, protocol.ResponseSuccess); err != nil {
			serverDone <- err
			return
		}
		close(renewed)
		_, err = protocol.ReadMessage(tc)
		serverDone <- err
	}()
	pin := native.NewDeviceID(serverCert.Certificate[0])
	uri, _ := url.Parse("relay://" + listener.Addr().String() + "?id=" + pin.String())
	calls := 0
	cl, err := NewPrivateClient(uri, []tls.Certificate{clientCert}, time.Second, func(call context.Context) (protocol.PermitToken, error) {
		calls++
		if calls == 2 {
			close(temporary)
			return "", transientPermitTestError{}
		}
		if calls == 3 {
			close(blocked)
			select {
			case <-allow:
			case <-call.Done():
				return "", call.Err()
			}
		}
		return testJoinPermit(time.Now(), 60*time.Second), nil
	}, func() { close(joined) })
	if err != nil {
		t.Fatal(err)
	}
	renew := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() { done <- cl.(*staticClient).serveWithRenewal(ctx, renew) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("client worker did not drain")
		}
		select {
		case <-serverDone:
		case <-time.After(time.Second):
			t.Error("server worker did not drain")
		}
	}()
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case err := <-done:
			done <- err
			t.Fatalf("registration closed before %s: %v", what, err)
		case err := <-serverDone:
			serverDone <- err
			t.Fatalf("relay failed before %s: %v", what, err)
		case <-time.After(4 * time.Second):
			t.Fatal("waiting for", what)
		}
	}
	await(joined, "initial join")
	renew <- time.Now()
	await(temporary, "issuer failure")
	await(blocked, "issuer retry")
	await(heartbeat, "heartbeat during issuer wait")
	if cl.URI() == nil {
		t.Fatal("temporary issuer failure removed healthy registration")
	}
	close(allow)
	await(renewed, "renewed permit")
}
