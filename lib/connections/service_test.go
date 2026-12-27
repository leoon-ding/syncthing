// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package connections

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/protocol"
	relayprotocol "github.com/syncthing/syncthing/lib/relay/protocol"
	"github.com/syncthing/syncthing/lib/semaphore"
	"github.com/syncthing/syncthing/lib/stats"
	"io"
	"net"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type admissionTestDialer struct {
	genericDialer
	calls int
	dial  func(context.Context) (internalConn, error)
}

func (d *admissionTestDialer) Dial(ctx context.Context, _ protocol.DeviceID, _ *url.URL) (internalConn, error) {
	d.calls++
	if d.dial != nil {
		return d.dial(ctx)
	}
	return internalConn{}, errors.New("injected dial failure")
}

func TestPrivateLookupDoesNotPersistOrReplaceDirect(t *testing.T) {
	cfg := config.DeviceConfiguration{DeviceID: protocol.NewDeviceID([]byte("peer")), Addresses: []string{"tcp://192.0.2.1:22000"}}
	s := &service{}
	s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) {
		return []string{"quic://192.0.2.2:22000"}, nil
	}
	addrs, pending := s.resolveDeviceAddrs(context.Background(), cfg)
	if pending || len(addrs) != 2 || addrs[0] != cfg.Addresses[0] || len(cfg.Addresses) != 1 {
		t.Fatal(addrs, cfg.Addresses)
	}
	s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) { return nil, errors.New("revoked") }
	if addrs, pending = s.resolveDeviceAddrs(context.Background(), cfg); !pending || len(addrs) != 1 || addrs[0] != cfg.Addresses[0] {
		t.Fatal(addrs)
	}
}

func TestDialAdmissionFailureAndRelease(t *testing.T) {
	for _, mode := range []string{"denied", "canceled", "dial-failure", "nil-context"} {
		t.Run(mode, func(t *testing.T) {
			d := &admissionTestDialer{}
			releases := 0
			s := &service{options: Options{BeforeDial: func(ctx context.Context, _ protocol.DeviceID, _ string, _ bool) (context.Context, func(), error) {
				done := func() { releases++ }
				switch mode {
				case "denied":
					return nil, done, errors.New("denied")
				case "nil-context":
					return nil, done, nil
				case "canceled":
					scope, cancel := context.WithCancel(ctx)
					cancel()
					return scope, done, nil
				}
				return ctx, done, nil
			}}}
			_, err := s.dialWithAdmission(context.Background(), dialTarget{dialer: d})
			if err == nil || releases != 1 {
				t.Fatal(err, releases)
			}
			expected := 0
			if mode == "dial-failure" {
				expected = 1
			}
			if d.calls != expected {
				t.Fatal(d.calls)
			}
		})
	}
}

func testTrackedConnections(conns ...protocol.Connection) []trackedConnection {
	group := make([]trackedConnection, len(conns))
	for i, conn := range conns {
		group[i].Connection = conn
	}
	return group
}

type heldNativeClose struct {
	protocol.Connection
	started chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (c *heldNativeClose) Close(error)             { c.once.Do(func() { close(c.started) }); <-c.done }
func (c *heldNativeClose) Closed() <-chan struct{} { return c.done }
func TestNativeQuiesceRetainsIncompleteCloseAndSealsDial(t *testing.T) {
	conn := &heldNativeClose{started: make(chan struct{}), done: make(chan struct{})}
	s := &service{}
	s.connections = map[protocol.DeviceID][]trackedConnection{protocol.EmptyDeviceID: testTrackedConnections(conn)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Quiesce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-conn.started
	dialer := &admissionTestDialer{}
	if _, err := s.dialWithAdmission(context.Background(), dialTarget{dialer: dialer}); !errors.Is(err, context.Canceled) || dialer.calls != 0 {
		t.Fatal("dial after quiesce", err)
	}
	close(conn.done)
	if err := s.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestNativeRelayRetryStopsAndFreshEngineRecovers(t *testing.T) {
	for generation := 0; generation < 2; generation++ {
		network, cancel := context.WithCancel(context.Background())
		called, exited := make(chan struct{}), make(chan struct{})
		calls, releases := 0, 0
		s := &service{networkCtx: network, networkCancel: cancel}
		s.options.PrivateRelay = func(context.Context) (context.Context, *url.URL, relayprotocol.PermitToken, func(), error) {
			calls++
			close(called)
			return nil, nil, "", func() { releases++ }, errors.New("retryable")
		}
		go func() { defer close(exited); _ = s.servePrivateRelay(context.Background()) }()
		<-called
		if err := s.Quiesce(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("relay retry ignored stop")
		}
		if calls != 1 || releases != 1 {
			t.Fatal(calls, releases)
		}
	}
}

// The first equal-priority connection consumes the steady-state slot; a better
// path must still pass the same check for the reserved handoff slot.
type nativePolicyConnection struct {
	protocol.Connection
	local    bool
	priority int
}

func (c nativePolicyConnection) Closed() <-chan struct{} { return nil }
func (c nativePolicyConnection) IsLocal() bool           { return c.local }
func (c nativePolicyConnection) Priority() int           { return c.priority }
func TestNativeWANConnectionTargetAndHandoff(t *testing.T) {
	id := protocol.NewDeviceID([]byte("native-peer"))
	cfg := config.New(protocol.LocalDeviceID)
	cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: 3})
	s := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
	s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(nativePolicyConnection{priority: 50})}
	s.wantConnections = map[protocol.DeviceID]int{id: 3}
	if got := s.desiredConnectionsToDevice(id, s.singleWANConnection()); got != 3 {
		t.Fatal("legacy target", got)
	}
	active := true
	s.options.SingleWANConnection = func() bool { return active }
	if got := s.desiredConnectionsToDevice(id, s.singleWANConnection()); got != 1 {
		t.Fatal("WAN target", got)
	}
	if s.helloForDevice(id).NumConnections != 3 {
		t.Fatal("WAN policy reduced the Hello total")
	}
	if err := s.connectionCheckEarly(id, internalConn{priority: 50}); !errors.Is(err, errDeviceAlreadyConnected) {
		t.Fatal("duplicate occupied upgrade slot", err)
	}
	if err := s.connectionCheckEarly(id, internalConn{priority: 30}); err != nil {
		t.Fatal("upgrade rejected", err)
	}
	s.connections[id] = testTrackedConnections(nativePolicyConnection{priority: 30})
	if err := s.connectionCheckEarly(id, internalConn{priority: 30}); !errors.Is(err, errDeviceAlreadyConnected) {
		t.Fatal("stale concurrent Hello accepted", err)
	}
	s.connections[id] = testTrackedConnections(nativePolicyConnection{local: true, priority: 10})
	if got := s.desiredConnectionsToDevice(id, s.singleWANConnection()); got != 3 {
		t.Fatal("LAN target changed", got)
	}
	active = false
	if s.helloForDevice(id).NumConnections != 3 {
		t.Fatal("legacy policy not restored")
	}
	if s.desiredConnectionsToDevice(protocol.NewDeviceID([]byte("unknown")), s.singleWANConnection()) != 0 {
		t.Fatal("unknown peer target")
	}
}

// Admission consumes the existing LAN classification without replacing the
// resolver or changing the native dialer's address-selection policy.
func TestDialAdmissionPreservesLANClassification(t *testing.T) {
	cfg := config.Wrap("/dev/null", config.Configuration{Options: config.OptionsConfiguration{
		AlwaysLocalNets: []string{"10.20.30.0/24", "fd00:1234::/64"},
	}}, protocol.LocalDeviceID, events.NoopLogger)
	for _, tc := range []struct {
		address string
		local   bool
	}{
		{"tcp://127.0.0.1:22000", true},
		{"tcp://[::1]:22000", true},
		{"quic://10.20.30.40:22000", true},
		{"quic://[fd00:1234::1]:22000", true},
		{"tcp://192.0.2.1:22000", false},
		{"tcp://[2001:db8::1]:22000", false},
		{"private-relay://127.0.0.1:22067", false},
	} {
		t.Run(tc.address, func(t *testing.T) {
			denied := errors.New("stop after admission observation")
			peer := protocol.NewDeviceID([]byte("peer"))
			calls, releases := 0, 0
			d := &admissionTestDialer{}
			s := &service{lanChecker: &lanChecker{cfg: cfg}}
			s.options.BeforeDial = func(ctx context.Context, id protocol.DeviceID, address string, local bool) (context.Context, func(), error) {
				calls++
				if id != peer || address != tc.address || local != tc.local {
					t.Errorf("unexpected admission input: %v %s %v", id, address, local)
				}
				return nil, func() { releases++ }, denied
			}
			_, err := s.dialWithAdmission(context.Background(), dialTarget{deviceID: peer, addr: tc.address, dialer: d})
			if !errors.Is(err, denied) || calls != 1 || releases != 1 || d.calls != 0 {
				t.Fatalf("err=%v calls=%d releases=%d dials=%d", err, calls, releases, d.calls)
			}
		})
	}
}

func TestNativeWANLimitExcludesLANConnections(t *testing.T) {
	id := protocol.NewDeviceID([]byte("mixed-peer"))
	cfg := config.New(protocol.LocalDeviceID)
	cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: 3})
	s := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
	s.options.SingleWANConnection = func() bool { return true }
	s.wantConnections = map[protocol.DeviceID]int{id: 3}
	for _, tc := range []struct {
		name     string
		conns    []protocol.Connection
		priority int
		reject   bool
	}{
		{"LAN does not occupy WAN", []protocol.Connection{nativePolicyConnection{local: true, priority: 50}}, 50, false},
		{"mixed duplicate WAN", []protocol.Connection{nativePolicyConnection{local: true, priority: 50}, nativePolicyConnection{priority: 50}}, 50, true},
		{"mixed WAN upgrade", []protocol.Connection{nativePolicyConnection{local: true, priority: 50}, nativePolicyConnection{priority: 50}}, 30, false},
		{"total cap preserved", []protocol.Connection{nativePolicyConnection{local: true, priority: 50}, nativePolicyConnection{local: true, priority: 50}, nativePolicyConnection{local: true, priority: 50}}, 50, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(tc.conns...)}
			err := s.connectionCheckEarly(id, internalConn{priority: tc.priority})
			if errors.Is(err, errDeviceAlreadyConnected) != tc.reject {
				t.Fatalf("admission: %v", err)
			}
			if s.desiredConnectionsToDevice(id, s.singleWANConnection()) != 3 {
				t.Fatal("WAN policy reduced LAN connection target")
			}
		})
	}
}

func TestWANHelloPreservesPeerMixedConnectionBudget(t *testing.T) {
	id := protocol.NewDeviceID([]byte("mixed-hello"))
	cfg := config.New(protocol.LocalDeviceID)
	cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: 3})
	sender := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
	sender.options.SingleWANConnection = func() bool { return true }
	for _, limited := range []bool{false, true} {
		peer := &service{cfg: sender.cfg}
		peer.options.SingleWANConnection = func() bool { return limited }
		peer.wantConnections = map[protocol.DeviceID]int{id: sender.helloForDevice(id).NumConnections}
		peer.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(nativePolicyConnection{priority: 50}, nativePolicyConnection{local: true, priority: 10})}
		if got := peer.negotiatedConnectionsToDevice(id); got != 3 {
			t.Fatalf("peer policy=%v total=%d", limited, got)
		}
		if err := peer.connectionCheckEarly(id, internalConn{priority: 10, isLocal: true}); err != nil {
			t.Fatalf("peer policy=%v rejected additional LAN: %v", limited, err)
		}
	}
}

type wanLimitTestConnection struct {
	protocol.Connection
	id       string
	local    bool
	priority int
	started  chan struct{}
	done     chan struct{}
	once     sync.Once
}

func (c *wanLimitTestConnection) ConnectionID() string    { return c.id }
func (c *wanLimitTestConnection) IsLocal() bool           { return c.local }
func (c *wanLimitTestConnection) Priority() int           { return c.priority }
func (c *wanLimitTestConnection) Close(error)             { c.once.Do(func() { close(c.started) }); <-c.done }
func (c *wanLimitTestConnection) Closed() <-chan struct{} { return c.done }

func TestWANLimitActivationAndDrain(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%v", mixed), func(t *testing.T) {
			id := protocol.NewDeviceID([]byte("peer"))
			makeConn := func(name string, priority int, local bool) *wanLimitTestConnection {
				return &wanLimitTestConnection{id: name, priority: priority, local: local, started: make(chan struct{}), done: make(chan struct{})}
			}
			a, b, c := makeConn("a", 30, false), makeConn("b", 30, false), makeConn("c", 50, false)
			lan := makeConn("lan", 10, true)
			lan2 := makeConn("lan2", 10, true)
			group := []protocol.Connection{c, b, a}
			if mixed {
				group = append(group, lan, lan2)
			}
			s := &service{}
			s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(group...)}
			var active atomic.Bool
			s.options.SingleWANConnection = active.Load
			ctx, cancel := context.WithCancel(context.Background())
			ticks := make(chan time.Time)
			finished := make(chan error, 1)
			go func() { finished <- s.runWANLimit(ctx, ticks) }()
			defer func() {
				cancel()
				close(a.done)
				close(b.done)
				close(c.done)
				close(lan.done)
				close(lan2.done)
				<-finished
			}()
			tick := func() {
				t.Helper()
				select {
				case ticks <- time.Now():
				case <-time.After(time.Second):
					t.Fatal("reconciler stopped")
				}
			}
			tick() // Completed an iteration with the legacy policy.
			for _, conn := range []*wanLimitTestConnection{a, b, c, lan, lan2} {
				select {
				case <-conn.started:
					t.Fatal("legacy link closed")
				default:
				}
			}
			active.Store(true)
			tick()
			for _, conn := range []*wanLimitTestConnection{b, c} {
				select {
				case <-conn.started:
				case <-time.After(time.Second):
					t.Fatal("excess WAN not closed")
				}
			}
			// Simulate an attachment that completed after the activation snapshot.
			late := makeConn("late", 50, false)
			defer close(late.done)
			s.connectionsMut.Lock()
			s.connections[id] = append(s.connections[id], trackedConnection{Connection: late})
			s.connectionsMut.Unlock()
			tick()
			select {
			case <-late.started:
			case <-time.After(time.Second):
				t.Fatal("late attachment escaped limit")
			}
			tick() // Closing links remain accounted but are not selected again.
			for _, conn := range []*wanLimitTestConnection{a, lan, lan2} {
				select {
				case <-conn.started:
					t.Fatal("best WAN or LAN closed")
				default:
				}
			}
			cancel()
			select {
			case <-finished:
				t.Fatal("stopped before owned closes drained")
			default:
			}
		})
	}
}

func TestWANLimitLegacyHostAndIdleStop(t *testing.T) {
	s := &service{}
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() { done <- s.runWANLimit(ctx, ticks) }()
	select {
	case ticks <- time.Now():
	case <-time.After(time.Second):
		t.Fatal("legacy loop stalled")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle stop blocked")
	}
}

func TestWANLimitRetainsLiveAlternativeDuringClosedLinkRelease(t *testing.T) {
	id := protocol.NewDeviceID([]byte("closed-release-peer"))
	dead := &wanLimitTestConnection{id: "dead", priority: 10, started: make(chan struct{}), done: make(chan struct{})}
	live := &wanLimitTestConnection{id: "live", priority: 30, started: make(chan struct{}), done: make(chan struct{})}
	// Closed has fired, but the embedding release has not returned, so the
	// dead connection remains in the tracker exactly as in handleHellos.
	close(dead.done)
	s := &service{}
	s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(dead, live)}
	s.options.SingleWANConnection = func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	finished := make(chan struct{})
	go func() { defer close(finished); _ = s.runWANLimit(ctx, ticks) }()
	defer func() { cancel(); close(live.done); <-finished }()
	for i := 0; i < 2; i++ {
		select {
		case ticks <- time.Now():
		case <-time.After(time.Second):
			t.Fatal("reconciler stalled")
		}
	}
	// The live alternative must survive both the delayed release and its
	// eventual tracker removal, without requesting another close of dead.
	s.connectionsMut.Lock()
	s.connections[id] = testTrackedConnections(live)
	s.connectionsMut.Unlock()
	select {
	case ticks <- time.Now():
	case <-time.After(time.Second):
		t.Fatal("reconciler stalled")
	}
	cancel()
	select {
	case <-finished:
	case <-live.started:
		t.Fatal("live alternative retired in favor of closed link")
	case <-time.After(time.Second):
		t.Fatal("stop blocked")
	}
	for _, conn := range []*wanLimitTestConnection{dead, live} {
		select {
		case <-conn.started:
			t.Fatalf("unexpected close: %s", conn.id)
		default:
		}
	}
}

type revokeOnPriority struct {
	*wanLimitTestConnection

	revoke context.CancelFunc
}

func (c revokeOnPriority) Priority() int {
	c.revoke()
	return c.priority
}

func TestWANLimitRevocationDuringSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		scope, cancel := context.WithCancel(ctx)
		defer cancel()
		a := &wanLimitTestConnection{id: "first", priority: 30, started: make(chan struct{}), done: make(chan struct{})}
		b := &wanLimitTestConnection{id: "second", priority: 40, started: make(chan struct{}), done: make(chan struct{})}
		defer close(a.done)
		defer close(b.done)
		// Both links were usable when visited. Comparing them revokes the
		// preferred one before the decision to retire its alternative.
		s := &service{}
		s.options.SingleWANConnection = func() bool { return true }
		s.connections = map[protocol.DeviceID][]trackedConnection{protocol.EmptyDeviceID: {
			{Connection: a, admissionDone: scope.Done()},
			{Connection: revokeOnPriority{b, cancel}},
		}}
		go s.runWANLimit(ctx, make(chan time.Time))
		synctest.Wait()
		if scope.Err() == nil {
			t.Fatal("did not compare both connections")
		}
		select {
		case <-b.started:
			t.Error("retired alternative after the winner was revoked")
		default:
		}
	})
}

func TestClosedWANAdmissionAndCapacity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    int
		lan, wan int
		active   bool
		reject   bool
	}{
		{"single-slot reconnect", 1, 0, 0, true, false},
		{"mixed reconnect", 3, 2, 0, true, false},
		{"live WAN still occupies slot", 3, 0, 1, true, true},
		{"live total limit still enforced", 2, 2, 0, true, true},
		{"legacy accounting unchanged", 1, 0, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := protocol.NewDeviceID([]byte("reconnect"))
			cfg := config.New(protocol.LocalDeviceID)
			cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: tc.limit})
			s := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
			s.options.SingleWANConnection = func() bool { return tc.active }
			s.wantConnections = map[protocol.DeviceID]int{id: tc.limit}
			dead := &wanLimitTestConnection{id: "dead", priority: 50, done: make(chan struct{}), started: make(chan struct{})}
			close(dead.done)
			group := []protocol.Connection{dead}
			for i := 0; i < tc.lan; i++ {
				group = append(group, nativePolicyConnection{local: true, priority: 50})
			}
			for i := 0; i < tc.wan; i++ {
				group = append(group, nativePolicyConnection{priority: 50})
			}
			s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(group...)}
			// The release callback is blocked: keep the closed connection in
			// the resource tracker throughout repeated admission snapshots.
			for i := 0; i < 2; i++ {
				err := s.connectionCheckEarly(id, internalConn{priority: 50})
				if errors.Is(err, errDeviceAlreadyConnected) != tc.reject {
					t.Fatalf("admission=%v want rejection=%v", err, tc.reject)
				}
				if got := s.numConnectionsForDevice(id); got != len(group) {
					t.Fatalf("resources released early: %d", got)
				}
				count, _, _, _ := s.admissionConnections(id, s.singleWANConnection())
				want := len(group)
				if tc.active {
					want--
				}
				if count != want {
					t.Fatalf("dial/admission snapshot=%d want=%d", count, want)
				}
			}
			if !tc.reject {
				// A successful replacement must immediately occupy the live WAN
				// slot, even though the old resource is still charged.
				s.connections[id] = append(s.connections[id], trackedConnection{Connection: nativePolicyConnection{priority: 50}})
				if err := s.connectionCheckEarly(id, internalConn{priority: 50}); !errors.Is(err, errDeviceAlreadyConnected) {
					t.Fatalf("second replacement accepted: %v", err)
				}
				if got := s.numConnectionsForDevice(id); got != len(group)+1 {
					t.Fatalf("old resource dropped: %d", got)
				}
			}
		})
	}
}

func TestWANPolicySampledOnceDuringAdmission(t *testing.T) {
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprint(initial), func(t *testing.T) {
			id := protocol.NewDeviceID([]byte("policy-transition"))
			cfg := config.New(protocol.LocalDeviceID)
			cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: 3})
			s := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
			s.wantConnections = map[protocol.DeviceID]int{id: 3}
			dead := &wanLimitTestConnection{id: "dead", priority: 50, done: make(chan struct{}), started: make(chan struct{})}
			close(dead.done)
			s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(dead)}
			policy, reads := initial, 0
			s.options.SingleWANConnection = func() bool {
				reads++
				result := policy
				policy = !policy // Deterministically switch immediately after sampling.
				return result
			}
			for attempt := 0; attempt < 2; attempt++ {
				before := reads
				if err := s.connectionCheckEarly(id, internalConn{priority: 50}); err != nil {
					t.Fatalf("same-priority reconnect: %v", err)
				}
				if reads != before+1 {
					t.Fatalf("policy sampled %d times", reads-before)
				}
				if s.numConnectionsForDevice(id) != 1 {
					t.Fatal("admission refunded an unreleased resource")
				}
			}
		})
	}
}

func TestWANPolicySnapshotControlsConnectionTarget(t *testing.T) {
	id := protocol.NewDeviceID([]byte("target-transition"))
	cfg := config.New(protocol.LocalDeviceID)
	cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id, RawNumConnections: 3})
	s := &service{cfg: config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)}
	s.wantConnections = map[protocol.DeviceID]int{id: 3}
	dead := &wanLimitTestConnection{id: "dead", priority: 50, done: make(chan struct{}), started: make(chan struct{})}
	close(dead.done)
	s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(dead)}
	for _, initial := range []bool{false, true} {
		reads := 0
		policy := initial
		s.options.SingleWANConnection = func() bool {
			reads++
			result := policy
			policy = !policy
			return result
		}
		sampled := s.singleWANConnection()
		count, _, _, _ := s.admissionConnections(id, sampled)
		if got := s.desiredConnectionsToDevice(id, sampled); got != 3 {
			t.Fatalf("closed WAN incorrectly reduced target: %d", got)
		}
		if (count == 0) != initial || reads != 1 {
			t.Fatalf("inconsistent policy: initial=%v count=%d reads=%d", initial, count, reads)
		}
		if s.numConnectionsForDevice(id) != 1 {
			t.Fatal("target selection refunded an unreleased resource")
		}
	}
}

// This model has no filesystem or network work; tests run the real connection
// scheduler with fake time and stop at the admission boundary.
type dialLoopModel struct{ Model }

func (dialLoopModel) DeviceStatistics() (map[protocol.DeviceID]stats.DeviceStatistics, error) {
	return nil, nil
}

func TestPrivateLookupArrivingAfterResumeDoesNotWaitForMinuteLoop(t *testing.T) {
	for _, mode := range []string{"new", "resume", "vpn-recovery"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := protocol.NewDeviceID([]byte("peer"))
				cfg := config.Configuration{}
				if mode != "new" {
					cfg.Devices = []config.DeviceConfiguration{{DeviceID: peer, Paused: true}}
				}
				wrapped := config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)
				ctx, cancel := context.WithCancel(context.Background())
				configDone := make(chan struct{})
				go func() { defer close(configDone); _ = wrapped.Serve(ctx) }()
				var ready atomic.Bool
				var lookups, attempts atomic.Int32
				s := &service{cfg: wrapped, myID: protocol.LocalDeviceID, model: dialLoopModel{}, dialNow: make(chan struct{}, 1), dialNowDevices: make(map[protocol.DeviceID]struct{}), connectionStatusHandler: newConnectionStatusHandler(), lanChecker: &lanChecker{cfg: wrapped}}
				s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) {
					lookups.Add(1)
					if !ready.Load() {
						if mode == "vpn-recovery" {
							return nil, errors.New("candidate snapshot not ready")
						}
						return nil, nil
					}
					return []string{"private-relay://127.0.0.1:22067"}, nil
				}
				s.options.BeforeDial = func(context.Context, protocol.DeviceID, string, bool) (context.Context, func(), error) {
					attempts.Add(1)
					return nil, nil, errors.New("test admission rejection")
				}
				done := make(chan struct{})
				go func() { defer close(done); _ = s.connect(ctx) }()
				defer func() { cancel(); <-done; <-configDone }()
				// End initial ramp-up before adding/resuming the device, as in the WAN run.
				time.Sleep(300 * time.Second)
				synctest.Wait()
				from := wrapped.RawCopy()
				waiter, err := wrapped.Modify(func(c *config.Configuration) { c.Devices = []config.DeviceConfiguration{{DeviceID: peer}} })
				if err != nil {
					t.Fatal(err)
				}
				waiter.Wait()
				s.checkAndSignalConnectLoopOnUpdatedDevices(from, wrapped.RawCopy())
				synctest.Wait()
				if lookups.Load() != 1 || attempts.Load() != 0 {
					t.Fatal(lookups.Load(), attempts.Load())
				}
				ready.Store(true)
				time.Sleep(minConnectionLoopSleep)
				synctest.Wait()
				if attempts.Load() != 1 {
					t.Fatalf("new hints stranded: lookups=%d attempts=%d", lookups.Load(), attempts.Load())
				}
				// Hints do not grant admission or shorten the failed address's 30s backoff.
				time.Sleep(minConnectionLoopSleep)
				synctest.Wait()
				if attempts.Load() != 1 {
					t.Fatal("address cooldown bypassed", attempts.Load())
				}
			})
		})
	}
}

func TestDialTimeIsNotAddedToReconnectDelay(t *testing.T) { testDialTimeIsNotAdded(t, false) }
func TestManagedPoolRetryDelayDoesNotExceedFifteenSeconds(t *testing.T) {
	testDialTimeIsNotAdded(t, true)
}
func testDialTimeIsNotAdded(t *testing.T, pool bool) {
	for _, latency := range []time.Duration{10 * time.Second, 35 * time.Second} {
		t.Run(latency.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := protocol.NewDeviceID([]byte("peer"))
				wrapped := config.Wrap("", config.Configuration{}, protocol.LocalDeviceID, events.NoopLogger)
				ctx, cancel := context.WithCancel(context.Background())
				configDone := make(chan struct{})
				go func() { defer close(configDone); _ = wrapped.Serve(ctx) }()
				s := &service{cfg: wrapped, myID: protocol.LocalDeviceID, model: dialLoopModel{}, dialNow: make(chan struct{}, 1), dialNowDevices: make(map[protocol.DeviceID]struct{}), connectionStatusHandler: newConnectionStatusHandler(), lanChecker: &lanChecker{cfg: wrapped}}
				s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) {
					return []string{"private-relay://127.0.0.1:22067"}, nil
				}
				if pool {
					s.options.PrivateRelays = func(context.Context) (PrivateRelayRegistration, error) {
						return PrivateRelayRegistration{}, context.Canceled
					}
				}
				var mu sync.Mutex
				var attempts []time.Time
				s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, _ string, _ bool) (context.Context, func(), error) {
					mu.Lock()
					attempts = append(attempts, time.Now())
					first := len(attempts) == 1
					mu.Unlock()
					if first {
						select {
						case <-time.After(latency):
						case <-ctx.Done():
						}
					}
					return nil, nil, errors.New("test admission rejection")
				}
				done := make(chan struct{})
				go func() { defer close(done); _ = s.connect(ctx) }()
				defer func() { cancel(); <-done; <-configDone }()
				time.Sleep(300 * time.Second)
				synctest.Wait()
				from := wrapped.RawCopy()
				waiter, err := wrapped.Modify(func(c *config.Configuration) {
					c.Devices = []config.DeviceConfiguration{{DeviceID: peer, Addresses: []string{"dynamic"}}}
				})
				if err != nil {
					t.Fatal(err)
				}
				waiter.Wait()
				s.checkAndSignalConnectLoopOnUpdatedDevices(from, wrapped.RawCopy())
				synctest.Wait()
				expected := 30 * time.Second
				if pool {
					expected = 15 * time.Second
				}
				if latency >= expected {
					expected = latency + minConnectionLoopSleep
				}
				time.Sleep(expected)
				synctest.Wait()
				mu.Lock()
				defer mu.Unlock()
				if len(attempts) != 2 || attempts[1].Sub(attempts[0]) != expected {
					t.Fatalf("dial time added to backoff: %v", attempts)
				}
			})
		})
	}
}

func TestDisconnectedPrivateRelayStartsWithWANAttempt(t *testing.T) {
	for _, private := range []bool{false, true} {
		name := "legacy remains serial"
		if private {
			name = "private relay does not wait for WAN timeout"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config.Wrap("", config.Configuration{Options: config.OptionsConfiguration{AlwaysLocalNets: []string{"10.20.30.0/24"}}}, protocol.LocalDeviceID, events.NoopLogger)
				s := &service{lanChecker: &lanChecker{cfg: cfg}, connectionStatusHandler: newConnectionStatusHandler()}
				if private {
					s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) { return nil, nil }
					s.options.SingleWANConnection = func() bool { return true }
				}
				attempts := make(chan string, 3)
				releaseLAN, releaseWAN := make(chan struct{}), make(chan struct{})
				s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, addr string, _ bool) (context.Context, func(), error) {
					attempts <- addr
					switch addr {
					case "tcp://10.20.30.1:22000":
						<-releaseLAN
					case "tcp://192.0.2.1:22000":
						<-releaseWAN
					}
					return nil, nil, errors.New("test dial failure")
				}
				target := func(addr string, priority int) dialTarget {
					u, err := url.Parse(addr)
					if err != nil {
						t.Fatal(err)
					}
					return dialTarget{addr: addr, uri: u, priority: priority}
				}
				targets := []dialTarget{target("tcp://10.20.30.1:22000", 10), target("tcp://192.0.2.1:22000", 30), target("private-relay://192.0.2.2:22067", 50)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.dialParallel(context.Background(), protocol.LocalDeviceID, targets, semaphore.New(8), nil)
				}()
				synctest.Wait()
				if len(attempts) != 1 || <-attempts != targets[0].addr {
					t.Error("LAN must get its original first attempt")
				}
				close(releaseLAN)
				synctest.Wait()
				want := 1
				if private {
					want = 2
				}
				if len(attempts) != want {
					t.Errorf("got %d WAN attempts before direct completed, want %d", len(attempts), want)
				}
				close(releaseWAN)
				<-done
				if targets[2].priority != 50 {
					t.Error("relay connection priority changed")
				}
			})
		})
	}
}

func TestHintChangeCancelsOnlyObservedAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := make(chan struct{}), make(chan struct{})
		ctx, stop := cancelOnHintsChanged(context.Background(), a)
		defer stop()
		other, stopOther := cancelOnHintsChanged(context.Background(), b)
		defer stopOther()
		done := make(chan struct{})
		go func() { <-ctx.Done(); close(done) }()
		synctest.Wait()
		close(a)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("blocked dial not interrupted")
		}
		if other.Err() != nil {
			t.Fatal("unrelated peer canceled")
		}
	})
}

func TestHintWatcherStopAndAlreadyPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changed := make(chan struct{})
		close(changed)
		ctx, stop := cancelOnHintsChanged(context.Background(), changed)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("publication between subscribe and dial lost")
		}
		stop()
		ctx, stop = cancelOnHintsChanged(context.Background(), make(chan struct{}))
		stop()
		if ctx.Err() == nil {
			t.Fatal("attempt context retained")
		}
	})
}

func TestHintUpdateWakesSleepingAndActiveDialLoop(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprint(active), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := protocol.NewDeviceID([]byte("peer"))
				other := protocol.NewDeviceID([]byte("other"))
				otherChanged := make(chan struct{})
				var otherCanceled atomic.Bool
				wrapped := config.Wrap("", config.Configuration{}, protocol.LocalDeviceID, events.NoopLogger)
				ctx, cancel := context.WithCancel(context.Background())
				configDone := make(chan struct{})
				go func() { defer close(configDone); _ = wrapped.Serve(ctx) }()
				s := &service{cfg: wrapped, myID: protocol.LocalDeviceID, model: dialLoopModel{}, dialNow: make(chan struct{}, 1), dialNowDevices: make(map[protocol.DeviceID]struct{}), connectionStatusHandler: newConnectionStatusHandler(), lanChecker: &lanChecker{cfg: wrapped}}
				changed, next := make(chan struct{}), make(chan struct{})
				var published atomic.Bool
				var oldCalls, newCalls atomic.Int32
				s.options.LookupChanged = func(id protocol.DeviceID) <-chan struct{} {
					if id == other {
						return otherChanged
					}
					if published.Load() {
						return next
					}
					return changed
				}
				s.options.Lookup = func(_ context.Context, id protocol.DeviceID) ([]string, error) {
					if id == other {
						return []string{"tcp://192.0.2.3:22000"}, nil
					}
					out := []string{"tcp://192.0.2.1:22000"}
					if published.Load() {
						out = append(out, "private-relay://192.0.2.2:22067")
					}
					return out, nil
				}
				s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, addr string, _ bool) (context.Context, func(), error) {
					if addr == "tcp://192.0.2.3:22000" {
						<-ctx.Done()
						otherCanceled.Store(true)
						return nil, nil, ctx.Err()
					}
					if addr == "tcp://192.0.2.1:22000" {
						oldCalls.Add(1)
						if active {
							<-ctx.Done()
						}
					} else {
						newCalls.Add(1)
					}
					return nil, nil, errors.New("test admission rejected")
				}
				done := make(chan struct{})
				go func() { defer close(done); _ = s.connect(ctx) }()
				defer func() { cancel(); <-done; <-configDone }()
				time.Sleep(300 * time.Second)
				synctest.Wait()
				from := wrapped.RawCopy()
				w, err := wrapped.Modify(func(c *config.Configuration) {
					c.Devices = []config.DeviceConfiguration{{DeviceID: peer}, {DeviceID: other}}
				})
				if err != nil {
					t.Fatal(err)
				}
				w.Wait()
				s.checkAndSignalConnectLoopOnUpdatedDevices(from, wrapped.RawCopy())
				synctest.Wait()
				if oldCalls.Load() != 1 {
					t.Fatal(oldCalls.Load())
				}
				published.Store(true)
				close(changed)
				synctest.Wait()
				if otherCanceled.Load() {
					t.Fatal("other peer canceled")
				}
				if newCalls.Load() != 1 {
					t.Fatal("new candidate remained blocked", newCalls.Load())
				}
				if oldCalls.Load() != 1 {
					t.Fatal("candidate wake bypassed old address backoff", oldCalls.Load())
				}
			})
		})
	}
}

func TestSequentialPeerHintUpdatesDoNotReopenIdleBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := protocol.NewDeviceID([]byte("a")), protocol.NewDeviceID([]byte("b"))
		wrapped := config.Wrap("", config.Configuration{}, protocol.LocalDeviceID, events.NoopLogger)
		ctx, cancel := context.WithCancel(context.Background())
		configDone := make(chan struct{})
		go func() { defer close(configDone); _ = wrapped.Serve(ctx) }()
		s := &service{cfg: wrapped, myID: protocol.LocalDeviceID, model: dialLoopModel{}, dialNow: make(chan struct{}, 1), dialNowDevices: make(map[protocol.DeviceID]struct{}), connectionStatusHandler: newConnectionStatusHandler(), lanChecker: &lanChecker{cfg: wrapped}}
		ca, cb, ga, gb, never := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var phase atomic.Int32
		var aNew, bNew atomic.Int32
		var aCanceled atomic.Bool
		s.options.LookupChanged = func(id protocol.DeviceID) <-chan struct{} {
			p := phase.Load()
			if id == a {
				if p == 0 {
					return ca
				}
				return never
			}
			if id == b {
				if p < 2 {
					return cb
				}
				return never
			}
			if p == 0 {
				return ga
			}
			if p == 1 {
				return gb
			}
			return never
		}
		s.options.Lookup = func(_ context.Context, id protocol.DeviceID) ([]string, error) {
			if id == a {
				v := []string{"tcp://192.0.2.1:22000"}
				if phase.Load() > 0 {
					v = append(v, "tcp://192.0.2.11:22000")
				}
				return v, nil
			}
			v := []string{"tcp://192.0.2.2:22000"}
			if phase.Load() > 1 {
				v = append(v, "tcp://192.0.2.12:22000")
			}
			return v, nil
		}
		s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, addr string, _ bool) (context.Context, func(), error) {
			switch addr {
			case "tcp://192.0.2.1:22000":
				<-ctx.Done()
			case "tcp://192.0.2.11:22000":
				aNew.Add(1)
				<-ctx.Done()
				aCanceled.Store(true)
			case "tcp://192.0.2.12:22000":
				bNew.Add(1)
			}
			return nil, nil, errors.New("injected rejection")
		}
		done := make(chan struct{})
		go func() { defer close(done); _ = s.connect(ctx) }()
		defer func() { cancel(); <-done; <-configDone }()
		time.Sleep(300 * time.Second)
		synctest.Wait()
		from := wrapped.RawCopy()
		w, err := wrapped.Modify(func(c *config.Configuration) { c.Devices = []config.DeviceConfiguration{{DeviceID: a}, {DeviceID: b}} })
		if err != nil {
			t.Fatal(err)
		}
		w.Wait()
		s.checkAndSignalConnectLoopOnUpdatedDevices(from, wrapped.RawCopy())
		synctest.Wait()
		phase.Store(1)
		close(ca)
		close(ga)
		synctest.Wait()
		if aNew.Load() != 1 {
			t.Fatal("A not redialed", aNew.Load())
		}
		phase.Store(2)
		close(cb)
		close(gb)
		synctest.Wait()
		if bNew.Load() != 1 || aCanceled.Load() {
			t.Fatal("B stranded behind restarted A", bNew.Load(), aCanceled.Load())
		}
	})
}

func TestPrivateDialFailureDoesNotQuarantineCancelledOrDirectPaths(t *testing.T) {
	for _, tc := range []struct {
		scheme              string
		cancelled, admitted bool
		want                int
	}{{"private-relay", false, true, 1}, {"private-relay", true, true, 0}, {"private-relay", false, false, 0}, {"tcp", false, true, 0}} {
		ctx, cancel := context.WithCancel(context.Background())
		if tc.cancelled {
			cancel()
		}
		calls := 0
		s := &service{options: Options{PrivateFailure: func(id protocol.DeviceID, address string) {
			calls++
			if address != "relay://127.0.0.1:22067" {
				t.Fatal(address)
			}
		}}}
		if !tc.admitted {
			s.options.BeforeDial = func(context.Context, protocol.DeviceID, string, bool) (context.Context, func(), error) {
				return nil, nil, context.Canceled
			}
		}
		u, _ := url.Parse(tc.scheme + "://127.0.0.1:22067")
		_, err := s.dialWithAdmission(ctx, dialTarget{deviceID: protocol.LocalDeviceID, uri: u, addr: u.String(), dialer: &admissionTestDialer{}})
		cancel()
		if err == nil || calls != tc.want {
			t.Fatal(tc, calls, err)
		}
	}
}

type admissionIdentityConn struct {
	net.Conn
	certificate *x509.Certificate
	revoke      context.CancelFunc
}

func (c admissionIdentityConn) ConnectionState() tls.ConnectionState {
	c.revoke()
	return tls.ConnectionState{PeerCertificates: []*x509.Certificate{c.certificate}}
}

func TestPrivateDialAdmissionRevocationAndTransportTimeout(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wantErr      error
		wantFailures int
	}{
		{"revoked during dial", context.Canceled, 0},
		{"revoked during identity", context.Canceled, 0},
		{"transport timeout", context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := context.Background()
				scope, revoke := context.WithCancel(parent)
				defer revoke()
				releases, failures := 0, 0
				s := &service{options: Options{
					BeforeDial: func(context.Context, protocol.DeviceID, string, bool) (context.Context, func(), error) {
						return scope, func() { releases++; revoke() }, nil
					},
					PrivateFailure: func(protocol.DeviceID, string) { failures++ },
				}}
				cert := &x509.Certificate{Raw: []byte("test peer")}
				d := &admissionTestDialer{dial: func(ctx context.Context) (internalConn, error) {
					switch tc.name {
					case "revoked during identity":
						left, right := net.Pipe()
						t.Cleanup(func() { left.Close(); right.Close() })
						return internalConn{tlsConn: admissionIdentityConn{left, cert, revoke}}, nil
					case "revoked during dial":
						revoke()
					}
					<-ctx.Done()
					return internalConn{}, ctx.Err()
				}}
				u, _ := url.Parse("private-relay://127.0.0.1:22067")
				target := dialTarget{uri: u, addr: u.String(), deviceID: protocol.NewDeviceID(cert.Raw), dialer: d}
				_, err := s.dialWithAdmission(parent, target)
				if !errors.Is(err, tc.wantErr) || failures != tc.wantFailures || releases != 1 {
					t.Fatalf("err=%v failures=%d releases=%d, want %v/%d/1", err, failures, releases, tc.wantErr, tc.wantFailures)
				}
			})
		})
	}
}

func TestPrivatePermitFailurePreservesPendingTransport(t *testing.T) {
	denied := errors.New("permit already in use")
	d := &relayDialer{privateConnect: func(context.Context, protocol.DeviceID, *url.URL) (relayprotocol.PermitToken, error) {
		return "", denied
	}}
	u, _ := url.Parse("private-relay://127.0.0.1:22067")
	var failures int
	s := &service{options: Options{PrivateFailure: func(protocol.DeviceID, string) { failures++ }}}
	_, err := s.dialWithAdmission(context.Background(), dialTarget{deviceID: protocol.LocalDeviceID, addr: u.String(), uri: u, dialer: d})
	if !errors.Is(err, denied) || failures != 0 {
		t.Fatalf("permit refusal reported as a transport failure: failures=%d error=%v", failures, err)
	}
}

type admissionPipe struct{ net.Conn }

func (admissionPipe) ConnectionState() tls.ConnectionState { return tls.ConnectionState{} }

type admissionCloseOwner struct {
	protocol.Connection
	writeDone <-chan struct{}
	closed    chan struct{}
}

func (o *admissionCloseOwner) Close(error) { <-o.writeDone; close(o.closed) }

func TestCanceledManagedAdmissionInterruptsBlockedTransport(t *testing.T) {
	for _, managed := range []bool{false, true} {
		t.Run(fmt.Sprint(managed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left, right := net.Pipe()
				defer left.Close()
				defer right.Close()
				writeDone := make(chan struct{})
				go func() { defer close(writeDone); _, _ = left.Write([]byte("blocked BEP output")) }()
				synctest.Wait()
				ctx, cancel := context.WithCancel(context.Background())
				conn := internalConn{tlsConn: admissionPipe{left}}
				if managed {
					conn.privateRelay = "relay://fixture"
				}
				owner := &admissionCloseOwner{writeDone: writeDone, closed: make(chan struct{})}
				tracked := trackedConnection{Connection: owner, admissionDone: ctx.Done()}
				stop := tracked.closeOnAdmissionCancellation(ctx, ctx, conn)
				defer stop()
				cancel()
				synctest.Wait()
				completed := false
				select {
				case <-owner.closed:
					completed = true
				default:
				}
				if completed != managed {
					t.Errorf("managed=%v: owner completion=%v; stale blocked connection still occupies recovery admission", managed, completed)
				}
				left.Close()
				synctest.Wait()
				<-owner.closed
			})
		})
	}
}

type pathTestModel struct {
	Model
	added chan protocol.Connection
}

func (m pathTestModel) OnHello(protocol.DeviceID, net.Addr, protocol.Hello) error { return nil }
func (m pathTestModel) AddConnection(c protocol.Connection, _ protocol.Hello)     { m.added <- c }
func (m pathTestModel) Closed(protocol.Connection, error)                         {}

// Delay the asynchronous transport interruption to exercise the interval
// between path revocation and Close.
type heldDeadlinePipe struct {
	admissionPipe
	resume <-chan struct{}
}

func (p heldDeadlinePipe) SetDeadline(t time.Time) error {
	if !t.IsZero() { // Hello clears the handshake deadline.
		<-p.resume
	}
	return p.Conn.SetDeadline(t)
}

func newPathTestService(t *testing.T, id protocol.DeviceID) (*service, pathTestModel) {
	t.Helper()
	cfg := config.New(protocol.LocalDeviceID)
	cfg.Devices = append(cfg.Devices, config.DeviceConfiguration{DeviceID: id})
	wrapped := config.Wrap("", cfg, protocol.LocalDeviceID, events.NoopLogger)
	model := pathTestModel{added: make(chan protocol.Connection, 1)}
	s := &service{cfg: wrapped, model: model, hellos: make(chan *connWithHello),
		limiter: newLimiter(protocol.LocalDeviceID, wrapped), dialNowDevices: make(map[protocol.DeviceID]struct{})}
	t.Cleanup(func() { wrapped.Unsubscribe(s.limiter) })
	return s, model
}

func pathTestHello(t *testing.T, id protocol.DeviceID, name string, priority int) *connWithHello {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	c := newInternalConn(admissionPipe{left}, connTypeQUICServer, false, priority)
	c.connectionID = name
	return &connWithHello{c: c, remoteID: id, remoteCert: &x509.Certificate{}, hello: protocol.Hello{NumConnections: 3}}
}

type heldUpgradeOptions struct {
	config.Wrapper

	entered, resume chan struct{}
}

func (w heldUpgradeOptions) Options() config.OptionsConfiguration {
	close(w.entered)
	<-w.resume
	return w.Wrapper.Options()
}

func TestPathAdmissionUpgrade(t *testing.T) {
	for _, mode := range []string{"valid", "options", "tracker", "private", "quiesce"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte("upgrade"))
				s, model := newPathTestService(t, id)
				var revoke, revokePrivate context.CancelFunc
				var released [2]int
				var activated, privateReleased int
				s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
					scope, cancel := context.WithCancel(parent)
					i := 0
					if revoke != nil {
						i = 1
					}
					revoke = cancel
					return scope, nil, func() { released[i]++; cancel() }, nil
				}
				s.options.PrivateAdmit = func(parent context.Context, _ protocol.DeviceID, _ string) (context.Context, func(), func(), error) {
					scope, cancel := context.WithCancel(parent)
					revokePrivate = cancel
					return scope, func() { activated++ }, func() { privateReleased++; cancel() }, nil
				}
				go s.handleHellos(ctx)
				s.hellos <- pathTestHello(t, id, "old", 50)
				old := <-model.added
				next := pathTestHello(t, id, "new", 30)
				next.hello.NumConnections = 1
				if mode == "private" {
					next.c.connType, next.c.privateRelay = connTypeRelayClient, "relay://test"
				}
				if err := s.connectionCheckEarly(id, next.c); err != nil {
					t.Fatal(err)
				}
				gate := heldUpgradeOptions{s.cfg, make(chan struct{}), make(chan struct{})}
				s.cfg = gate
				s.hellos <- next
				<-gate.entered
				switch mode {
				case "options":
					revoke()
				case "private":
					revokePrivate()
				case "tracker":
					s.connectionsMut.Lock()
					close(gate.resume)
					// The only contender for admissionMu is the attaching Hello.
					// Hold the tracker until that Hello owns admissionMu.
					for s.admissionMu.TryLock() {
						s.admissionMu.Unlock()
						runtime.Gosched()
					}
					revoke()
					s.connectionsMut.Unlock()
				case "quiesce":
					if !s.admissionMu.TryLock() {
						t.Error("configuration read blocks Quiesce")
					} else {
						s.admissionMu.Unlock()
						if err := s.Quiesce(ctx); err != nil {
							t.Error(err)
						}
					}
				}
				if mode != "tracker" {
					close(gate.resume)
				}
				synctest.Wait()
				tracked, want := s.numConnectionsForDevice(id), s.wantConnectionsForDevice(id)
				switch mode {
				case "valid":
					if len(model.added) != 1 || tracked != 1 || want != 1 || released != [2]int{1, 0} {
						t.Error("valid upgrade lost")
					}
				case "quiesce":
					if len(model.added) != 0 || tracked != 0 || released != [2]int{1, 1} {
						t.Error("attachment escaped Quiesce")
					}
				default:
					select {
					case <-old.Closed():
						t.Error("revoked upgrade closed the healthy connection")
					default:
					}
					if len(model.added) != 0 || tracked != 1 || want != 3 || released != [2]int{0, 1} {
						t.Errorf("added=%d tracked=%d want=%d releases=%v", len(model.added), tracked, want, released)
					}
				}
				if mode == "private" && (activated != 0 || privateReleased != 1) {
					t.Error("invalid private activation or release", activated, privateReleased)
				}
				stop()
				synctest.Wait()
				if released != [2]int{1, 1} || s.numConnectionsForDevice(id) != 0 {
					t.Fatal("incomplete cleanup", released)
				}
			})
		})
	}
}

func TestWANLimitRevokedAdmission(t *testing.T) {
	for _, mode := range []string{"equal", "better", "private", "private-only", "detached", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte("wan-revoke"))
				s, model := newPathTestService(t, id)
				active := false
				s.options.SingleWANConnection = func() bool { return active }
				var revoke, revokePrivate context.CancelFunc
				var released []string
				if mode != "private-only" {
					s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
						if revoke != nil {
							return parent, nil, nil, nil
						}
						scope, cancel := context.WithCancel(parent)
						revoke = cancel
						return scope, nil, func() { released = append(released, "path"); cancel() }, nil
					}
				}
				s.options.PrivateAdmit = func(parent context.Context, _ protocol.DeviceID, _ string) (context.Context, func(), func(), error) {
					if mode == "detached" {
						parent = ctx
					}
					scope, cancel := context.WithCancel(parent)
					revokePrivate = cancel
					return scope, nil, func() { released = append(released, "private"); cancel() }, nil
				}
				go s.handleHellos(ctx)
				resume := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(resume) })
				defer unblock()
				first := pathTestHello(t, id, "a", 40)
				first.c.tlsConn = heldDeadlinePipe{first.c.tlsConn.(admissionPipe), resume}
				second := pathTestHello(t, id, "b", 40)
				wantRelease := "[path]"
				switch mode {
				case "private", "private-only", "detached":
					first.c.connType, first.c.privateRelay = connTypeRelayClient, "relay://test"
					wantRelease = "[private path]"
					if mode == "private-only" {
						wantRelease = "[private]"
					}
				case "better":
					first.c.priority = 30
				case "replacement":
					first.hello.NumConnections = 1
				}
				s.hellos <- first
				stale := <-model.added
				var live protocol.Connection
				if mode != "replacement" {
					// Two connections can coexist before the WAN policy activates.
					s.hellos <- second
					live = <-model.added
				}
				synctest.Wait()
				if mode == "private" || mode == "private-only" {
					revokePrivate()
				} else {
					revoke()
				}
				synctest.Wait()
				if live == nil {
					// A revoked path cannot block a replacement, with or without
					// SingleWANConnection. The old resource is still charged.
					for _, limited := range []bool{false, true} {
						active = limited
						if err := s.connectionCheckEarly(id, second.c); err != nil {
							t.Fatalf("replacement rejected (single WAN=%v): %v", limited, err)
						}
					}
					s.hellos <- second
					live = <-model.added
				}
				active = true
				for _, limited := range []bool{false, true} {
					n, worst, wan, wanWorst := s.admissionConnections(id, limited)
					if n != 1 || wan != 1 || worst != 40 || wanWorst != 40 {
						t.Errorf("single WAN=%v: admission snapshot %d %d %d %d", limited, n, worst, wan, wanWorst)
					}
				}
				ticks := make(chan time.Time)
				go s.runWANLimit(ctx, ticks)
				synctest.Wait()
				select {
				case <-stale.Closed():
					t.Error("stale connection bypassed close barrier")
				case <-live.Closed():
					t.Error("healthy WAN closed in favor of revoked connection")
				default:
				}
				if n := s.numConnectionsForDevice(id); n != 2 || len(released) != 0 {
					t.Errorf("premature removal: tracked=%d releases=%v", n, released)
				}
				unblock()
				synctest.Wait()
				if n := s.numConnectionsForDevice(id); n != 1 || fmt.Sprint(released) != wantRelease {
					t.Errorf("after close: tracked=%d releases=%v", n, released)
				}
				if err := s.connectionCheckEarly(id, second.c); !errors.Is(err, errDeviceAlreadyConnected) {
					t.Errorf("replacement failed to occupy WAN slot: %v", err)
				}
				stop()
				synctest.Wait()
				if n := s.numConnectionsForDevice(id); n != 0 {
					t.Errorf("leaked %d connections", n)
				}
			})
		})
	}
}

func TestPathAdmission(t *testing.T) {
	for _, mode := range []string{"deny", "nil", "canceled", "revoked", "before-close", "legacy", "private-deny", "private-path", "private-relay", "private-detached", "private-race"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte("path-peer"))
				s, model := newPathTestService(t, id)
				left, right := net.Pipe()
				defer right.Close()
				c := newInternalConn(admissionPipe{left}, connTypeQUICServer, true, 10)
				want := ConnectionPath{Transport: "quic", Inbound: true, Evidence: PathNonRelay}
				if mode == "before-close" {
					resume := make(chan struct{})
					defer close(resume)
					c.tlsConn = heldDeadlinePipe{admissionPipe{left}, resume}
				}
				if mode == "deny" || strings.HasPrefix(mode, "private-") {
					c.connType, c.privateRelay, c.isLocal = connTypeRelayClient, "relay://test", false
					want = ConnectionPath{Transport: "relay", Evidence: PathRelay}
				}
				var releases []string
				var revoke, revokePrivate context.CancelFunc
				activated := 0
				s.options.Admit = func(parent context.Context, _ protocol.DeviceID, _ *x509.Certificate, _ bool) (context.Context, func(), error) {
					return parent, func() { releases = append(releases, "auth") }, nil
				}
				s.options.PrivateAdmit = func(parent context.Context, _ protocol.DeviceID, _ string) (context.Context, func(), func(), error) {
					done := func() { releases = append(releases, "private") }
					if mode == "private-deny" {
						return nil, nil, done, context.Canceled
					}
					if !strings.HasPrefix(mode, "private-") {
						t.Error("private admission reached after rejection")
					}
					if mode == "private-detached" || mode == "private-race" {
						parent = ctx // Simulate a private hook that loses the path parent.
					}
					scope, cancel := context.WithCancel(parent)
					revokePrivate = cancel
					if mode == "private-race" {
						revoke()
					}
					return scope, func() { activated++ }, func() { cancel(); done() }, nil
				}
				if mode != "legacy" {
					s.options.AdmitPath = func(parent context.Context, peer protocol.DeviceID, path ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
						if peer != id || path != want {
							t.Errorf("got %v %v, want %v %v", peer, path, id, want)
						}
						scope, cancel := context.WithCancel(parent)
						revoke = cancel
						done := func() { cancel(); releases = append(releases, "path") }
						switch mode {
						case "deny":
							return scope, nil, done, errors.New("path denied")
						case "nil":
							return nil, nil, done, nil
						case "canceled":
							cancel()
						}
						return scope, nil, done, nil
					}
				}
				go s.handleHellos(ctx)
				s.hellos <- &connWithHello{c: c, remoteID: id, remoteCert: &x509.Certificate{}}
				synctest.Wait()
				expected := "[path auth]"
				switch mode {
				case "revoked", "before-close", "legacy", "private-path", "private-relay", "private-detached":
					if len(model.added) != 1 || len(releases) != 0 {
						t.Fatal("premature rejection or release", releases)
					}
					conn := <-model.added
					if strings.HasPrefix(mode, "private-") {
						expected = "[private path auth]"
						if activated != 1 {
							t.Fatal("activation count", activated)
						}
						conn.Start()
						if mode == "private-relay" {
							revokePrivate()
						} else {
							revoke()
						}
					} else if mode == "legacy" {
						expected = "[auth]"
						conn.Close(context.Canceled)
					} else if mode == "before-close" {
						conn.Start()
						revoke()
						go conn.ClusterConfig(&protocol.ClusterConfig{}, nil)
					} else {
						// Hold the first frame in the transport. Revocation must
						// free this slot without waiting for a peer read.
						conn.Start()
						go conn.ClusterConfig(&protocol.ClusterConfig{}, nil)
						synctest.Wait()
						revoke()
					}
					synctest.Wait()
					select {
					case <-conn.Closed():
					default:
						t.Fatal("connection remained open")
					}
				case "private-deny", "private-race":
					if activated != 0 {
						t.Error("activated rejected path")
					}
					expected = "[private path auth]"
				}
				if len(model.added) != 0 || s.numConnectionsForDevice(id) != 0 || fmt.Sprint(releases) != expected {
					t.Fatalf("published=%d active=%d released=%v", len(model.added), s.numConnectionsForDevice(id), releases)
				}
				if n, err := right.Read(make([]byte, 1)); n != 0 || err == nil {
					t.Fatal("unexpected payload", n, err)
				}
			})
		})
	}
}

func TestDialPathSelection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		alternative      bool
		want             connType
		checks, releases int
	}{
		{"alternative", true, connTypeQUICClient, 1, 2},
		{"no-alternative", false, -1, 1, 1},
		{"legacy", true, connTypeTCPClient, 0, 1},
		{"private-relay", false, connTypeRelayClient, 0, 1},
		{"wrong-peer", false, -1, 0, 1},
		{"canceled", false, -1, 1, 1},
		{"canceled-denied", false, -1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cert := &x509.Certificate{Raw: []byte("peer")}
				id := protocol.NewDeviceID(cert.Raw)
				s := &service{connectionStatusHandler: newConnectionStatusHandler()}
				releases, checks := 0, 0
				s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, _ string, _ bool) (context.Context, func(), error) {
					return ctx, func() { releases++ }, nil
				}
				s.options.PrivateFailure = func(protocol.DeviceID, string) { t.Error("policy rejection reported as relay failure") }
				if tc.name != "legacy" {
					s.options.AllowTCPPath = func(peer protocol.DeviceID, path ConnectionPath) bool {
						checks++
						if peer != id || path.Inbound || path.Transport != "tcp" {
							t.Error("unexpected dial path", peer, path)
						}
						if tc.name == "canceled" || tc.name == "canceled-denied" {
							cancel()
							return tc.name == "canceled"
						}
						return path.Evidence == PathDirect
					}
					s.options.AdmitPath = func(context.Context, protocol.DeviceID, ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
						t.Error("reserved a connection before Hello")
						return nil, nil, nil, context.Canceled
					}
				}

				// A wrapped outgoing TCP connection has no direct path evidence.
				// The lower-priority QUIC target must stay eligible in this round.
				target := func(kind connType, scheme string, priority int) (dialTarget, net.Conn) {
					left, right := net.Pipe()
					t.Cleanup(func() { left.Close(); right.Close() })
					d := &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
						conn := newInternalConn(admissionIdentityConn{left, cert, func() {}}, kind, kind != connTypeRelayClient, priority)
						if scheme == "private-relay" {
							conn.privateRelay = "relay://127.0.0.1:22000"
						}
						return conn, nil
					}}
					u := &url.URL{Scheme: scheme, Host: "127.0.0.1:22000"}
					return dialTarget{deviceID: id, uri: u, addr: u.String(), dialer: d, priority: priority}, right
				}
				kind, scheme := connTypeTCPClient, "tcp"
				if tc.name == "private-relay" {
					// A policy change after BeforeDial must reach final admission.
					// Closing before Hello would trigger PrivateFailure on the peer.
					kind, scheme = connTypeRelayClient, "private-relay"
				}
				first, peer := target(kind, scheme, 10)
				if tc.name == "wrong-peer" {
					first.deviceID = protocol.NewDeviceID([]byte("other"))
				}
				targets := []dialTarget{first}
				if tc.alternative {
					alt, _ := target(connTypeQUICClient, "quic", 20)
					targets = append(targets, alt)
				}
				s.setConnectionStatus(first.addr, nil)
				got, ok := s.dialParallel(ctx, id, targets, semaphore.New(2), nil)
				if ok {
					defer got.Close()
				}
				status, recorded := s.ConnectionStatus()[first.addr]
				if ctx.Err() != nil && (!recorded || status.Error != nil) {
					t.Fatal("canceled dial overwrote the last successful status")
				}
				if tc.name == "no-alternative" && status.Error == nil {
					t.Fatal("policy rejection was not recorded")
				}
				if checks != tc.checks || releases != tc.releases {
					t.Fatalf("checks=%d releases=%d", checks, releases)
				}
				if ok != (tc.want != -1) || ok && got.connType != tc.want {
					t.Fatalf("winner=%v ok=%v, want %v", got.connType, ok, tc.want)
				}
				if ok && got.connType == kind {
					return
				}
				// No Hello or other data may escape on a rejected transport.
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				if n, err := peer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
					t.Fatalf("rejected transport: n=%d err=%v", n, err)
				}
			})
		})
	}
}

func TestPathGuardRefreshAtCommit(t *testing.T) {
	for _, mode := range []string{"allow", "deny", "changedAgain", "quiesce", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte("refresh"))
				s, model := newPathTestService(t, id)
				var current atomic.Bool
				current.Store(true)
				resume := make(chan struct{})
				admissions, releases, reads := 0, 0, 0
				var revoke context.CancelFunc
				s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
					admissions++
					scope, cancel := context.WithCancel(parent)
					revoke = cancel
					guard := &protocol.PathGuard{Current: current.Load, Refresh: func() bool {
						reads++
						if !s.admissionMu.TryLock() {
							t.Error("refresh under admission lock")
						} else {
							s.admissionMu.Unlock()
						}
						if !s.connectionsMut.TryLock() {
							t.Error("refresh under tracker lock")
						} else {
							s.connectionsMut.Unlock()
						}
						<-resume
						current.Store(mode != "changedAgain" && mode != "deny")
						return mode != "deny"
					}}
					return scope, guard, func() { releases++; cancel() }, nil
				}
				go s.handleHellos(ctx)
				gate := heldUpgradeOptions{s.cfg, make(chan struct{}), make(chan struct{})}
				s.cfg = gate
				s.hellos <- pathTestHello(t, id, "refresh", 20)
				<-gate.entered
				current.Store(false)
				close(gate.resume)
				synctest.Wait()
				if reads != 1 || len(model.added) != 0 || releases != 0 {
					t.Fatal("refresh not pending", reads, releases)
				}
				if mode == "quiesce" {
					if err := s.Quiesce(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "cancel" {
					revoke()
				}
				close(resume)
				synctest.Wait()
				want := 0
				if mode == "allow" {
					want = 1
				}
				if reads != 1 || admissions != 1 || len(model.added) != want || s.numConnectionsForDevice(id) != want || releases != 1-want {
					t.Fatal("incorrect commit", reads, admissions, len(model.added), releases)
				}
				stop()
				synctest.Wait()
				if releases != 1 || s.numConnectionsForDevice(id) != 0 {
					t.Fatal("leak or double release", releases)
				}
			})
		})
	}
}

func TestPathGuardRefreshDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		id := protocol.NewDeviceID([]byte("drain"))
		s, model := newPathTestService(t, id)
		var current atomic.Bool
		current.Store(true)
		entered, resume := make(chan struct{}), make(chan struct{})
		var g *protocol.PathGuard
		releases := 0
		s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
			g = &protocol.PathGuard{Current: current.Load, Refresh: func() bool {
				current.Store(true)
				close(entered)
				<-resume
				return true
			}}
			return parent, g, func() { releases++ }, nil
		}
		go s.handleHellos(ctx)
		hello := pathTestHello(t, id, "drain", 20)
		s.hellos <- hello
		conn := <-model.added
		conn.Start()
		synctest.Wait()
		current.Store(false)
		conn.ClusterConfig(&protocol.ClusterConfig{}, nil)
		<-entered
		// The reader closes independently of the writer doing the slow check.
		hello.c.Close()
		<-conn.Closed()
		for g.Valid() {
			runtime.Gosched()
		}
		if releases != 0 || s.numConnectionsForDevice(id) != 1 {
			t.Error("released while refreshing")
		}
		close(resume)
		synctest.Wait()
		if releases != 1 || s.numConnectionsForDevice(id) != 0 {
			t.Error("release incomplete", releases)
		}
	})
}

func TestPathGuardStaleWANWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var current atomic.Bool
		current.Store(true)
		a := &wanLimitTestConnection{id: "preferred", priority: 30, started: make(chan struct{}), done: make(chan struct{})}
		b := &wanLimitTestConnection{id: "backup", priority: 40, started: make(chan struct{}), done: make(chan struct{})}
		defer close(a.done)
		defer close(b.done)
		s := &service{}
		s.options.SingleWANConnection = func() bool { return true }
		g := &protocol.PathGuard{Current: current.Load, Refresh: func() bool { t.Error("tracker invoked refresh"); return false }}
		s.connections = map[protocol.DeviceID][]trackedConnection{protocol.EmptyDeviceID: {
			{Connection: a, guard: g},
			{Connection: revokeOnPriority{b, func() { current.Store(false) }}},
		}}
		go s.runWANLimit(ctx, make(chan time.Time))
		synctest.Wait()
		n, _, wan, _ := s.admissionConnections(protocol.EmptyDeviceID, true)
		if current.Load() || n != 1 || wan != 1 || s.numConnectionsForDevice(protocol.EmptyDeviceID) != 2 {
			t.Error("stale eligibility or accounting", n, wan)
		}
		select {
		case <-b.started:
			t.Error("stale winner evicted alternative")
		default:
		}
	})
}

// No interval with a valid guard and live private admission at the
// attachment boundary. Pause just before the guard's atomic load.
func TestPathGuardRelayAtCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		id := protocol.NewDeviceID([]byte("relay attachment"))
		s, model := newPathTestService(t, id)
		var current, pause atomic.Bool
		current.Store(true)
		entered, resume := make(chan struct{}), make(chan struct{})
		guard := &protocol.PathGuard{Current: func() bool {
			if pause.CompareAndSwap(true, false) {
				close(entered)
				<-resume
			}
			return current.Load()
		}, Refresh: func() bool { current.Store(true); return true }}
		var cancelRelay context.CancelFunc
		var activated, released atomic.Int32
		s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
			return parent, guard, nil, nil
		}
		s.options.PrivateAdmit = func(parent context.Context, _ protocol.DeviceID, _ string) (context.Context, func(), func(), error) {
			scope, cancel := context.WithCancel(parent)
			cancelRelay = cancel
			return scope, func() { activated.Add(1) }, func() { released.Add(1); cancel() }, nil
		}
		gate := heldUpgradeOptions{s.cfg, make(chan struct{}), make(chan struct{})}
		s.cfg = gate
		go s.handleHellos(ctx)
		h := pathTestHello(t, id, "relay", 50)
		h.c.connType, h.c.privateRelay = connTypeRelayClient, "relay://test"
		s.hellos <- h
		<-gate.entered
		current.Store(false)
		pause.Store(true)
		close(gate.resume)
		<-entered
		cancelRelay()
		// Host watcher updates the cached SCM observation independently of
		// the private relay's irrevocably canceled child scope.
		current.Store(true)
		close(resume)
		synctest.Wait()
		if len(model.added) != 0 {
			t.Errorf("admitted canceled relay: model=%d activated=%d released=%d", len(model.added), activated.Load(), released.Load())
		}
		if activated.Load() != 0 || released.Load() != 1 || s.numConnectionsForDevice(id) != 0 {
			t.Fatal("unexpected lifecycle")
		}
	})
}

func TestPathGuardRouteChangeCapacity(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		target                  int
		wan, upgrade, unguarded bool
	}{
		{name: "singleWAN", target: 3, wan: true},
		{name: "targetOne", target: 1},
		{name: "fullLAN", target: 3},
		{name: "upgrade", target: 3, wan: true, upgrade: true},
		{name: "optionalGuard", target: 1, unguarded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte(tc.name))
				s, model := newPathTestService(t, id)
				singleWAN := true
				s.options.SingleWANConnection = func() bool { return singleWAN }
				var current atomic.Bool
				current.Store(true)
				n := tc.target
				if tc.wan {
					n = 1
				}
				var admitted int
				var released atomic.Int32
				s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
					admitted++
					guard := &protocol.PathGuard{Current: current.Load}
					if admitted > n {
						if tc.unguarded {
							guard = nil
						}
						// Restore the old route and the WAN limit during admission.
						singleWAN = true
						current.Store(true)
					}
					return parent, guard, func() { released.Add(1) }, nil
				}
				go s.handleHellos(ctx)
				next := pathTestHello(t, id, "new", 50)
				next.c.isLocal = !tc.wan
				if tc.upgrade {
					next.c.priority = 10
				}
				// The new Hello started before the final slot was filled.
				if err := s.connectionCheckEarly(id, next.c); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < n; i++ {
					old := pathTestHello(t, id, fmt.Sprint(i), 50)
					old.c.isLocal, old.hello.NumConnections = !tc.wan, tc.target
					s.hellos <- old
					<-model.added
				}
				synctest.Wait()
				current.Store(false)
				if count, _, _, _ := s.admissionConnections(id, true); count != 0 {
					t.Fatal("stale links still eligible", count)
				}
				err := s.connectionCheckEarly(id, next.c)
				if tc.upgrade && err != nil || !tc.upgrade && !errors.Is(err, errDeviceAlreadyConnected) {
					t.Error("incorrect reservation during refresh", err)
				}
				// Pass the WAN prefilter to exercise the commit independently.
				singleWAN = false
				s.hellos <- next
				synctest.Wait()
				if admitted != n+1 || released.Load() != 1 || s.numConnectionsForDevice(id) != n || s.wantConnectionsForDevice(id) != tc.target || (len(model.added) == 1) != tc.upgrade {
					t.Errorf("admitted=%d released=%d tracked=%d target=%d new=%d", admitted, released.Load(), s.numConnectionsForDevice(id), s.wantConnectionsForDevice(id), len(model.added))
				}
				stop()
				synctest.Wait()
				if int(released.Load()) != admitted || s.numConnectionsForDevice(id) != 0 {
					t.Error("incomplete drain", released.Load(), admitted)
				}
			})
		})
	}
}

// The first upgrade is registered but the displaced connection is still
// writing its Close frame. It must not justify another identical upgrade.
func TestPathGuardUpgradeDrain(t *testing.T) {
	for _, local := range []bool{true, false} {
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				id := protocol.NewDeviceID([]byte("draining upgrade"))
				s, model := newPathTestService(t, id)
				s.options.SingleWANConnection = func() bool { return true }
				var oldCurrent atomic.Bool
				oldCurrent.Store(true)
				var admitted int
				var released atomic.Int32
				s.options.AdmitPath = func(parent context.Context, _ protocol.DeviceID, _ ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
					admitted++
					current := func() bool { return true }
					if admitted == 1 {
						current = oldCurrent.Load
					}
					return parent, &protocol.PathGuard{Current: current}, func() { released.Add(1) }, nil
				}
				go s.handleHellos(ctx)
				hello := func(name string, priority int) *connWithHello {
					h := pathTestHello(t, id, name, priority)
					h.c.isLocal = local
					if local {
						h.hello.NumConnections = 1
					}
					return h
				}
				old := hello("old", 20)
				s.hellos <- old
				conn := <-model.added
				conn.Start() // The other end of the pipe never reads.
				synctest.Wait()
				oldCurrent.Store(false)
				a, b := hello("a", 10), hello("b", 10)
				if err := s.connectionCheckEarly(id, b.c); err != nil {
					t.Fatal("real upgrade rejected", err)
				}
				s.hellos <- a
				<-model.added
				synctest.Wait()
				if s.numConnectionsForDevice(id) != 2 || released.Load() != 0 {
					t.Fatal("old connection did not retain its reservation")
				}
				if err := s.connectionCheckEarly(id, b.c); !errors.Is(err, errDeviceAlreadyConnected) {
					t.Error("draining link justified duplicate upgrade", err)
				}
				s.hellos <- b // The pre-Hello check could also have run before A.
				// Wait for the serialized Hello decision, not a second Close
				// that may be joining the blocked send through sync.Once.
				barrier := pathTestHello(t, id, "barrier", 0)
				barrier.err = context.Canceled
				s.hellos <- barrier
				old.c.Close()
				synctest.Wait()
				if len(model.added) != 0 || s.numConnectionsForDevice(id) != 1 || int(released.Load()) != admitted-1 {
					t.Errorf("duplicate after drain: new=%d tracked=%d released=%d/%d", len(model.added), s.numConnectionsForDevice(id), released.Load(), admitted)
				}
				stop()
				synctest.Wait()
				if int(released.Load()) != admitted || s.numConnectionsForDevice(id) != 0 {
					t.Error("incomplete drain", released.Load(), admitted)
				}
			})
		})
	}
}

// Without AdmitPath the standalone prefilter still considers the worst
// link during an overlapping upgrade, until that link actually closes.
func TestPathGuardStandaloneAdmission(t *testing.T) {
	id := protocol.NewDeviceID([]byte("standalone"))
	s, _ := newPathTestService(t, id)
	s.wantConnections = map[protocol.DeviceID]int{id: 1}
	s.connections = map[protocol.DeviceID][]trackedConnection{id: testTrackedConnections(
		nativePolicyConnection{local: true, priority: 20},
		nativePolicyConnection{local: true, priority: 10},
	)}
	next := internalConn{isLocal: true, priority: 10}
	if err := s.connectionCheckEarly(id, next); err != nil {
		t.Fatal("standalone upgrade prefilter changed", err)
	}
	s.connections[id] = s.connections[id][1:]
	if err := s.connectionCheckEarly(id, next); !errors.Is(err, errDeviceAlreadyConnected) {
		t.Fatal("standalone limit after close", err)
	}
}

// Hold the better TCP upgrade until a parallel relay could win. A QUIC
// link waiting for revalidation may still keep the single WAN slot.
func TestPathGuardPrivateRelayDialPriority(t *testing.T) {
	for _, state := range []string{"current", "pending", "revoked", "closed"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert := &x509.Certificate{Raw: []byte("peer")}
				id := protocol.NewDeviceID(cert.Raw)
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				s.lanChecker = &lanChecker{cfg: s.cfg}
				s.options.SingleWANConnection = func() bool { return true }
				s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) {
					return []string{"tcp://192.0.2.1:22000", "private-relay://192.0.2.2:22067"}, nil
				}
				s.options.AdmitPath = func(context.Context, protocol.DeviceID, ConnectionPath) (context.Context, *protocol.PathGuard, func(), error) {
					t.Error("unexpected post-Hello admission")
					return nil, nil, nil, context.Canceled
				}
				old := &wanLimitTestConnection{priority: 40, done: make(chan struct{})}
				revoked := make(chan struct{})
				current := state == "current"
				guard := &protocol.PathGuard{Current: func() bool { return current }, Refresh: func() bool { current = true; return true }}
				want := connTypeTCPClient
				switch state {
				case "revoked":
					close(revoked)
					want = connTypeRelayClient
				case "closed":
					close(old.done)
					want = connTypeRelayClient
				}
				s.connections = map[protocol.DeviceID][]trackedConnection{id: {{Connection: old, guard: guard, pathDone: revoked}}}
				s.wantConnections = map[protocol.DeviceID]int{id: 3}
				peer, _ := s.cfg.Device(id)
				targets, _ := s.resolveDialTargets(t.Context(), time.Now(), s.cfg.RawCopy(), peer, make(nextDialRegistry), false, worstDialerPriority, true)
				resume := make(chan struct{})
				for i, target := range targets {
					left, right := net.Pipe()
					t.Cleanup(func() { left.Close(); right.Close() })
					targets[i].dialer = &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
						kind := connTypeRelayClient
						if target.uri.Scheme == "tcp" {
							kind = connTypeTCPClient
							<-resume
						}
						return newInternalConn(admissionIdentityConn{left, cert, func() {}}, kind, false, target.priority), nil
					}}
				}
				result := make(chan internalConn, 1)
				go func() {
					winner, ok := s.dialParallel(t.Context(), id, targets, semaphore.New(4), nil)
					if !ok {
						t.Error("no winner")
					}
					result <- winner
				}()
				synctest.Wait()
				if state == "pending" && !guard.Recheck() {
					t.Error("old path did not recover")
				}
				close(resume)
				winner := <-result
				synctest.Wait()
				if winner.tlsConn == nil {
					t.Fatal("missing transport")
				}
				defer winner.Close()
				if err := s.connectionCheckEarly(id, winner); err != nil || winner.connType != want {
					t.Errorf("winner=%v pre-Hello=%v, want %v", winner.connType, err, want)
				}
			})
		})
	}
}

// Supply the transport result directly so timing tests do not depend on
// the kernel delivering both SYNs in the same scheduling window.
func TestTCPRetryTiming(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		now                     time.Duration
		initial, force, expired bool
	}{
		{"regular", 10 * time.Second, false, false, false},
		{"startup", 5 * time.Second, true, false, false},
		{"forced", time.Second, false, true, false},
		{"expired", 16 * time.Second, false, false, true},
	} {
		for _, larger := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/larger=%t", tc.name, larger), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					id := protocol.DeviceID{1, 2, 3, 4, 5, 6, 7, 8, 2}
					s, _ := newPathTestService(t, id)
					s.connectionStatusHandler = newConnectionStatusHandler()
					s.lanChecker = &lanChecker{cfg: s.cfg}
					s.myID = id
					s.myID[8] = 1
					offset := 200 * time.Millisecond
					if larger {
						s.myID[8] = 3
						offset = 400 * time.Millisecond
					}
					peer, _ := s.cfg.Device(id)
					const addr = "tcp://127.0.0.1:22001"
					s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) { return []string{addr}, nil }
					reg := make(nextDialRegistry)
					start := time.Now()
					var at []time.Duration
					s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, _ string, _ bool) (context.Context, func(), error) {
						at = append(at, time.Since(start))
						return ctx, func() {}, nil
					}
					run := func(initial bool, err error) {
						tgts, _ := s.resolveDialTargets(t.Context(), time.Now(), s.cfg.RawCopy(), peer, reg, initial, worstDialerPriority, false)
						if len(tgts) != 1 {
							t.Fatalf("unexpected targets: %d", len(tgts))
						}
						tgts[0].dialer = &admissionTestDialer{dial: func(context.Context) (internalConn, error) { return internalConn{}, err }}
						idle := make(chan struct{})
						close(idle)
						s.dialWithHintUpdates(t.Context(), dialQueueEntry{id: id, targets: tgts}, nil, reg, semaphore.New(1), idle, func(int) bool { return true })
					}
					run(false, reusedTCPHandshakeError{io.ErrUnexpectedEOF})
					reg.set(id, addr, start.Add(10*time.Second))
					if tc.expired {
						time.Sleep(11 * time.Second)
						if reg.sleepDurationAndCleanup(time.Now()) != 0 {
							t.Fatal("expected expired address")
						}
					}
					time.Sleep(tc.now - time.Since(start))
					if tc.force {
						reg.redialDevice(id, time.Now())
					}
					run(tc.initial, io.EOF)
					time.Sleep(time.Second)
					run(true, io.EOF)
					if len(at) != 3 || at[0] != 0 || at[1] != tc.now+offset || at[2] != at[1]+time.Second {
						t.Fatalf("admissions %v, want one offset %v after %v", at, offset, tc.now)
					}
				})
			})
		}
	}
}

func TestTCPRetryInterruption(t *testing.T) {
	for _, mode := range []string{"cancel", "quiesce", "hints", "policy", "winner", "late"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert := &x509.Certificate{Raw: []byte("peer")}
				id := protocol.NewDeviceID(cert.Raw)
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				s.networkCtx, s.networkCancel = context.WithCancel(t.Context())
				defer s.networkCancel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				changed := make(chan struct{})
				ctx, stop := cancelOnHintsChanged(ctx, changed)
				defer stop()
				sem := semaphore.New(3)
				r := nextDialRegistry{id: {tcpRetry: map[string]bool{"tcp://a": true, "tcp://b": true}}}
				var admissions, releases, checks atomic.Int32
				allowed := atomic.Bool{}
				allowed.Store(true)
				s.options.BeforeDial = func(ctx context.Context, _ protocol.DeviceID, a string, _ bool) (context.Context, func(), error) {
					if a == "tcp://a" || a == "tcp://b" {
						admissions.Add(1)
						if !allowed.Load() {
							return nil, func() { releases.Add(1) }, errors.New("policy denied")
						}
					}
					return ctx, func() {}, nil
				}
				delayed := func(a string) dialTarget {
					return dialTarget{deviceID: id, addr: a, dialer: &admissionTestDialer{dial: func(context.Context) (internalConn, error) { checks.Add(1); return internalConn{}, io.EOF }}}
				}
				targets := []dialTarget{delayed("tcp://a"), delayed("tcp://b")}
				release := make(chan struct{})
				if mode == "winner" || mode == "late" {
					left, right := net.Pipe()
					defer right.Close()
					targets = append(targets, dialTarget{deviceID: id, addr: "quic://c", dialer: &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
						<-release
						return newInternalConn(admissionIdentityConn{left, cert, func() {}}, connTypeQUICClient, false, 1), nil
					}}})
				}
				late := make(chan struct{})
				if mode == "late" {
					targets = append(targets, dialTarget{deviceID: id, addr: "tcp://late", dialer: &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
						<-late
						return internalConn{}, reusedTCPHandshakeError{io.EOF}
					}}})
				}
				start := time.Now()
				done := make(chan bool, 1)
				go func() {
					c, ok := s.dialParallel(ctx, id, targets, sem, r)
					if ok {
						c.Close()
					}
					done <- ok
				}()
				synctest.Wait()
				if n := sem.Available(); n != 5-len(targets) || admissions.Load() != 0 {
					t.Fatalf("reservation while waiting: %d available, %d admissions", n, admissions.Load())
				}
				switch mode {
				case "cancel":
					cancel()
				case "hints":
					close(changed)
				case "quiesce":
					if err := s.Quiesce(t.Context()); err != nil {
						t.Fatal(err)
					}
				case "policy":
					allowed.Store(false)
				default:
					close(release)
				}
				won := <-done
				if won != (mode == "winner" || mode == "late") {
					t.Fatal("unexpected winner", won)
				}
				if mode == "policy" {
					if time.Since(start) != 200*time.Millisecond || admissions.Load() != 2 || releases.Load() != 2 {
						t.Fatal("shared delay or admission release", time.Since(start), admissions.Load(), releases.Load())
					}
				} else if time.Since(start) != 0 || admissions.Load() != 0 {
					t.Fatal("delayed cancel or winner", time.Since(start), admissions.Load())
				}
				close(late)
				synctest.Wait()
				if r[id].tcpRetry["tcp://late"] || sem.Available() != 3 || checks.Load() != 0 {
					t.Fatal("late feedback, quota leak or unauthorized dial")
				}
			})
		})
	}
}

func TestTCPRetryCleanup(t *testing.T) {
	id := protocol.NewDeviceID([]byte("peer"))
	start := time.Now()
	r := make(nextDialRegistry)
	for i := 0; i < dialCoolDownMaxAttempts; i++ {
		r.redialDevice(id, start)
	}
	r.set(id, "tcp://a", start.Add(10*time.Second))
	d := r[id]
	d.tcpRetry = map[string]bool{"tcp://a": true}
	r[id] = d
	r.redialDevice(id, start.Add(time.Second))
	if r.get(id, "tcp://a").IsZero() || !r[id].tcpRetry["tcp://a"] {
		t.Fatal("cooldown bypassed")
	}
	r.redialDevice(id, start.Add(dialCoolDownDelay+time.Second))
	if !r.get(id, "tcp://a").IsZero() || !r[id].tcpRetry["tcp://a"] {
		t.Fatal("forced retry lost offset")
	}
	r.sleepDurationAndCleanup(start.Add(dialCoolDownDelay + time.Second))
	if len(r) != 0 {
		t.Fatal("retained missing address")
	}
}

func TestTCPRetryBlockedQuota(t *testing.T) {
	for _, mode := range []string{"cancel", "quiesce"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := protocol.NewDeviceID([]byte("peer"))
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				s.networkCtx, s.networkCancel = context.WithCancel(t.Context())
				defer s.networkCancel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				sem := semaphore.New(1)
				sem.Take(1)
				r := nextDialRegistry{id: {tcpRetry: map[string]bool{"tcp://a": true}}}
				d := &admissionTestDialer{}
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.dialParallel(ctx, id, []dialTarget{{deviceID: id, addr: "tcp://a", dialer: d}}, sem, r)
				}()
				time.Sleep(time.Second)
				synctest.Wait()
				if mode == "cancel" {
					cancel()
				} else if err := s.Quiesce(t.Context()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Error("stalled on another device's quota after " + mode)
				}
				sem.Give(1)
				<-done
				if sem.Available() != 1 || d.calls != 0 {
					t.Fatal("quota or dial after stop")
				}
			})
		})
	}
}

// A TLS winner may still fail at Hello. The next round must let the
// skipped addresses compete without another offset.
func TestTCPRetryWinner(t *testing.T) {
	for _, quota := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", quota), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert := &x509.Certificate{Raw: []byte("peer")}
				id := protocol.NewDeviceID(cert.Raw)
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				left, right := net.Pipe()
				defer right.Close()
				defer left.Close()
				after := 50 * time.Millisecond
				if quota {
					after = 250 * time.Millisecond
				}
				fast := &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
					time.Sleep(after)
					return newInternalConn(admissionIdentityConn{left, cert, func() {}}, connTypeTCPClient, true, 10), nil
				}}
				targets := []dialTarget{{deviceID: id, addr: "tcp://first", dialer: fast}}
				retry := map[string]bool{"tcp://a": true, "tcp://b": true, "tcp://other": true}
				r := nextDialRegistry{id: {tcpRetry: retry}}
				var attempts atomic.Int32
				for _, addr := range []string{"tcp://a", "tcp://b"} {
					targets = append(targets, dialTarget{deviceID: id, addr: addr, dialer: &admissionTestDialer{dial: func(ctx context.Context) (internalConn, error) {
						attempts.Add(1)
						select {
						case <-ctx.Done():
							return internalConn{}, ctx.Err()
						case <-time.After(10 * time.Second):
							return internalConn{}, io.EOF
						}
					}}})
				}
				sem := semaphore.New(3)
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan bool, 1)
				go func() {
					c, ok := s.dialParallel(ctx, id, targets, sem, r)
					cancel()
					if ok {
						c.Close()
					}
					done <- ok
				}()
				if quota {
					time.Sleep(100 * time.Millisecond)
					sem.Take(2) // Other peers use the spare slots during the offset.
				}
				if !<-done {
					t.Fatal("lost winner")
				}
				if quota {
					sem.Give(2)
				}
				synctest.Wait()
				if elapsed := time.Since(start); elapsed != after || attempts.Load() != 0 || sem.Available() != 3 {
					t.Errorf("winner after %v, extra attempts %d, free slots %d", elapsed, attempts.Load(), sem.Available())
				}
				if len(retry) != 1 || !retry["tcp://other"] {
					t.Errorf("unexpected pending offsets %v", retry)
				}
			})
		})
	}
}

func TestTCPRetryHintChange(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := protocol.DeviceID{2}
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				s.lanChecker = &lanChecker{cfg: s.cfg}
				const addr = "tcp://127.0.0.1:22000"
				const other = "tcp://127.0.0.1:22001"
				const wan = "tcp://192.0.2.1:22000"
				const fallback = "tcp://192.0.2.2:22000"
				s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) {
					return []string{addr, other, wan, fallback}, nil
				}
				peer, _ := s.cfg.Device(id)
				r := nextDialRegistry{id: {nextDial: map[string]time.Time{}, tcpRetry: map[string]bool{addr: true, wan: true}}}
				// The lower priority group contains both a staggered and an ordinary address.
				prior := time.Now().Add(-time.Second)
				r.set(id, fallback, prior)
				resolve := func() []dialTarget {
					ts, _ := s.resolveDialTargets(t.Context(), time.Now(), s.cfg.RawCopy(), peer, r, false, worstDialerPriority, false)
					return ts
				}
				ts := resolve()
				if len(ts) != 4 || ts[2].priority <= ts[0].priority || ts[3].priority != ts[2].priority {
					t.Fatal("missing targets")
				}
				pending, tried := &admissionTestDialer{}, &admissionTestDialer{}
				later, ordinary := &admissionTestDialer{}, &admissionTestDialer{}
				ts[0].dialer, ts[1].dialer, ts[2].dialer, ts[3].dialer = pending, tried, later, ordinary
				if busy {
					// Failure in a completed group creates a new offset, but its
					// actual attempt must still count towards backoff.
					ts[1].priority = ts[0].priority - 1
					tried.dial = func(context.Context) (internalConn, error) { return internalConn{}, reusedTCPHandshakeError{io.EOF} }
				}
				deadline := r.get(id, other)
				sem := semaphore.New(1)
				changed := make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.dialWithHintUpdates(t.Context(), dialQueueEntry{id: id, targets: ts}, changed, r, sem, nil, func(delta int) bool { return delta < 0 })
				}()
				synctest.Wait()
				if busy {
					sem.Take(1)
					time.Sleep(time.Second)
				}
				close(changed)
				<-done
				if busy {
					sem.Give(1)
				}
				if got := r.get(id, fallback); !got.Equal(prior) || ordinary.calls != 0 {
					t.Fatalf("unattempted fallback: calls %d, deadline %v, want %v", ordinary.calls, got, prior)
				}
				ts = resolve()
				if pending.calls != 0 || tried.calls != 1 || later.calls != 0 || !r.get(id, other).Equal(deadline) || r[id].tcpRetry[other] != busy {
					t.Fatalf("calls %d/%d/%d, previously attempted address has deadline %v", pending.calls, tried.calls, later.calls, r.get(id, other))
				}
				if len(ts) != 3 || ts[0].addr != addr || ts[1].addr != wan || ts[2].addr != fallback || !r[id].tcpRetry[addr] || !r[id].tcpRetry[wan] {
					t.Fatalf("re-resolved %d targets, pending offsets %v", len(ts), r[id].tcpRetry)
				}
				ts[0].dialer, ts[1].dialer, ts[2].dialer = pending, later, ordinary
				start := time.Now()
				s.dialParallel(t.Context(), id, ts, sem, r)
				if pending.calls != 1 || later.calls != 1 || ordinary.calls != 1 || time.Since(start) != 400*time.Millisecond || r[id].tcpRetry[addr] || r[id].tcpRetry[wan] {
					t.Fatal("lost or repeated offset")
				}
			})
		})
	}
}

func TestTCPRetryConfiguration(t *testing.T) {
	for _, mode := range []string{"pause", "remove", "network", "replace", "private", "shared", "steady"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := protocol.DeviceID{2}
				s, _ := newPathTestService(t, id)
				s.connectionStatusHandler = newConnectionStatusHandler()
				s.lanChecker = &lanChecker{cfg: s.cfg}
				ctx, cancel := context.WithCancel(t.Context())
				served := make(chan struct{})
				go func() { defer close(served); _ = s.cfg.Serve(ctx) }()
				defer func() { cancel(); <-served }()
				const addr = "tcp://127.0.0.1:22000"
				edit := func(change func(*config.DeviceConfiguration)) {
					w, err := s.cfg.Modify(func(c *config.Configuration) { _, i, _ := c.Device(id); change(&c.Devices[i]) })
					if err != nil {
						t.Fatal(err)
					}
					w.Wait()
				}
				if mode == "private" || mode == "shared" {
					s.options.Lookup = func(context.Context, protocol.DeviceID) ([]string, error) { return []string{addr}, nil }
				}
				if mode != "private" {
					edit(func(d *config.DeviceConfiguration) { d.Addresses = []string{addr} })
				}
				r := nextDialRegistry{id: {nextDial: map[string]time.Time{}, tcpRetry: map[string]bool{addr: true}}}
				peer, _ := s.cfg.Device(id)
				ts, _ := s.resolveDialTargets(ctx, time.Now(), s.cfg.RawCopy(), peer, r, false, worstDialerPriority, false)
				if len(ts) != 1 {
					t.Fatal(len(ts))
				}
				tcp, lower := &admissionTestDialer{}, &admissionTestDialer{}
				ts[0].dialer = tcp
				if mode == "pause" || mode == "remove" {
					ts = append(ts, dialTarget{deviceID: id, addr: "quic://127.0.0.1:22000", priority: ts[0].priority + 1, dialer: lower})
				}
				sem := semaphore.New(1)
				done := make(chan struct{})
				go func() { defer close(done); s.dialParallel(ctx, id, ts, sem, r) }()
				time.Sleep(100 * time.Millisecond)
				switch mode {
				case "pause":
					edit(func(d *config.DeviceConfiguration) { d.Paused = true })
				case "remove":
					w, err := s.cfg.RemoveDevice(id)
					if err != nil {
						t.Fatal(err)
					}
					w.Wait()
				case "network":
					edit(func(d *config.DeviceConfiguration) { d.AllowedNetworks = []string{"192.0.2.0/24"} })
				case "replace", "private", "shared":
					edit(func(d *config.DeviceConfiguration) { d.Addresses = []string{"tcp://127.0.0.1:22001"} })
				}
				<-done
				want := 0
				if mode == "steady" || mode == "private" {
					want = 1
				}
				if mode == "shared" {
					// The static address was withdrawn. Require a fresh lookup before
					// letting the private source alone supply the same destination.
					current, _ := s.cfg.Device(id)
					fresh, _ := s.resolveDialTargets(ctx, time.Now(), s.cfg.RawCopy(), current, r, false, worstDialerPriority, false)
					if len(fresh) != 2 || fresh[1].addr != addr {
						t.Errorf("private candidate unavailable after static withdrawal, got %d", len(fresh))
					}
				}
				if tcp.calls != want || lower.calls != 0 || sem.Available() != 1 {
					t.Fatalf("TCP %d, lower priority %d, free slots %d", tcp.calls, lower.calls, sem.Available())
				}
			})
		})
	}
}

func TestTCPRetryCooldown(t *testing.T) {
	id := protocol.DeviceID{2}
	const addr = "tcp://a"
	for _, n := range []int{1, dialCoolDownMaxAttempts} {
		r := make(nextDialRegistry)
		start := time.Now()
		for range n {
			r.redialDevice(id, start)
		}
		expiry := start.Add(dialCoolDownInterval)
		if n == dialCoolDownMaxAttempts {
			expiry = start.Add(dialCoolDownDelay)
		}
		r.set(id, addr, expiry)
		d := r[id]
		d.tcpRetry = map[string]bool{addr: true}
		r[id] = d
		now := expiry.Add(time.Second)
		r.sleepDurationAndCleanup(now)
		if !r[id].tcpRetry[addr] {
			t.Fatal("lost pending offset")
		}
		for i := 0; i <= dialCoolDownMaxAttempts; i++ {
			r.redialDevice(id, now)
			if r.get(id, addr).IsZero() != (i < dialCoolDownMaxAttempts) {
				t.Errorf("after %d old attempts, unexpected forced retry %d", n, i+1)
			}
			r.set(id, addr, now.Add(time.Minute))
			delete(r[id].tcpRetry, addr)
		}
	}
}

// Quiesce seals the network without canceling the enclosing service.
func TestTCPRetryLateWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cert := &x509.Certificate{Raw: []byte("peer")}
		id := protocol.NewDeviceID(cert.Raw)
		s, _ := newPathTestService(t, id)
		s.connectionStatusHandler = newConnectionStatusHandler()
		s.networkCtx, s.networkCancel = context.WithCancel(t.Context())
		defer s.networkCancel()
		left, right := net.Pipe()
		defer left.Close()
		defer right.Close()
		finish := make(chan struct{})
		fast := &admissionTestDialer{dial: func(context.Context) (internalConn, error) {
			<-finish
			return newInternalConn(admissionIdentityConn{left, cert, func() {}}, connTypeTCPClient, true, 10), nil
		}}
		delayed := &admissionTestDialer{}
		targets := []dialTarget{{deviceID: id, addr: "tcp://first", dialer: fast}, {deviceID: id, addr: "tcp://later", dialer: delayed}}
		r := nextDialRegistry{id: {tcpRetry: map[string]bool{"tcp://later": true}}}
		sem := semaphore.New(1)
		done := make(chan bool, 1)
		go func() { _, won := s.dialParallel(t.Context(), id, targets, sem, r); done <- won }()
		time.Sleep(time.Second)
		if err := s.Quiesce(t.Context()); err != nil {
			t.Fatal(err)
		}
		close(finish)
		if <-done || fast.calls != 1 || delayed.calls != 0 || sem.Available() != 1 {
			t.Fatal("late winner or leaked slot")
		}
		_ = right.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := right.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("winner left open: %v", err)
		}
	})
}
