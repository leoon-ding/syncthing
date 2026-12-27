// Copyright (C) 2015 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:generate go tool counterfeiter -o mocks/service.go --fake-name Service . Service

package connections

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thejerf/suture/v4"

	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/build"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/connections/registry"
	"github.com/syncthing/syncthing/lib/discover"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/nat"
	"github.com/syncthing/syncthing/lib/osutil"
	"github.com/syncthing/syncthing/lib/protocol"
	relayprotocol "github.com/syncthing/syncthing/lib/relay/protocol"
	"github.com/syncthing/syncthing/lib/semaphore"
	"github.com/syncthing/syncthing/lib/sliceutil"
	"github.com/syncthing/syncthing/lib/stringutil"
	"github.com/syncthing/syncthing/lib/svcutil"

	// Registers NAT service providers
	_ "github.com/syncthing/syncthing/lib/pmp"
	_ "github.com/syncthing/syncthing/lib/upnp"
)

var (
	dialers   = make(map[string]dialerFactory)
	listeners = make(map[string]listenerFactory)
)

var (
	// Dialers and listeners return errUnsupported (or a wrapped variant)
	// when they are intentionally out of service due to configuration,
	// build, etc. This is not logged loudly.
	errUnsupported = errors.New("unsupported protocol")

	// These are specific explanations for errUnsupported.
	errDisabled   = fmt.Errorf("%w: disabled by configuration", errUnsupported)
	errDeprecated = fmt.Errorf("%w: deprecated", errUnsupported)

	// Various reasons to reject a connection
	errNetworkNotAllowed      = errors.New("network not allowed")
	errDeviceAlreadyConnected = errors.New("already connected to this device")
	errDeviceIgnored          = errors.New("device is ignored")
	errConnLimitReached       = errors.New("connection limit reached")
	errDevicePaused           = errors.New("device is paused")
	errHintsChanged           = errors.New("dial hints changed")

	// A connection is being closed to make space for better ones
	errReplacingConnection = errors.New("replacing connection")
)

const (
	perDeviceWarningIntv          = 15 * time.Minute
	tlsHandshakeTimeout           = 10 * time.Second
	minConnectionLoopSleep        = 5 * time.Second
	stdConnectionLoopSleep        = time.Minute
	worstDialerPriority           = math.MaxInt32
	recentlySeenCutoff            = 7 * 24 * time.Hour
	shortLivedConnectionThreshold = 5 * time.Second
	dialMaxParallel               = 64
	dialMaxParallelPerDevice      = 8
	maxNumConnections             = 128 // the maximum number of connections we maintain to any given device
)

// From go/src/crypto/tls/cipher_suites.go
var tlsCipherSuiteNames = map[uint16]string{
	// TLS 1.2
	0x0005: "TLS_RSA_WITH_RC4_128_SHA",
	0x000a: "TLS_RSA_WITH_3DES_EDE_CBC_SHA",
	0x002f: "TLS_RSA_WITH_AES_128_CBC_SHA",
	0x0035: "TLS_RSA_WITH_AES_256_CBC_SHA",
	0x003c: "TLS_RSA_WITH_AES_128_CBC_SHA256",
	0x009c: "TLS_RSA_WITH_AES_128_GCM_SHA256",
	0x009d: "TLS_RSA_WITH_AES_256_GCM_SHA384",
	0xc007: "TLS_ECDHE_ECDSA_WITH_RC4_128_SHA",
	0xc009: "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA",
	0xc00a: "TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA",
	0xc011: "TLS_ECDHE_RSA_WITH_RC4_128_SHA",
	0xc012: "TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA",
	0xc013: "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA",
	0xc014: "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA",
	0xc023: "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256",
	0xc027: "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256",
	0xc02f: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
	0xc02b: "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
	0xc030: "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
	0xc02c: "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
	0xcca8: "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305",
	0xcca9: "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305",

	// TLS 1.3
	0x1301: "TLS_AES_128_GCM_SHA256",
	0x1302: "TLS_AES_256_GCM_SHA384",
	0x1303: "TLS_CHACHA20_POLY1305_SHA256",
}

var tlsVersionNames = map[uint16]string{
	tls.VersionTLS12: "TLS1.2",
	tls.VersionTLS13: "TLS1.3",
}

// Service listens and dials all configured unconnected devices, via supported
// dialers. Successful connections are handed to the model.
// Options contains optional embedding hooks. Zero values preserve standalone
// behavior. STUNServers is read concurrently and must return an owned snapshot.
// It controls STUN only; NATEnabled continues to control router port mapping.
// PrivateRelayRegistration is one borrowed listener. The embedding owner keeps
// Scope alive while any registration consumer or BEP connection needs it.
// Ready is called only after authenticated Join succeeds. Done follows listener
// and invitation drain. Callbacks must not synchronously join this service.
type PrivateRelayRegistration struct {
	Key    string
	Scope  context.Context //nolint:containedctx // Each independently borrowed registration has its own cancellation lifetime.
	URI    *url.URL
	Permit func(context.Context) (relayprotocol.PermitToken, error)
	Ready  func()
	Done   func(error)
}

type Options struct {
	// PrivateRelays supplies demand-driven registrations, bounded to 16 listeners.
	PrivateRelays func(context.Context) (PrivateRelayRegistration, error)
	// PrivateRelayDemand retains the legacy registration in the shared pool.
	// It returns after the reference ends; the service owns retry and stop.
	PrivateRelayDemand func(context.Context)
	// PrivateAdmit pins the listener for an authenticated BEP. Activation is
	// reported after model attachment; release follows the connection's Closed.
	// Its scope must derive from the supplied context, including path admission.
	PrivateAdmit func(context.Context, protocol.DeviceID, string) (context.Context, func(), func(), error)
	// SingleWANConnection reserves the embedding run's second per-peer slot for
	// path upgrades. LAN connections and hosts without this hook keep the
	// configured multi-connection policy; no persisted configuration changes.
	// The hook is read concurrently. Existing WAN links converge on the next
	// periodic reconciliation after activation; closing links retain their
	// resources until Closed. LAN links are never pruned by this policy.
	SingleWANConnection func() bool
	// FolderAnnouncementAdmit receives the advertised pause flag. Nil retains
	// the FolderAdmit fallback for hosts without separate metadata admission.
	FolderAnnouncementAdmit func(context.Context, protocol.DeviceID, string, bool) (context.Context, func(), error)
	FolderAdmit             func(context.Context, protocol.DeviceID, string) (context.Context, func(), error)
	PrivateRelay            func(context.Context) (context.Context, *url.URL, relayprotocol.PermitToken, func(), error)
	PrivateRenew            func(context.Context, *url.URL) (relayprotocol.PermitToken, error)
	PrivateFailure          func(protocol.DeviceID, string)
	PrivateConnect          func(context.Context, protocol.DeviceID, *url.URL) (relayprotocol.PermitToken, error)
	STUNServers             func() []string
	// Lookup supplies non-persistent hints in addition to existing discovery.
	Lookup func(context.Context, protocol.DeviceID) ([]string, error)
	// LookupChanged closes on a changed candidate set. Zero device watches all
	// peers. Notifications do not reset failed-address backoff or authorize dials.
	LookupChanged  func(protocol.DeviceID) <-chan struct{}
	LookupRecovery func(protocol.DeviceID, bool)
	// BeforeDial reserves an attempt. The returned release is called after the
	// dial and identity check finish, including every failure path.
	BeforeDial func(context.Context, protocol.DeviceID, string, bool) (context.Context, func(), error)
	// AllowTCPPath checks an outbound TCP dial after TLS identity verification,
	// before it can win or exchange Hello. A nil hook preserves dial selection.
	// Calls may be concurrent and must not reserve resources. Filter known
	// transport types in BeforeDial and recheck both directions in AdmitPath.
	AllowTCPPath func(protocol.DeviceID, ConnectionPath) bool
	// Admit registers authenticated connection work before it becomes visible
	// to the model. Its context cancels the connection; release follows Closed.
	Admit func(context.Context, protocol.DeviceID, *x509.Certificate, bool) (context.Context, func(), error)
	// AdmitPath runs for all authenticated paths, including LAN, after Admit
	// and before private relay activation or model attachment. The returned
	// context must derive from the supplied scope. Cancel it to revoke this
	// connection's payload admission and close it. Release follows rejection
	// or Closed. A nil hook preserves the existing standalone behavior.
	// Return a fresh optional guard to check policy synchronously while
	// asynchronous cancellation is pending. Release follows its last refresh.
	AdmitPath func(context.Context, protocol.DeviceID, ConnectionPath) (context.Context, *protocol.PathGuard, func(), error)
}

type Service interface {
	suture.Service
	discover.AddressLister
	ListenerStatus() map[string]ListenerStatusEntry
	ConnectionStatus() map[string]ConnectionStatusEntry
	NATType() string
}

type ListenerStatusEntry struct {
	Error        *string  `json:"error"`
	LANAddresses []string `json:"lanAddresses"`
	WANAddresses []string `json:"wanAddresses"`
}

type ConnectionStatusEntry struct {
	When  time.Time `json:"when"`
	Error *string   `json:"error"`
}

type connWithHello struct {
	c          internalConn
	hello      protocol.Hello
	err        error
	remoteID   protocol.DeviceID
	remoteCert *x509.Certificate
}

type service struct {
	networkCtx    context.Context //nolint:containedctx // Run-owned cancellation fence, sealed by Quiesce before draining connections.
	networkCancel context.CancelFunc
	admissionMu   sync.Mutex
	quiescing     bool
	*suture.Supervisor
	connectionStatusHandler
	deviceConnectionTracker

	cfg                  config.Wrapper
	myID                 protocol.DeviceID
	model                Model
	tlsCfg               *tls.Config
	discoverer           discover.Finder
	conns                chan internalConn
	hellos               chan *connWithHello
	bepProtocolName      string
	tlsDefaultCommonName string
	limiter              *limiter
	natService           *nat.Service
	evLogger             events.Logger
	registry             *registry.Registry
	keyGen               *protocol.KeyGenerator
	lanChecker           *lanChecker
	options              Options

	dialNow           chan struct{}
	dialNowDevices    map[protocol.DeviceID]struct{}
	dialNowDevicesMut sync.Mutex

	privateRelay   *relayListener
	privateRelays  map[string]*relayListener
	listenersMut   sync.RWMutex
	listeners      map[string]genericListener
	listenerTokens map[string]suture.ServiceToken
}

func NewService(cfg config.Wrapper, myID protocol.DeviceID, mdl Model, tlsCfg *tls.Config, discoverer discover.Finder, bepProtocolName string, tlsDefaultCommonName string, evLogger events.Logger, registry *registry.Registry, keyGen *protocol.KeyGenerator, options ...Options) *service {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	networkCtx, networkCancel := context.WithCancel(context.Background())
	spec := svcutil.SpecWithInfoLogger()
	service := &service{
		networkCtx: networkCtx, networkCancel: networkCancel,
		Supervisor:              suture.New("connections.Service", spec),
		connectionStatusHandler: newConnectionStatusHandler(),

		cfg:                  cfg,
		myID:                 myID,
		model:                mdl,
		tlsCfg:               tlsCfg,
		discoverer:           discoverer,
		conns:                make(chan internalConn),
		hellos:               make(chan *connWithHello),
		bepProtocolName:      bepProtocolName,
		tlsDefaultCommonName: tlsDefaultCommonName,
		limiter:              newLimiter(myID, cfg),
		natService:           nat.NewService(myID, cfg),
		evLogger:             evLogger,
		registry:             registry,
		keyGen:               keyGen,
		lanChecker:           &lanChecker{cfg: cfg, stunServers: opts.STUNServers, privateConnect: opts.PrivateConnect},
		options:              opts,

		dialNow:        make(chan struct{}, 1),
		dialNowDevices: make(map[protocol.DeviceID]struct{}),

		listeners:      make(map[string]genericListener),
		listenerTokens: make(map[string]suture.ServiceToken),
	}
	cfg.Subscribe(service)

	raw := cfg.RawCopy()
	// Actually starts the listeners and NAT service
	// Need to start this before service.connect so that any dials that
	// try punch through already have a listener to cling on.
	service.CommitConfiguration(raw, raw)

	// There are several moving parts here; one routine per listening address
	// (handled in configuration changing) to handle incoming connections,
	// one routine to periodically attempt outgoing connections, one routine to
	// the common handling regardless of whether the connection was
	// incoming or outgoing.

	service.Add(svcutil.AsService(service.connect, fmt.Sprintf("%s/connect", service)))
	service.Add(svcutil.AsService(service.handleConns, fmt.Sprintf("%s/handleConns", service)))
	service.Add(svcutil.AsService(service.handleHellos, fmt.Sprintf("%s/handleHellos", service)))
	service.Add(service.natService)
	if opts.SingleWANConnection != nil {
		service.Add(svcutil.AsService(service.serveWANLimit, "native WAN connection limit"))
	}
	if opts.PrivateRelays != nil {
		service.Add(svcutil.AsService(service.servePrivateRelayPool, "private native relay pool"))
	}
	if opts.PrivateRelayDemand != nil || opts.PrivateRelay != nil && opts.PrivateRenew != nil {
		service.Add(svcutil.AsService(service.servePrivateRelay, "private native relay"))
	}

	svcutil.OnSupervisorDone(service.Supervisor, func() {
		service.cfg.Unsubscribe(service.limiter)
		service.cfg.Unsubscribe(service)
	})

	return service
}

func (s *service) handleConns(ctx context.Context) error {
	for {
		var c internalConn
		select {
		case <-ctx.Done():
			return ctx.Err()
		case c = <-s.conns:
		}

		cs := c.ConnectionState()

		// We should have negotiated the next level protocol "bep/1.0" as part
		// of the TLS handshake. Unfortunately this can't be a hard error,
		// because there are implementations out there that don't support
		// protocol negotiation (iOS for one...).
		if cs.NegotiatedProtocol != s.bepProtocolName {
			slog.WarnContext(ctx, "Peer at did not negotiate bep/1.0", slogutil.Address(c.RemoteAddr()))
		}

		// We should have received exactly one certificate from the other
		// side. If we didn't, they don't have a device ID and we drop the
		// connection.
		certs := cs.PeerCertificates
		if cl := len(certs); cl != 1 {
			slog.WarnContext(ctx, "Got peer certificate list of incorrect length", slog.Int("length", cl), slogutil.Address(c.RemoteAddr()))
			c.Close()
			continue
		}
		remoteCert := certs[0]
		remoteID := protocol.NewDeviceID(remoteCert.Raw)

		// The device ID should not be that of ourselves. It can happen
		// though, especially in the presence of NAT hairpinning, multiple
		// clients between the same NAT gateway, and global discovery.
		if remoteID == s.myID {
			slog.DebugContext(ctx, "Connected to myself", "id", remoteID, "addr", c)
			c.Close()
			continue
		}

		if err := s.connectionCheckEarly(remoteID, c); err != nil {
			slog.DebugContext(ctx, "Connection rejected", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()), slog.String("type", c.Type()), slogutil.Error(err))
			c.Close()
			continue
		}

		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		go func() {
			// Exchange Hello messages with the peer.
			outgoing := s.helloForDevice(remoteID)
			incoming, err := protocol.ExchangeHello(c, outgoing)
			// The timestamps are used to create the connection ID.
			c.connectionID = newConnectionID(outgoing.Timestamp, incoming.Timestamp)

			select {
			case s.hellos <- &connWithHello{c, incoming, err, remoteID, remoteCert}:
			case <-ctx.Done():
			}
		}()
	}
}

func (owner trackedConnection) closeOnAdmissionCancellation(ctx, path context.Context, c internalConn) func() {
	interrupt := func() {
		if owner.pathDone != nil || c.privateRelay != "" {
			// Interrupt blocked I/O so a revoked path cannot hold its upgrade slot.
			_ = c.SetDeadline(time.Now())
		}
		owner.Close(context.Canceled)
	}
	if owner.pathDone != nil && owner.pathDone != owner.admissionDone {
		// A private relay must not replace the original path lifetime.
		once := sync.OnceFunc(interrupt)
		stopPath := context.AfterFunc(path, once)
		stopRelay := context.AfterFunc(ctx, once)
		return func() { stopPath(); stopRelay() }
	}
	stop := context.AfterFunc(ctx, interrupt)
	return func() { stop() }
}

func (s *service) helloForDevice(remoteID protocol.DeviceID) protocol.Hello {
	hello := protocol.Hello{
		ClientName:    "syncthing",
		ClientVersion: build.Version,
		Timestamp:     time.Now().UnixNano(),
	}
	if cfg, ok := s.cfg.Device(remoteID); ok {
		// Hello negotiates the total, including LAN connections. The WAN-only
		// limit is enforced locally and must not reduce the peer's total target.
		hello.NumConnections = cfg.NumConnections()
		// Set our name (from the config of our device ID) only if we
		// already know about the other side device ID.
		if myCfg, ok := s.cfg.Device(s.myID); ok {
			hello.DeviceName = myCfg.Name
		}
	}
	return hello
}

func (s *service) connectionCheckEarly(remoteID protocol.DeviceID, c internalConn) error {
	if s.cfg.IgnoredDevice(remoteID) {
		return errDeviceIgnored
	}

	if max := s.cfg.Options().ConnectionLimitMax; max > 0 && s.numConnectedDevices() >= max {
		// We're not allowed to accept any more connections.
		return errConnLimitReached
	}

	cfg, ok := s.cfg.Device(remoteID)
	if !ok {
		// We do go ahead exchanging hello messages to get information about the device.
		return nil
	}

	if cfg.Paused {
		return errDevicePaused
	}

	if len(cfg.AllowedNetworks) > 0 && !IsAllowedNetwork(c.RemoteAddr().String(), cfg.AllowedNetworks) {
		// The connection is not from an allowed network.
		return errNetworkNotAllowed
	}

	singleWAN := s.singleWANConnection()
	if s.options.AdmitPath != nil {
		threshold := s.cfg.Options().ConnectionPriorityUpgradeThreshold
		s.connectionsMut.Lock()
		defer s.connectionsMut.Unlock()
		if !s.acceptsLocked(cfg.DeviceID, c, cfg.NumConnections(), threshold, singleWAN) {
			return errDeviceAlreadyConnected
		}
		return nil
	}

	// Preserve standalone upgrade selection when no path hook is installed.
	currentConns, worstPrio, wanCount, wanWorst := s.admissionConnections(cfg.DeviceID, singleWAN)
	desiredConns := s.negotiatedConnectionsToDevice(cfg.DeviceID)
	if !c.IsLocal() && singleWAN {
		// LAN links do not consume the WAN slot. Keep the independent total
		// connection/priority check below so the embedding policy cannot relax it.
		if wanCount > 0 && c.priority+s.cfg.Options().ConnectionPriorityUpgradeThreshold >= wanWorst {
			return errDeviceAlreadyConnected
		}
	}
	ourUpgradeThreshold := c.priority + s.cfg.Options().ConnectionPriorityUpgradeThreshold
	if currentConns >= desiredConns && ourUpgradeThreshold >= worstPrio {
		l.Debugf("Not accepting connection to %s at %s: already have %d connections, desire %d", remoteID, c, currentConns, desiredConns)
		return errDeviceAlreadyConnected
	}

	return nil
}

func (s *service) handleHellos(ctx context.Context) error {
	for {
		var c internalConn
		var hello protocol.Hello
		var err error
		var remoteID protocol.DeviceID
		var remoteCert *x509.Certificate

		select {
		case <-ctx.Done():
			return ctx.Err()
		case withHello := <-s.hellos:
			c = withHello.c
			hello = withHello.hello
			err = withHello.err
			remoteID = withHello.remoteID
			remoteCert = withHello.remoteCert
		}

		if err != nil {
			if protocol.IsVersionMismatch(err) {
				slog.WarnContext(ctx, "Remote device is too old", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()), slogutil.Error(err))
			} else {
				// It's something else - connection reset or whatever
				slog.WarnContext(ctx, "Failed to exchange Hello messages", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()), slogutil.Error(err))
				if c.privateRelay != "" && s.options.PrivateFailure != nil && ctx.Err() == nil {
					s.options.PrivateFailure(remoteID, c.privateRelay)
				}
			}
			c.Close()
			continue
		}
		_ = c.SetDeadline(time.Time{})

		// The Model will return an error for devices that we don't want to
		// have a connection with for whatever reason, for example unknown devices.
		if err := s.model.OnHello(remoteID, c.RemoteAddr(), hello); err != nil {
			slog.WarnContext(ctx, "Connection rejected", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()), slog.Any("type", c.Type()), slogutil.Error(err))
			c.Close()
			continue
		}

		deviceCfg, ok := s.cfg.Device(remoteID)
		if !ok {
			slog.WarnContext(ctx, "Device removed from config during connection attempt", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()))
			c.Close()
			continue
		}

		// Verify the name on the certificate. By default we set it to
		// "syncthing" when generating, but the user may have replaced
		// the certificate and used another name.
		certName := deviceCfg.CertName
		if certName == "" {
			certName = s.tlsDefaultCommonName
		}
		if remoteCert.Subject.CommonName == certName {
			// All good. We do this check because our old style certificates
			// have "syncthing" in the CommonName field and no SANs, which
			// is not accepted by VerifyHostname() any more as of Go 1.15.
		} else if err := remoteCert.VerifyHostname(certName); err != nil {
			// Incorrect certificate name is something the user most
			// likely wants to know about, since it's an advanced
			// config. Warn instead of Info.
			slog.ErrorContext(ctx, "Bad certificate from remote", remoteID.LogAttr(), slogutil.Address(c.RemoteAddr()), slogutil.Error(err))
			c.Close()
			continue
		}

		// Hellos complete concurrently. Recheck at the serialized attachment
		// boundary so simultaneous equal-priority dials cannot occupy the spare
		// upgrade slot after both passed the pre-Hello check.
		if !c.IsLocal() && s.singleWANConnection() {
			if err := s.connectionCheckEarly(remoteID, c); err != nil {
				c.Close()
				continue
			}
		}
		admissionCtx := ctx
		release := func() {}
		addRelease := func(done func()) {
			if done != nil {
				prior := release
				release = func() { done(); prior() }
			}
		}
		if s.options.Admit != nil {
			scope, done, err := s.options.Admit(ctx, remoteID, remoteCert, c.IsLocal())
			addRelease(done)
			if err != nil || scope == nil {
				c.Close()
				release()
				continue
			}
			admissionCtx = scope
		}
		var guard *protocol.PathGuard
		if s.options.AdmitPath != nil {
			scope, check, done, err := s.options.AdmitPath(admissionCtx, remoteID, c.path())
			guard = check
			addRelease(done)
			if err != nil || scope == nil || scope.Err() != nil {
				c.Close()
				release()
				continue
			}
			admissionCtx = scope
		}
		pathCtx := admissionCtx
		activated := func() {}
		if c.privateRelay != "" && s.options.PrivateAdmit != nil {
			scope, ready, done, err := s.options.PrivateAdmit(admissionCtx, remoteID, c.privateRelay)
			addRelease(done)
			if err != nil || scope == nil {
				c.Close()
				release()
				continue
			}
			admissionCtx = scope
			if ready != nil {
				activated = ready
			}
		}
		tracked := trackedConnection{admissionDone: admissionCtx.Done(), guard: guard}
		if s.options.AdmitPath != nil {
			tracked.pathDone = pathCtx.Done()
		}
		if tracked.revoked() {
			c.Close()
			release()
			continue
		}
		// Wrap the connection in rate limiters. The limiter itself will
		// keep up with config changes to the rate and whether or not LAN
		// connections are limited.
		rd, wr := s.limiter.getLimiters(remoteID, c, c.IsLocal())

		var folderAdmit func(context.Context, string) (context.Context, func(), error)
		if s.options.FolderAdmit != nil {
			folderAdmit = func(ctx context.Context, folder string) (context.Context, func(), error) {
				return s.options.FolderAdmit(ctx, remoteID, folder)
			}
		}
		var announce func(context.Context, string, bool) (context.Context, func(), error)
		if s.options.FolderAnnouncementAdmit != nil {
			announce = func(ctx context.Context, folder string, paused bool) (context.Context, func(), error) {
				return s.options.FolderAnnouncementAdmit(ctx, remoteID, folder, paused)
			}
		}
		admission := protocol.ConnectionAdmission{Announcement: announce, Folder: folderAdmit}
		if s.options.AdmitPath != nil {
			admission.Guard = guard
			admission.Revoked = tracked.pathDone
			if tracked.pathDone != tracked.admissionDone {
				admission.RelayRevoked = tracked.admissionDone
			}
		}
		protoConn := protocol.NewConnectionWithAdmission(remoteID, rd, wr, c, s.model, c, deviceCfg.Compression.ToProtocol(), s.keyGen, admission)
		tracked.Connection = protoConn
		threshold := s.cfg.Options().ConnectionPriorityUpgradeThreshold
		if !s.attach(tracked, hello, threshold) {
			c.Close()
			release()
			continue
		}
		stopAdmission := tracked.closeOnAdmissionCancellation(admissionCtx, pathCtx, c)
		go func() {
			<-protoConn.Closed()
			stopAdmission()
			guard.Stop()
			release()
			s.accountRemovedConnection(protoConn)
			s.dialNowDevicesMut.Lock()
			s.dialNowDevices[remoteID] = struct{}{}
			s.scheduleDialNow()
			s.dialNowDevicesMut.Unlock()
		}()

		slog.InfoContext(ctx, "Established secure connection", remoteID.LogAttr(), slog.Any("connection", c))

		s.model.AddConnection(protoConn, hello)
		if guard != nil && (tracked.revoked() || !guard.Recheck() || tracked.revoked()) {
			protoConn.Close(context.Canceled)
			continue
		}
		activated()
		continue
	}
}

func (s *service) lookupChanged(id protocol.DeviceID) <-chan struct{} {
	if s.options.LookupChanged == nil {
		return nil
	}
	return s.options.LookupChanged(id)
}

// Cancel only this peer's obsolete attempts and join the watcher on all exits.
func cancelOnHintsChanged(ctx context.Context, changed <-chan struct{}) (context.Context, func()) {
	if changed == nil {
		return ctx, func() {}
	}
	child, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-changed:
			cancel(errHintsChanged)
		case <-child.Done():
		case <-stop:
		}
	}()
	return child, func() { close(stop); <-done; cancel(nil) }
}

func (s *service) connect(ctx context.Context) error {
	// Map of when to earliest dial each given device + address again
	nextDialAt := make(nextDialRegistry)

	// Used as delay for the first few connection attempts (adjusted up to
	// minConnectionLoopSleep), increased exponentially until it reaches
	// stdConnectionLoopSleep, at which time the normal sleep mechanism
	// kicks in.
	initialRampup := time.Second

	for {
		cfg := s.cfg.RawCopy()
		bestDialerPriority := s.bestDialerPriority(cfg)
		isInitialRampup := initialRampup < stdConnectionLoopSleep

		slog.DebugContext(ctx, "Connection loop")
		if isInitialRampup {
			slog.DebugContext(ctx, "Connection loop in initial rampup")
		}

		// Used for consistency throughout this loop run, as time passes
		// while we try connections etc.
		now := time.Now()

		// Attempt to dial all devices that are unconnected or can be connection-upgraded
		changed := s.lookupChanged(protocol.DeviceID{})
		lookupPending := s.dialDevices(ctx, now, cfg, bestDialerPriority, nextDialAt, isInitialRampup)

		var sleep time.Duration
		if isInitialRampup {
			// We are in the initial rampup time, so we slowly, statically
			// increase the sleep time.
			sleep = initialRampup
			initialRampup *= 2
		} else {
			// The sleep time is until the next dial scheduled in nextDialAt,
			// clamped by stdConnectionLoopSleep as we don't want to sleep too
			// long (config changes might happen).
			sleep = nextDialAt.sleepDurationAndCleanup(time.Now())
		}
		// Private hints can arrive after the configuration's resume notification.
		// An empty/failed lookup has no address deadline to wake this loop. Retry
		// discovery at the existing minimum cadence without accelerating failed
		// address dials or bypassing their admission/backoff.
		if lookupPending && sleep > minConnectionLoopSleep {
			sleep = minConnectionLoopSleep
		}

		// ... while making sure not to loop too quickly either.
		if sleep < minConnectionLoopSleep {
			sleep = minConnectionLoopSleep
		}

		l.Debugln("Next connection loop in", sleep)

		timeout := time.NewTimer(sleep)
		select {
		case <-changed:
			timeout.Stop()
		case <-s.dialNow:
			// Remove affected devices from nextDialAt to dial immediately,
			// regardless of when we last dialed it (there's cool down in the
			// registry for too many repeat dials).
			s.dialNowDevicesMut.Lock()
			for device := range s.dialNowDevices {
				nextDialAt.redialDevice(device, time.Now())
			}
			s.dialNowDevices = make(map[protocol.DeviceID]struct{})
			s.dialNowDevicesMut.Unlock()
			timeout.Stop()
		case <-timeout.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *service) bestDialerPriority(cfg config.Configuration) int {
	bestDialerPriority := worstDialerPriority
	for _, df := range dialers {
		if df.Valid(cfg) != nil {
			continue
		}
		prio := df.New(cfg.Options, s.tlsCfg, s.registry, s.lanChecker).Priority("127.0.0.1")
		if prio < bestDialerPriority {
			bestDialerPriority = prio
		}
	}
	return bestDialerPriority
}

func (s *service) networkStopped() bool {
	return s.networkCtx != nil && s.networkCtx.Err() != nil
}

func (s *service) dialDevices(ctx context.Context, now time.Time, cfg config.Configuration, bestDialerPriority int, nextDialAt nextDialRegistry, initial bool) (lookupPending bool) {
	// Figure out current connection limits up front to see if there's any
	// point in resolving devices and such at all.
	allowAdditional := 0 // no limit
	connectionLimit := cfg.Options.LowestConnectionLimit()
	if connectionLimit > 0 {
		current := s.numConnectedDevices()
		allowAdditional = connectionLimit - current
		if allowAdditional <= 0 {
			l.Debugf("Skipping dial because we've reached the connection limit, current %d >= limit %d", current, connectionLimit)
			return
		}
	}

	// Get device statistics for the last seen time of each device. This
	// isn't critical, so ignore the potential error.
	stats, _ := s.model.DeviceStatistics()

	queue := make(dialQueue, 0, len(cfg.Devices))
	changedPeers := make(map[protocol.DeviceID]<-chan struct{})
	for _, deviceCfg := range cfg.Devices {
		// Don't attempt to connect to ourselves...
		if deviceCfg.DeviceID == s.myID {
			continue
		}

		// Don't attempt to connect to paused devices...
		if deviceCfg.Paused {
			continue
		}

		// See if we are already connected and, if so, what our cutoff is
		// for dialer priority.
		priorityCutoff := worstDialerPriority
		singleWAN := s.singleWANConnection()
		if s.options.LookupRecovery != nil {
			current, _, _, _ := s.admissionConnections(deviceCfg.DeviceID, singleWAN)
			s.options.LookupRecovery(deviceCfg.DeviceID, current == 0)
		}

		if currentConns, worst, _, _ := s.admissionConnections(deviceCfg.DeviceID, singleWAN); currentConns > 0 {
			// Set the priority cutoff to the current connection's priority,
			// so that we don't attempt any dialers with worse priority.
			priorityCutoff = worst

			// Reduce the priority cutoff by the upgrade threshold, so that
			// we don't attempt dialers that aren't considered a worthy upgrade.
			priorityCutoff -= cfg.Options.ConnectionPriorityUpgradeThreshold

			if bestDialerPriority >= priorityCutoff && currentConns >= s.desiredConnectionsToDevice(deviceCfg.DeviceID, singleWAN) {
				// Our best dialer is not any better than what we already
				// have, and we already have the desired number of
				// connections to this device,so nothing to do here.
				l.Debugf("Skipping dial to %s because we already have %d connections and our best dialer is not better than %d", deviceCfg.DeviceID.Short(), currentConns, priorityCutoff)
				continue
			}
		}

		changedPeers[deviceCfg.DeviceID] = s.lookupChanged(deviceCfg.DeviceID)
		dialTargets, pending := s.resolveDialTargets(ctx, now, cfg, deviceCfg, nextDialAt, initial, priorityCutoff, singleWAN)
		lookupPending = lookupPending || pending
		if len(dialTargets) > 0 || s.options.LookupChanged != nil {
			queue = append(queue, dialQueueEntry{
				id:         deviceCfg.DeviceID,
				lastSeen:   stats[deviceCfg.DeviceID].LastSeen,
				shortLived: stats[deviceCfg.DeviceID].LastConnectionDurationS < shortLivedConnectionThreshold.Seconds(),
				targets:    dialTargets,
			})
		}
	}

	// Sort the queue in an order we think will be useful (most recent
	// first, deprioritising unstable devices, randomizing those we haven't
	// seen in a long while). If we don't do connection limiting the sorting
	// doesn't have much effect, but it may result in getting up and running
	// quicker if only a subset of configured devices are actually reachable
	// (by prioritizing those that were reachable recently).
	queue.Sort()

	// Perform dials according to the queue, stopping when we've reached the
	// allowed additional number of connections (if limited).
	numConns := 0
	var numConnsMut sync.Mutex
	dialSemaphore := semaphore.New(dialMaxParallel)
	// Idle workers keep listening while another peer is still dialing. Once
	// the batch has no active attempts, the outer loop owns the next wakeup.
	idle := make(chan struct{})
	active := len(queue)
	var activeMu sync.Mutex
	sealed := false
	activity := func(delta int) bool {
		activeMu.Lock()
		defer activeMu.Unlock()
		if delta > 0 && sealed {
			return false
		}
		active += delta
		if active == 0 && !sealed {
			sealed = true
			close(idle)
		}
		return true
	}
	var networkDone <-chan struct{}
	if s.networkCtx != nil {
		networkDone = s.networkCtx.Done()
	}
	dialWG := new(sync.WaitGroup)
	dialCtx, dialCancel := context.WithCancel(ctx)
	// Each queued device owns its registry during the batch. Merge only after
	// all workers finish; candidate updates cannot race the scheduler's map.
	registries := make([]nextDialRegistry, len(queue))
	for i, entry := range queue {
		registries[i] = make(nextDialRegistry)
		if prior, ok := nextDialAt[entry.id]; ok {
			registries[i][entry.id] = prior
		}
	}
	defer func() {
		dialWG.Wait()
		for i, entry := range queue {
			if prior, ok := registries[i][entry.id]; ok {
				nextDialAt[entry.id] = prior
			}
		}
		dialCancel()
	}()
	for i := range queue {
		select {
		case <-dialCtx.Done():
			return
		default:
		}
		dialWG.Add(1)
		go func(entry dialQueueEntry, registry nextDialRegistry) {
			defer dialWG.Done()
			conn, ok := s.dialWithHintUpdates(dialCtx, entry, changedPeers[entry.id], registry, dialSemaphore, idle, activity)
			if !ok {
				return
			}
			delivered := false
			numConnsMut.Lock()
			if dialCtx.Err() == nil && !s.networkStopped() && (allowAdditional == 0 || numConns < allowAdditional) {
				select {
				case s.conns <- conn:
					delivered = true
					numConns++
					if allowAdditional > 0 && numConns >= allowAdditional {
						dialCancel()
					}
				case <-dialCtx.Done():
				case <-networkDone:
				}
			}
			numConnsMut.Unlock()
			if !delivered {
				conn.Close()
			}
		}(queue[i], registries[i])
	}
	return lookupPending
}

// A peer whose hints changed rechecks them independently of other peers in
// this batch. Existing address deadlines and connection admission still apply.
func (s *service) dialWithHintUpdates(ctx context.Context, entry dialQueueEntry, changed <-chan struct{}, registry nextDialRegistry, sema *semaphore.Semaphore, idle <-chan struct{}, activity func(int) bool) (internalConn, bool) {
	active := true
	defer func() {
		if active {
			activity(-1)
		}
	}()
	for ctx.Err() == nil {
		attemptCtx, stop := cancelOnHintsChanged(ctx, changed)
		conn, ok := s.dialParallel(attemptCtx, entry.id, entry.targets, sema, registry)
		stop()
		active = false
		activity(-1)
		if ok {
			return conn, true
		}
		select {
		case <-changed:
		default:
			select {
			case <-changed:
			case <-idle:
				return internalConn{}, false
			case <-ctx.Done():
				return internalConn{}, false
			}
		}
		if ctx.Err() != nil {
			break
		}
		if !activity(1) {
			return internalConn{}, false
		}
		active = true
		changed = s.lookupChanged(entry.id)
		cfg := s.cfg.RawCopy()
		found := false
		for _, device := range cfg.Devices {
			if device.DeviceID != entry.id {
				continue
			}
			if device.Paused {
				return internalConn{}, false
			}
			found = true
			priority := worstDialerPriority
			if current, worst, _, _ := s.admissionConnections(entry.id, s.singleWANConnection()); current > 0 {
				priority = worst - cfg.Options.ConnectionPriorityUpgradeThreshold
			}
			entry.targets, _ = s.resolveDialTargets(ctx, time.Now(), cfg, device, registry, false, priority, s.singleWANConnection())
			break
		}
		if !found {
			break
		}
	}
	return internalConn{}, false
}

func (s *service) resolveDialTargets(ctx context.Context, now time.Time, cfg config.Configuration, deviceCfg config.DeviceConfiguration, nextDialAt nextDialRegistry, initial bool, priorityCutoff int, singleWAN bool) ([]dialTarget, bool) {
	deviceID := deviceCfg.DeviceID

	addrs, lookupPending := s.resolveDeviceAddrs(ctx, deviceCfg)
	l.Debugln("Resolved device", deviceID.Short(), "addresses:", addrs)

	dialTargets := make([]dialTarget, 0, len(addrs))
	for _, addr := range addrs {
		// Use both device and address, as you might have two devices connected
		// to the same relay
		prior := nextDialAt.get(deviceID, addr)
		if !initial && prior.After(now) {
			l.Debugf("Not dialing %s via %v as it's not time yet", deviceID.Short(), addr)
			continue
		}

		// If we fail at any step before actually getting the dialer
		// retry in a minute
		nextDialAt.set(deviceID, addr, now.Add(time.Minute))

		uri, err := url.Parse(addr)
		if err != nil {
			s.setConnectionStatus(addr, err)
			slog.WarnContext(ctx, "Failed to parse dialer address", slogutil.Address(addr), slogutil.Error(err))
			continue
		}

		if len(deviceCfg.AllowedNetworks) > 0 {
			if !IsAllowedNetwork(uri.Host, deviceCfg.AllowedNetworks) {
				s.setConnectionStatus(addr, errors.New("network disallowed"))
				l.Debugln("Network for", uri, "is disallowed")
				continue
			}
		}

		dialerFactory, err := getDialerFactory(cfg, uri)
		if err != nil {
			s.setConnectionStatus(addr, err)
		}
		if errors.Is(err, errUnsupported) {
			l.Debugf("Dialer for %v: %v", uri, err)
			continue
		} else if err != nil {
			slog.WarnContext(ctx, "Failed to get dialer", slogutil.URI(uri), slogutil.Error(err))
			continue
		}

		dialer := dialerFactory.New(s.cfg.Options(), s.tlsCfg, s.registry, s.lanChecker)
		priority := dialer.Priority(uri.Host)
		currentConns, _, _, _ := s.admissionConnections(deviceCfg.DeviceID, singleWAN)
		if priority > priorityCutoff {
			l.Debugf("Not dialing %s at %s using %s as priority is worse than current connection (%d > %d)", deviceID.Short(), addr, dialerFactory, priority, priorityCutoff)
			continue
		}
		if currentConns > 0 && !dialer.AllowsMultiConns() {
			l.Debugf("Not dialing %s at %s using %s as it does not allow multiple connections and we already have a connection", deviceID.Short(), addr, dialerFactory)
			continue
		}
		if currentConns >= s.desiredConnectionsToDevice(deviceCfg.DeviceID, singleWAN) && priority == priorityCutoff {
			l.Debugf("Not dialing %s at %s using %s as priority is equal and we already have %d/%d connections", deviceID.Short(), addr, dialerFactory, currentConns, deviceCfg.NumConnections())
			continue
		}

		delay := dialer.RedialFrequency()
		if uri.Scheme == "private-relay" && s.options.PrivateRelays != nil {
			delay = min(delay, 15*time.Second)
		}
		nextDialAt.set(deviceID, addr, now.Add(delay))

		dialTargets = append(dialTargets, dialTarget{
			configured: len(nextDialAt[deviceID].tcpRetry) > 0 && configuredAddress(deviceCfg, addr),
			priorDial:  prior,
			addr:       addr,
			dialer:     dialer,
			priority:   priority,
			deviceID:   deviceID,
			uri:        uri,
		})
	}

	return dialTargets, lookupPending
}

func configuredAddress(dev config.DeviceConfiguration, addr string) bool {
	return slices.ContainsFunc(dev.Addresses, func(a string) bool { return strings.TrimSpace(a) == addr })
}

// Only a configured address must remain in the static list. Discovery
// and private hints supply their own candidates.
func (t dialTarget) stillAllowed(dev config.DeviceConfiguration) bool {
	if t.configured && !configuredAddress(dev, t.addr) {
		return false
	}
	return len(dev.AllowedNetworks) == 0 || t.uri != nil && IsAllowedNetwork(t.uri.Host, dev.AllowedNetworks)
}

func (s *service) resolveDeviceAddrs(ctx context.Context, cfg config.DeviceConfiguration) ([]string, bool) {
	var addrs []string
	for _, addr := range cfg.Addresses {
		if addr == "dynamic" {
			if s.discoverer != nil {
				if t, err := s.discoverer.Lookup(ctx, cfg.DeviceID); err == nil {
					addrs = append(addrs, t...)
				}
			}
		} else {
			addrs = append(addrs, addr)
		}
	}
	lookupPending := false
	if s.options.Lookup != nil {
		started := time.Now()
		hints, err := s.options.Lookup(ctx, cfg.DeviceID)
		lookupPending = err != nil || len(hints) == 0
		if err == nil {
			addrs = append(addrs, hints...)
		}
		// Never log hint contents or raw embedding errors (permits/URLs).
		slog.InfoContext(ctx, "Private address lookup", slog.String("device", cfg.DeviceID.Short().String()),
			slog.Bool("pending", lookupPending), slog.Int("candidates", len(hints)), slog.Duration("elapsed", time.Since(started)))
	}
	return stringutil.UniqueTrimmedStrings(addrs), lookupPending
}

type lanChecker struct {
	cfg            config.Wrapper
	stunServers    func() []string
	privateConnect func(context.Context, protocol.DeviceID, *url.URL) (relayprotocol.PermitToken, error)
}

func (s *lanChecker) isLANHost(host string) bool {
	// Probably we are called with an ip:port combo which we can resolve as
	// a TCP address.
	if addr, err := net.ResolveTCPAddr("tcp", host); err == nil {
		return s.isLAN(addr)
	}
	// ... but this function looks general enough that someone might try
	// with just an IP as well in the future so lets allow that.
	if addr, err := net.ResolveIPAddr("ip", host); err == nil {
		return s.isLAN(addr)
	}
	return false
}

func (s *lanChecker) isLAN(addr net.Addr) bool {
	var ip net.IP

	switch addr := addr.(type) {
	case *net.IPAddr:
		ip = addr.IP
	case *net.TCPAddr:
		ip = addr.IP
	case *net.UDPAddr:
		ip = addr.IP
	default:
		// From the standard library, just Unix sockets.
		// If you invent your own, handle it.
		return false
	}

	if ip.IsLoopback() {
		return true
	}

	if ip.IsLinkLocalUnicast() {
		return true
	}

	for _, lan := range s.cfg.Options().AlwaysLocalNets {
		_, ipnet, err := net.ParseCIDR(lan)
		if err != nil {
			l.Debugln("Network", lan, "is malformed:", err)
			continue
		}
		if ipnet.Contains(ip) {
			return true
		}
	}

	lans, err := osutil.GetInterfaceAddrs(false)
	if err != nil {
		l.Debugln("Failed to retrieve interface IPs:", err)
		priv := ip.IsPrivate()
		l.Debugf("Assuming isLAN=%v for IP %v", priv, ip)
		return priv
	}

	for _, lan := range lans {
		if lan.Contains(ip) {
			return true
		}
	}

	return false
}

func (s *service) createListener(factory listenerFactory, uri *url.URL) bool {
	// must be called with listenerMut held

	slog.Debug("Starting listener", "uri", uri)

	listener := factory.New(uri, s.cfg, s.tlsCfg, s.conns, s.natService, s.registry, s.lanChecker)
	listener.OnAddressesChanged(s.logListenAddressesChangedEvent)

	// Retrying a listener many times in rapid succession is unlikely to help,
	// thus back off quickly. A listener may soon be functional again, e.g. due
	// to a network interface coming back online - retry every minute.
	spec := svcutil.SpecWithInfoLogger()
	spec.FailureThreshold = 2
	spec.FailureBackoff = time.Minute
	sup := suture.New(fmt.Sprintf("listenerSupervisor@%v", listener), spec)
	sup.Add(listener)

	s.listeners[uri.String()] = listener
	s.listenerTokens[uri.String()] = s.Add(sup)
	return true
}

func (s *service) logListenAddressesChangedEvent(l ListenerAddresses) {
	s.evLogger.Log(events.ListenAddressesChanged, map[string]interface{}{
		"address": l.URI,
		"lan":     l.LANAddresses,
		"wan":     l.WANAddresses,
	})
}

func (s *service) CommitConfiguration(from, to config.Configuration) bool {
	newDevices := make(map[protocol.DeviceID]bool, len(to.Devices))
	for _, dev := range to.Devices {
		newDevices[dev.DeviceID] = true
		registerDeviceMetrics(dev.DeviceID.String())
	}

	for _, dev := range from.Devices {
		if !newDevices[dev.DeviceID] {
			metricDeviceActiveConnections.DeleteLabelValues(dev.DeviceID.String())
		}
	}

	s.checkAndSignalConnectLoopOnUpdatedDevices(from, to)

	s.listenersMut.Lock()
	seen := make(map[string]struct{})
	for _, addr := range to.Options.ListenAddresses() {
		if addr == "" {
			// We can get an empty address if there is an empty listener
			// element in the config, indicating no listeners should be
			// used. This is not an error.
			continue
		}

		uri, err := url.Parse(addr)
		if err != nil {
			slog.Error("Skipping malformed listener URL", slogutil.URI(addr), slogutil.Error(err))
			continue
		}

		// Make sure we always have the canonical representation of the URL.
		// This is for consistency as we use it as a map key, but also to
		// avoid misunderstandings. We do not just use the canonicalized
		// version, because an URL that looks very similar to a human might
		// mean something entirely different to the computer (e.g.,
		// tcp:/127.0.0.1:22000 in fact being equivalent to tcp://:22000).
		if canonical := uri.String(); canonical != addr {
			slog.Error("Skipping malformed listener URL (not canonical)", slogutil.URI(addr))
			continue
		}

		if _, ok := s.listeners[addr]; ok {
			seen[addr] = struct{}{}
			continue
		}

		factory, err := getListenerFactory(to, uri)
		if errors.Is(err, errUnsupported) {
			l.Debugf("Listener for %v: %v", uri, err)
			continue
		} else if err != nil {
			slog.Warn("Failed to get listener", slogutil.URI(uri), slogutil.Error(err))
			continue
		}

		s.createListener(factory, uri)
		seen[addr] = struct{}{}
	}

	for addr, listener := range s.listeners {
		if _, ok := seen[addr]; !ok || listener.Factory().Valid(to) != nil {
			l.Debugln("Stopping listener", addr)
			s.Remove(s.listenerTokens[addr])
			delete(s.listenerTokens, addr)
			delete(s.listeners, addr)
		}
	}
	s.listenersMut.Unlock()

	return true
}

func (s *service) checkAndSignalConnectLoopOnUpdatedDevices(from, to config.Configuration) {
	oldDevices := from.DeviceMap()
	dial := false
	s.dialNowDevicesMut.Lock()
	for _, dev := range to.Devices {
		if dev.Paused {
			continue
		}
		if oldDev, ok := oldDevices[dev.DeviceID]; !ok || oldDev.Paused {
			s.dialNowDevices[dev.DeviceID] = struct{}{}
			dial = true
		} else if !slices.Equal(oldDev.Addresses, dev.Addresses) {
			dial = true
		}
	}
	if dial {
		s.scheduleDialNow()
	}
	s.dialNowDevicesMut.Unlock()
}

func (s *service) scheduleDialNow() {
	select {
	case s.dialNow <- struct{}{}:
	default:
		// channel is blocked - a config update is already pending for the connection loop.
	}
}

func (s *service) AllAddresses() []string {
	s.listenersMut.RLock()
	var addrs []string
	for _, listener := range s.listeners {
		for _, lanAddr := range listener.LANAddresses() {
			addrs = append(addrs, lanAddr.String())
		}
		for _, wanAddr := range listener.WANAddresses() {
			addrs = append(addrs, wanAddr.String())
		}
	}
	for _, listener := range s.privateRelays {
		for _, address := range listener.WANAddresses() {
			addrs = append(addrs, address.String())
		}
	}
	if s.privateRelay != nil {
		for _, address := range s.privateRelay.WANAddresses() {
			addrs = append(addrs, address.String())
		}
	}
	s.listenersMut.RUnlock()
	return stringutil.UniqueTrimmedStrings(addrs)
}

func (s *service) ExternalAddresses() []string {
	if s.cfg.Options().AnnounceLANAddresses {
		return s.AllAddresses()
	}
	s.listenersMut.RLock()
	var addrs []string
	for _, listener := range s.listeners {
		for _, wanAddr := range listener.WANAddresses() {
			addrs = append(addrs, wanAddr.String())
		}
	}
	for _, listener := range s.privateRelays {
		for _, address := range listener.WANAddresses() {
			addrs = append(addrs, address.String())
		}
	}
	if s.privateRelay != nil {
		for _, address := range s.privateRelay.WANAddresses() {
			addrs = append(addrs, address.String())
		}
	}
	s.listenersMut.RUnlock()
	return stringutil.UniqueTrimmedStrings(addrs)
}

func (s *service) ListenerStatus() map[string]ListenerStatusEntry {
	result := make(map[string]ListenerStatusEntry)
	s.listenersMut.RLock()
	for addr, listener := range s.listeners {
		var status ListenerStatusEntry

		if err := listener.Error(); err != nil {
			errStr := err.Error()
			status.Error = &errStr
		}

		status.LANAddresses = urlsToStrings(listener.LANAddresses())
		status.WANAddresses = urlsToStrings(listener.WANAddresses())

		result[addr] = status
	}
	s.listenersMut.RUnlock()
	return result
}

type connectionStatusHandler struct {
	connectionStatusMut sync.RWMutex
	connectionStatus    map[string]ConnectionStatusEntry // address -> latest error/status
}

func newConnectionStatusHandler() connectionStatusHandler {
	return connectionStatusHandler{
		connectionStatus: make(map[string]ConnectionStatusEntry),
	}
}

func (s *connectionStatusHandler) ConnectionStatus() map[string]ConnectionStatusEntry {
	result := make(map[string]ConnectionStatusEntry)
	s.connectionStatusMut.RLock()
	for k, v := range s.connectionStatus {
		result[k] = v
	}
	s.connectionStatusMut.RUnlock()
	return result
}

func (s *connectionStatusHandler) setConnectionStatus(address string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}

	status := ConnectionStatusEntry{When: time.Now().UTC().Truncate(time.Second)}
	if err != nil {
		errStr := err.Error()
		status.Error = &errStr
	}

	s.connectionStatusMut.Lock()
	s.connectionStatus[address] = status
	s.connectionStatusMut.Unlock()
}

func (s *service) NATType() string {
	s.listenersMut.RLock()
	defer s.listenersMut.RUnlock()
	for _, listener := range s.listeners {
		natType := listener.NATType()
		if natType != "unknown" {
			return natType
		}
	}
	return "unknown"
}

func getDialerFactory(cfg config.Configuration, uri *url.URL) (dialerFactory, error) {
	dialerFactory, ok := dialers[uri.Scheme]
	if !ok {
		return nil, fmt.Errorf("unknown address scheme %q", uri.Scheme)
	}
	if err := dialerFactory.Valid(cfg); err != nil {
		return nil, err
	}

	return dialerFactory, nil
}

func getListenerFactory(cfg config.Configuration, uri *url.URL) (listenerFactory, error) {
	listenerFactory, ok := listeners[uri.Scheme]
	if !ok {
		return nil, fmt.Errorf("unknown address scheme %q", uri.Scheme)
	}
	if err := listenerFactory.Valid(cfg); err != nil {
		return nil, err
	}

	return listenerFactory, nil
}

func urlsToStrings(urls []*url.URL) []string {
	strings := make([]string, len(urls))
	for i, url := range urls {
		strings[i] = url.String()
	}
	return strings
}

func tlsTimedHandshake(tc *tls.Conn) error {
	tc.SetDeadline(time.Now().Add(tlsHandshakeTimeout))
	defer tc.SetDeadline(time.Time{})
	return tc.Handshake()
}

// IsAllowedNetwork returns true if the given host (IP or resolvable
// hostname) is in the set of allowed networks (CIDR format only).
func IsAllowedNetwork(host string, allowed []string) bool {
	if hostNoPort, _, err := net.SplitHostPort(host); err == nil {
		host = hostNoPort
	}

	addr, err := net.ResolveIPAddr("ip", host)
	if err != nil {
		return false
	}

	for _, n := range allowed {
		result := true
		if strings.HasPrefix(n, "!") {
			result = false
			n = n[1:]
		}
		_, cidr, err := net.ParseCIDR(n)
		if err != nil {
			continue
		}
		if cidr.Contains(addr.IP) {
			return result
		}
	}

	return false
}

func (s *service) dialWithAdmission(ctx context.Context, target dialTarget) (result internalConn, resultErr error) {
	started := time.Now()
	parent := ctx
	var admissionRevoked bool
	stage := "admission"
	defer func() {
		if resultErr != nil && parent.Err() == nil && !admissionRevoked && stage != "admission" && !errors.Is(resultErr, errPrivateRelayPermit) && target.uri != nil && target.uri.Scheme == "private-relay" && s.options.PrivateFailure != nil {
			address := *target.uri
			address.Scheme = "relay"
			s.options.PrivateFailure(target.deviceID, address.String())
		}
	}()
	if s.options.Lookup != nil {
		defer func() {
			transport := "other"
			if target.uri != nil {
				switch target.uri.Scheme {
				case "tcp", "tcp4", "tcp6", "quic", "quic4", "quic6", "private-relay":
					transport = target.uri.Scheme
				}
			}
			slog.InfoContext(ctx, "Private connection attempt", slog.String("device", target.deviceID.Short().String()),
				slog.String("transport", transport), slog.String("stage", stage),
				slog.Bool("success", resultErr == nil), slog.Duration("elapsed", time.Since(started)))
		}()
	}
	s.admissionMu.Lock()
	sealed := s.quiescing
	s.admissionMu.Unlock()
	if sealed {
		return internalConn{}, context.Canceled
	}
	if s.options.BeforeDial != nil {
		local := false
		if uri, e := url.Parse(target.addr); e == nil && s.lanChecker != nil && uri.Hostname() != "" && (strings.HasPrefix(uri.Scheme, "tcp") || strings.HasPrefix(uri.Scheme, "quic")) {
			local = s.lanChecker.isLANHost(uri.Hostname())
		}
		scope, release, err := s.options.BeforeDial(ctx, target.deviceID, target.addr, local)
		defer func() {
			// The owner may cancel the scope on release. Sample it first,
			// independently of the transport's shorter deadline.
			admissionRevoked = scope != nil && scope.Err() != nil
			if release != nil {
				release()
			}
		}()
		if err != nil {
			return internalConn{}, err
		}
		if scope == nil {
			return internalConn{}, errors.New("missing dial admission context")
		}
		ctx = scope
	}
	if err := ctx.Err(); err != nil {
		return internalConn{}, err
	}
	stage = "dial"
	if target.uri != nil && target.uri.Scheme == "private-relay" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	conn, err := target.Dial(ctx)
	if err != nil {
		return conn, err
	}
	stage = "identity"
	if err := s.validateIdentity(conn, target.deviceID); err != nil {
		return internalConn{}, err
	}
	// Only TCP can switch between proxy and direct during a dial. Rejecting
	// a private relay here would look like a failed Hello to the listener.
	allow := s.options.AllowTCPPath
	denied := allow != nil && conn.connType == connTypeTCPClient && ctx.Err() == nil && !allow(target.deviceID, conn.path())
	// Cancellation during the check must not overwrite the last dial status.
	if err := ctx.Err(); err != nil {
		conn.Close()
		return internalConn{}, err
	}
	if denied {
		stage = "admission"
		conn.Close()
		return internalConn{}, errors.New("TCP dial path rejected by policy")
	}
	return conn, nil
}

// privateRelayDialPriority lets the authenticated relay start with the first
// WAN direct attempt when the device is disconnected. The actual connection
// priority is unchanged, so an established relay can still be upgraded.
func (s *service) privateRelayDialPriority(deviceID protocol.DeviceID, targets []dialTarget) int {
	const noPromotion = math.MaxInt
	if s.options.Lookup == nil || !s.singleWANConnection() {
		return noPromotion
	}
	// A path awaiting revalidation can still reserve the WAN slot. A
	// promoted relay could win the race, discard a better TCP upgrade,
	// then be rejected before Hello because the old link recovered.
	if s.hasRetainedConnection(deviceID) {
		return noPromotion
	}
	priority := noPromotion
	for _, tgt := range targets {
		if tgt.uri == nil {
			continue
		}
		switch tgt.uri.Scheme {
		case "tcp", "tcp4", "tcp6", "quic", "quic4", "quic6":
			ip := net.ParseIP(tgt.uri.Hostname())
			if ip == nil || s.lanChecker == nil || s.lanChecker.isLAN(&net.IPAddr{IP: ip}) {
				continue
			}
			priority = min(priority, tgt.priority)
		}
	}
	return priority
}

// Both offsets are positive so even a single upgraded peer can
// break a simultaneous TCP open with a legacy client.
func (s *service) tcpRetryDelay(deviceID protocol.DeviceID) time.Duration {
	if s.myID.Compare(deviceID) > 0 {
		return 400 * time.Millisecond
	}
	return 200 * time.Millisecond
}

func (s *service) dialParallel(ctx context.Context, deviceID protocol.DeviceID, dialTargets []dialTarget, parentSema *semaphore.Semaphore, registry nextDialRegistry) (internalConn, bool) {
	// Group targets into buckets by priority
	dialTargetBuckets := make(map[int][]dialTarget, len(dialTargets))
	relayPriority := s.privateRelayDialPriority(deviceID, dialTargets)
	for _, tgt := range dialTargets {
		priority := tgt.priority
		if tgt.uri != nil && tgt.uri.Scheme == "private-relay" {
			priority = min(priority, relayPriority)
		}
		dialTargetBuckets[priority] = append(dialTargetBuckets[priority], tgt)
	}

	// Get all available priorities
	priorities := make([]int, 0, len(dialTargetBuckets))
	for prio := range dialTargetBuckets {
		priorities = append(priorities, prio)
	}

	// Sort the priorities so that we dial lowest first (which means highest...)
	slices.Sort(priorities)

	sema := semaphore.MultiSemaphore{semaphore.New(dialMaxParallelPerDevice), parentSema}
	// Recheck remaining targets, including lower priorities, once a
	// stagger has given device configuration time to change.
	recheck := false
	for group, prio := range priorities {
		tgts := dialTargetBuckets[prio]
		res := make(chan internalConn, len(tgts))
		wg := sync.WaitGroup{}
		// Each attempt writes one slot. Only the device worker may update
		// the registry, and only after a failed bucket has fully drained.
		failedReuse := make([]bool, len(tgts))
		retry := registry[deviceID].tcpRetry
		var delayed []int
		for i, tgt := range tgts {
			if retry[tgt.addr] {
				delayed = append(delayed, i)
			}
		}

		// A winner stops only the pending dispatches. In-flight attempts
		// retain their admission scope until the caller takes the result.
		pending := ctx
		var stopPending context.CancelFunc
		var stopNetwork func() bool
		if recheck || len(delayed) > 0 {
			pending, stopPending = context.WithCancel(ctx)
			if s.networkCtx != nil {
				stopNetwork = context.AfterFunc(s.networkCtx, stopPending) //nolint:contextcheck // Network shutdown independently cancels the caller-derived dispatch scope.
			}
		}
		inactive := false
		launch := func(i int) bool {
			if stopPending != nil {
				if sema.TakeWithContext(pending, 1) != nil {
					return false
				}
			} else {
				sema.Take(1) //nolint:contextcheck // Ordinary dials keep the existing queue and check cancellation before dispatch.
			}
			tgt := tgts[i]
			if recheck {
				dev, ok := s.cfg.Device(deviceID)
				if !ok || dev.Paused {
					inactive = true
					sema.Give(1)
					return false
				}
				if !tgt.stillAllowed(dev) {
					// Discard this snapshot. A fresh lookup can still supply
					// the same address independently of its static source.
					sema.Give(1)
					registry[deviceID].restoreDeadline(tgt)
					delete(retry, tgt.addr)
					return true
				}
			}
			if pending.Err() != nil || s.networkStopped() {
				sema.Give(1)
				return false
			}
			delete(retry, tgt.addr)
			wg.Go(func() {
				defer sema.Give(1)
				conn, err := s.dialWithAdmission(ctx, tgt)
				s.setConnectionStatus(tgt.addr, err)
				if err != nil {
					_, failedReuse[i] = errors.AsType[reusedTCPHandshakeError](err)
					l.Debugln("dialing", deviceID, tgt.uri, "error:", err)
				} else {
					if stopPending != nil {
						stopPending()
					}
					l.Debugln("dialing", deviceID, tgt.uri, "success:", conn)
					res <- conn
				}
			})
			return true
		}
		for i, tgt := range tgts {
			if !retry[tgt.addr] && !launch(i) {
				break
			}
		}
		if stopPending != nil {
			recheck = true
			if len(delayed) > 0 && !inactive && pending.Err() == nil {
				delay := s.tcpRetryDelay(deviceID)
				timer := time.NewTimer(delay)
				select {
				case <-pending.Done():
				case <-timer.C:
					for _, i := range delayed {
						if !launch(i) {
							break
						}
					}
				}
				timer.Stop()
			}
			if stopNetwork != nil {
				stopNetwork()
			}
			stopPending()
		}
		go func() { wg.Wait(); close(res) }()
		winner, won := <-res
		if won {
			// Successful siblings that arrive after the first must be closed
			// even when the owner can no longer accept the first one.
			go func() {
				for conn := range res {
					conn.Close()
				}
			}()
			if recheck {
				dev, ok := s.cfg.Device(deviceID)
				inactive = inactive || !ok || dev.Paused
			}
		}
		if inactive || ctx.Err() != nil || s.networkStopped() {
			if won {
				winner.Close()
			}
			if errors.Is(context.Cause(ctx), errHintsChanged) {
				// Dispatch consumes the retry marker. If a stagger was interrupted,
				// no address in any lower priority group got a chance to dial.
				// Keep the backoff of actual attempts in this and earlier groups.
				interrupted := slices.ContainsFunc(delayed, func(i int) bool {
					return retry[tgts[i].addr]
				})
				for _, remaining := range priorities[group:] {
					for _, tgt := range dialTargetBuckets[remaining] {
						if retry[tgt.addr] || (interrupted && remaining != prio) {
							registry[deviceID].restoreDeadline(tgt)
						}
					}
				}
			}
			return internalConn{}, false
		}
		if won {
			// The offset was spent even if a sibling won before the timer.
			// TLS success does not guarantee a subsequent BEP Hello.
			for _, i := range delayed {
				delete(retry, tgts[i].addr)
			}
			l.Debugln("connected to", deviceID, prio, "using", winner, winner.priority)
			return winner, true
		}
		for i, failed := range failedReuse {
			if !failed {
				continue
			}
			if retry == nil {
				retry = make(map[string]bool)
				dev := registry[deviceID]
				dev.tcpRetry = retry
				registry[deviceID] = dev
			}
			retry[tgts[i].addr] = true
		}
		// Failed to connect, report that fact.
		l.Debugln("failed to connect to", deviceID, prio)
	}
	return internalConn{}, false
}

func (s *service) validateIdentity(c internalConn, expectedID protocol.DeviceID) error {
	cs := c.ConnectionState()

	// We should have received exactly one certificate from the other
	// side. If we didn't, they don't have a device ID and we drop the
	// connection.
	certs := cs.PeerCertificates
	if cl := len(certs); cl != 1 {
		slog.Warn("Got peer certificate list of incorrect length", slog.Int("length", cl), slogutil.Address(c.RemoteAddr()))
		c.Close()
		return fmt.Errorf("expected 1 certificate, got %d", cl)
	}
	remoteCert := certs[0]
	remoteID := protocol.NewDeviceID(remoteCert.Raw)

	// The device ID should not be that of ourselves. It can happen
	// though, especially in the presence of NAT hairpinning, multiple
	// clients between the same NAT gateway, and global discovery.
	if remoteID == s.myID {
		l.Debugf("Connected to myself (%s) at %s", remoteID, c)
		c.Close()
		return errors.New("connected to self")
	}

	// We should see the expected device ID
	if !remoteID.Equals(expectedID) {
		c.Close()
		return fmt.Errorf("unexpected device id, expected %s got %s", expectedID, remoteID)
	}

	return nil
}

type nextDialRegistry map[protocol.DeviceID]nextDialDevice

type nextDialDevice struct {
	nextDial              map[string]time.Time
	tcpRetry              map[string]bool // one-shot offsets, independent of forced redial deadlines
	coolDownIntervalStart time.Time
	attempts              int
}

// Undo only the current reservation. Startup can temporarily override
// a still-valid deadline, which must survive a hint refresh.
func (d nextDialDevice) restoreDeadline(tgt dialTarget) {
	if _, reserved := d.nextDial[tgt.addr]; reserved {
		d.nextDial[tgt.addr] = tgt.priorDial
	}
}

func (r nextDialRegistry) get(device protocol.DeviceID, addr string) time.Time {
	return r[device].nextDial[addr]
}

const (
	dialCoolDownInterval    = 2 * time.Minute
	dialCoolDownDelay       = 5 * time.Minute
	dialCoolDownMaxAttempts = 3
)

// redialDevice marks the device for immediate redial, unless the remote keeps
// dropping established connections. Thus we keep track of when the first forced
// re-dial happened, and how many attempts happen in the dialCoolDownInterval
// after that. If it's more than dialCoolDownMaxAttempts, don't force-redial
// that device for dialCoolDownDelay (regular dials still happen).
func (r nextDialRegistry) redialDevice(device protocol.DeviceID, now time.Time) {
	dev, ok := r[device]
	if !ok {
		r[device] = nextDialDevice{
			nextDial:              make(map[string]time.Time),
			coolDownIntervalStart: now,
			attempts:              1,
		}
		return
	}
	if dev.attempts == 0 || now.Before(dev.coolDownIntervalStart.Add(dialCoolDownInterval)) {
		if dev.attempts >= dialCoolDownMaxAttempts {
			// Device has been force redialed too often - let it cool down.
			return
		}
		if dev.attempts == 0 {
			dev.coolDownIntervalStart = now
		}
		dev.attempts++
		dev.nextDial = make(map[string]time.Time)
		r[device] = dev
		return
	}
	if dev.attempts >= dialCoolDownMaxAttempts && now.Before(dev.coolDownIntervalStart.Add(dialCoolDownDelay)) {
		return // Still cooling down
	}
	if len(dev.tcpRetry) > 0 {
		r[device] = nextDialDevice{nextDial: make(map[string]time.Time), tcpRetry: dev.tcpRetry}
	} else {
		delete(r, device)
	}
}

func (r nextDialRegistry) set(device protocol.DeviceID, addr string, next time.Time) {
	if _, ok := r[device]; !ok {
		r[device] = nextDialDevice{nextDial: make(map[string]time.Time)}
	}
	r[device].nextDial[addr] = next
}

func (r nextDialRegistry) sleepDurationAndCleanup(now time.Time) time.Duration {
	sleep := stdConnectionLoopSleep
	for id, dev := range r {
		// Keep a hint across one expired deadline: a slow sibling can
		// outlast this address's backoff before the next resolution.
		for addr := range dev.tcpRetry {
			if _, present := dev.nextDial[addr]; !present {
				delete(dev.tcpRetry, addr)
			}
		}
		for address, next := range dev.nextDial {
			if next.Before(now) {
				// A slow dial/lookup may have consumed this deadline. Wake at
				// the minimum cadence before dropping the expired entry.
				sleep = 0
				delete(dev.nextDial, address)
				continue
			}
			if cur := next.Sub(now); cur < sleep {
				sleep = cur
			}
		}
		if dev.attempts > 0 {
			interval := dialCoolDownInterval
			if dev.attempts >= dialCoolDownMaxAttempts {
				interval = dialCoolDownDelay
			}
			if now.After(dev.coolDownIntervalStart.Add(interval)) {
				dev.attempts = 0
			}
		}
		if len(dev.nextDial) == 0 && dev.attempts == 0 {
			if len(dev.tcpRetry) == 0 {
				delete(r, id)
			} else {
				// Preserve the offset, not the expired forced-redial count.
				r[id] = dev
			}
		}
	}
	return sleep
}

// The embedding hook can become active after this service has started. Reconcile
// existing links too, including handshakes that straddle that transition.
func (s *service) serveWANLimit(ctx context.Context) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	return s.runWANLimit(ctx, ticker.C)
}

func (s *service) runWANLimit(ctx context.Context, ticks <-chan time.Time) error {
	closing := make(map[string]struct{})
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.singleWANConnection() {
			s.connectionsMut.Lock()
			present := make(map[string]struct{})
			var retire []protocol.Connection
			for _, group := range s.connections {
				start := len(retire)
				var best *trackedConnection
				for i := range group {
					conn := &group[i]
					id := conn.ConnectionID()
					present[id] = struct{}{}
					if _, pending := closing[id]; pending || conn.IsLocal() || !conn.usable(true) {
						continue
					}
					switch {
					case best == nil:
						best = conn
					case conn.Priority() < best.Priority() || conn.Priority() == best.Priority() && id < best.ConnectionID():
						retire = append(retire, best.Connection)
						best = conn
					default:
						retire = append(retire, conn.Connection)
					}
				}
				// Revocation does not take connectionsMut. If the winner was
				// lost during selection, keep its alternatives until the next tick.
				if best != nil && !best.usable(true) {
					retire = retire[:start]
				}
			}
			for id := range closing {
				if _, exists := present[id]; !exists {
					delete(closing, id)
				}
			}
			s.connectionsMut.Unlock()
			for _, conn := range retire {
				closing[conn.ConnectionID()] = struct{}{}
				workers.Add(1)
				go func() {
					defer workers.Done()
					conn.Close(errReplacingConnection)
					<-conn.Closed()
				}()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
		}
	}
}

func (s *service) singleWANConnection() bool {
	return s.options.SingleWANConnection != nil && s.options.SingleWANConnection()
}

// admissionConnections separates usable paths from resources still awaiting
// release. Never remove tracker entries or refund embedding quotas here.
// The caller samples singleWAN once for the snapshot and its admission decision.
func (s *service) admissionConnections(id protocol.DeviceID, singleWAN bool) (count, worst, wanCount, wanWorst int) {
	s.connectionsMut.Lock()
	defer s.connectionsMut.Unlock()
	worst, wanWorst = math.MinInt, math.MinInt
	for _, conn := range s.connections[id] {
		if !conn.usable(singleWAN) {
			continue
		}
		count++
		worst = max(worst, conn.Priority())
		if !conn.IsLocal() {
			wanCount++
			wanWorst = max(wanWorst, conn.Priority())
		}
	}
	if count == 0 {
		worst = math.MaxInt
	}
	return
}

// Count the links this candidate would keep. A stale observation can
// recover and still reserves its slot. A worse link awaiting Close must
// not justify a second upgrade once enough better links are registered.
func (c *deviceConnectionTracker) acceptsLocked(id protocol.DeviceID, candidate protocol.ConnectionInfo, localTarget, threshold int, singleWAN bool) bool {
	remaining := negotiatedConnections(localTarget, c.wantConnections[id])
	cutoff := candidate.Priority() + threshold
	limitWAN := singleWAN && !candidate.IsLocal()
	for _, conn := range c.connections[id] {
		if !conn.retained(singleWAN) || cutoff < conn.Priority() {
			continue
		}
		remaining--
		if remaining == 0 || (limitWAN && !conn.IsLocal()) {
			return false
		}
	}
	return true
}

func (s *service) desiredConnectionsToDevice(deviceID protocol.DeviceID, singleWAN bool) int {
	_, ok := s.cfg.Device(deviceID)
	if !ok {
		// We want no connections to an unknown device.
		return 0
	}

	if singleWAN {
		count, _, wan, _ := s.admissionConnections(deviceID, singleWAN)
		if wan > 0 && wan == count {
			return 1
		}
	}

	return s.negotiatedConnectionsToDevice(deviceID)
}

func (s *service) negotiatedConnectionsToDevice(deviceID protocol.DeviceID) int {
	cfg, ok := s.cfg.Device(deviceID)
	if !ok {
		return 0
	}

	return negotiatedConnections(cfg.NumConnections(), s.wantConnectionsForDevice(deviceID))
}

func negotiatedConnections(thisSide, otherSide int) int {
	switch {
	case otherSide <= 0:
		// The other side doesn't support multiple connections, or we
		// haven't yet connected to them so we don't know what they support
		// or not. Use a single connection until we know better.
		return 1

	case otherSide == 1:
		// The other side supports multiple connections, but only wants
		// one. We should honour that.
		return 1

	case thisSide == 1:
		// We want only one connection, so we should honour that.
		return 1

	// Finally, we allow negotiation and use the higher of the two values,
	// while keeping at or below the max allowed value.
	default:
		return min(max(thisSide, otherSide), maxNumConnections)
	}
}

// Keep the admission signals with the charged resource until its owner
// releases it. A private relay can have a lifetime separate from its path.
type trackedConnection struct {
	protocol.Connection

	admissionDone, pathDone <-chan struct{}
	guard                   *protocol.PathGuard
}

func (c trackedConnection) revoked() bool {
	select {
	case <-c.admissionDone:
	case <-c.pathDone:
	default:
		return false
	}
	return true
}

func (c trackedConnection) usable(singleWAN bool) bool {
	return c.guard.Valid() && c.retained(singleWAN)
}

func (c trackedConnection) retained(singleWAN bool) bool {
	// Preserve legacy accounting for closed but unreleased connections
	// outside single-WAN mode. Revocation applies in either mode.
	if singleWAN {
		select {
		case <-c.Closed():
			return false
		default:
		}
	}
	return !c.revoked()
}

// The deviceConnectionTracker keeps track of how many devices we are
// connected to and how many connections we have to each device. It also
// tracks how many connections they are willing to use.
type deviceConnectionTracker struct {
	connectionsMut  sync.Mutex
	connections     map[protocol.DeviceID][]trackedConnection // current connections
	wantConnections map[protocol.DeviceID]int                 // number of connections they want
}

// Called only for the single-WAN dial race. Closed links awaiting
// release no longer prevent a disconnected device from racing a relay.
func (c *deviceConnectionTracker) hasRetainedConnection(id protocol.DeviceID) bool {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	for _, conn := range c.connections[id] {
		if conn.retained(true) {
			return true
		}
	}
	return false
}

// Retry only the final commit, never admission or reservation. A second
// invalidation is left to the next dial rather than spinning under churn.
func (s *service) attach(conn trackedConnection, hello protocol.Hello, threshold int) bool {
	for attempt := 0; ; attempt++ {
		added, stale := s.tryAttach(conn, hello, threshold)
		if !stale || attempt > 0 || conn.revoked() || !conn.guard.Recheck() {
			return added
		}
	}
}

func (s *service) tryAttach(conn trackedConnection, hello protocol.Hello, threshold int) (added, stale bool) {
	var localTarget int
	var singleWAN bool
	if s.options.AdmitPath != nil {
		// Sample host policy outside both locks, including after a refresh.
		cfg, ok := s.cfg.Device(conn.DeviceID())
		if !ok || cfg.Paused {
			return false, false
		}
		localTarget, singleWAN = cfg.NumConnections(), s.singleWANConnection()
	}
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if s.quiescing {
		return false, false
	}
	s.connectionsMut.Lock()
	defer s.connectionsMut.Unlock()
	// Use the existing group's target, before publishing the new Hello.
	if s.options.AdmitPath != nil && !s.acceptsLocked(conn.DeviceID(), conn, localTarget, threshold, singleWAN) {
		return false, false
	}
	if !conn.guard.Valid() {
		return false, true
	}
	if conn.revoked() {
		return false, false
	}
	s.accountAddedConnectionLocked(conn, hello, threshold)
	return true, false
}

func (c *deviceConnectionTracker) accountAddedConnectionLocked(conn trackedConnection, h protocol.Hello, upgradeThreshold int) {
	// Lazily initialize the maps
	if c.connections == nil {
		c.connections = make(map[protocol.DeviceID][]trackedConnection)
		c.wantConnections = make(map[protocol.DeviceID]int)
	}
	// Add the connection to the list of current connections and remember
	// how many total connections they want
	d := conn.DeviceID()
	c.connections[d] = append(c.connections[d], conn)
	c.wantConnections[d] = h.NumConnections
	l.Debugf("Added connection for %s (now %d), they want %d connections", d.Short(), len(c.connections[d]), h.NumConnections)

	// Update active connections metric
	metricDeviceActiveConnections.WithLabelValues(d.String()).Inc()

	// Close any connections we no longer want to retain.
	c.closeWorsePriorityConnectionsLocked(d, conn.Priority()-upgradeThreshold)
}

func (c *deviceConnectionTracker) accountRemovedConnection(conn protocol.Connection) {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	d := conn.DeviceID()
	cid := conn.ConnectionID()
	// Remove the connection from the list of current connections
	for i, conn := range c.connections[d] {
		if conn.ConnectionID() == cid {
			c.connections[d] = sliceutil.RemoveAndZero(c.connections[d], i)
			break
		}
	}
	// Clean up if required
	if len(c.connections[d]) == 0 {
		delete(c.connections, d)
		delete(c.wantConnections, d)
	}

	// Update active connections metric
	metricDeviceActiveConnections.WithLabelValues(d.String()).Dec()

	l.Debugf("Removed connection for %s (now %d)", d.Short(), len(c.connections[d]))
}

func (c *deviceConnectionTracker) numConnectionsForDevice(d protocol.DeviceID) int {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	return len(c.connections[d])
}

func (c *deviceConnectionTracker) wantConnectionsForDevice(d protocol.DeviceID) int {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	return c.wantConnections[d]
}

func (c *deviceConnectionTracker) numConnectedDevices() int {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	return len(c.connections)
}

func (c *deviceConnectionTracker) worstConnectionPriority(d protocol.DeviceID) int {
	c.connectionsMut.Lock()
	defer c.connectionsMut.Unlock()
	if len(c.connections[d]) == 0 {
		return math.MaxInt // worst possible priority
	}
	worstPriority := c.connections[d][0].Priority()
	for _, conn := range c.connections[d][1:] {
		if p := conn.Priority(); p > worstPriority {
			worstPriority = p
		}
	}
	return worstPriority
}

// closeWorsePriorityConnectionsLocked closes all connections to the given
// device that are worse than the cutoff priority. Must be called with the
// lock held.
func (c *deviceConnectionTracker) closeWorsePriorityConnectionsLocked(d protocol.DeviceID, cutoff int) {
	for _, conn := range c.connections[d] {
		if p := conn.Priority(); p > cutoff && !conn.revoked() {
			l.Debugf("Closing connection %s to %s with priority %d (cutoff %d)", conn, d.Short(), p, cutoff)
			go conn.Close(errReplacingConnection)
		}
	}
}

// newConnectionID generates a connection ID. The connection ID is designed
// to be unique for each connection and chronologically sortable. It is
// based on the sum of two timestamps: when we think the connection was
// started, and when the other side thinks the connection was started. We
// then add some random data for good measure. This way, even if the other
// side does some funny business with the timestamp, we will get no worse
// than random connection IDs.
func newConnectionID(t0, t1 int64) string {
	var buf [16]byte // 8 bytes timestamp, 8 bytes random
	binary.BigEndian.PutUint64(buf[:], uint64(t0+t1))
	_, _ = io.ReadFull(rand.Reader, buf[8:])
	enc := base32.HexEncoding.WithPadding(base32.NoPadding)
	// We encode the two parts separately and concatenate the results. The
	// reason for this is that the timestamp (64 bits) doesn't precisely
	// align to the base32 encoding (5 bits per character), so we'd get a
	// character in the middle that is a mix of bits from the timestamp and
	// from the random. We want the timestamp part deterministic.
	return enc.EncodeToString(buf[:8]) + enc.EncodeToString(buf[8:])
}

// Quiesce seals attachment and closes current connections without tearing down
// model/database dependencies. The embedding owner drains folder work next.
func (s *service) Quiesce(ctx context.Context) error {
	s.admissionMu.Lock()
	s.quiescing = true
	if s.networkCancel != nil {
		s.networkCancel()
	}
	s.connectionsMut.Lock()
	var conns []trackedConnection
	for _, group := range s.connections {
		conns = append(conns, group...)
	}
	s.connectionsMut.Unlock()
	s.admissionMu.Unlock()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Add(1)
		go func(c protocol.Connection) {
			defer wg.Done()
			c.Close(errors.New("native runtime stopping"))
			<-c.Closed()
		}(conn.Connection)
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
