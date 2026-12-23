// Copyright (C) 2015 Audrius Butkevicius and Contributors (see the CONTRIBUTORS file).

package client

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/dialer"
	"github.com/syncthing/syncthing/lib/osutil"
	syncthingprotocol "github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/relay/protocol"
)

type staticClient struct {
	joined      atomic.Bool
	joinedReady func()
	commonClient

	uri *url.URL

	config *tls.Config

	messageTimeout time.Duration
	connectTimeout time.Duration

	conn   *tls.Conn
	token  string
	permit func(context.Context) (protocol.PermitToken, error)
}

func newStaticClient(uri *url.URL, certs []tls.Certificate, invitations chan protocol.SessionInvitation, timeout time.Duration) *staticClient {
	c := &staticClient{
		uri: uri,

		config: configForCerts(certs),

		messageTimeout: time.Minute * 2,
		connectTimeout: timeout,

		token: uri.Query().Get("token"),
	}
	c.commonClient = newCommonClient(invitations, c.serve, c.String())
	return c
}

func (c *staticClient) serve(ctx context.Context) error {
	return c.serveWithRenewal(ctx, nil)
}

// A supplied renewal clock permits deterministic lifecycle verification.
func (c *staticClient) serveWithRenewal(ctx context.Context, renew <-chan time.Time) error {
	if err := c.connect(ctx); err != nil {
		l.Debugf("Could not connect to relay %s: %s", c.uri, err)
		c.logPrivateSetupFailure(ctx, "connect", err)
		return err
	}

	owned := c.conn
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() { owned.Close(); close(cancelDone) })
	defer func() {
		if !stopCancel() {
			<-cancelDone
		}
	}()
	l.Debugln(c, "connected", c.conn.RemoteAddr())
	defer c.disconnect()

	expires, err := c.join(ctx)
	if err != nil {
		l.Debugf("Could not join relay %s: %s", c.uri, err)
		c.logPrivateSetupFailure(ctx, "join", err)
		return err
	}

	c.joined.Store(true)
	if c.joinedReady != nil {
		c.joinedReady()
	}
	defer c.joined.Store(false)
	if err := c.conn.SetDeadline(time.Time{}); err != nil {
		l.Debugln("Relay set deadline:", err)
		return err
	}

	slog.InfoContext(ctx, "Joined relay", slogutil.URI(fmt.Sprintf("%s://%s", c.uri.Scheme, c.uri.Host)))

	messages := make(chan any)
	errorsc := make(chan error, 1)

	readerCtx, cancelReader := context.WithCancel(ctx)
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); messageReader(readerCtx, c.conn, messages, errorsc) }()
	defer func() { cancelReader(); c.conn.Close(); <-readerDone }()

	timeout := time.NewTimer(c.messageTimeout)
	defer timeout.Stop()
	var renewal *time.Timer
	if c.permit != nil && renew == nil {
		delay, err := permitRenewalDelay(expires, time.Now())
		if err != nil {
			return err
		}
		renewal = time.NewTimer(delay)
		defer renewal.Stop()
		renew = renewal.C
	}
	type permitResult struct {
		token protocol.PermitToken
		err   error
	}
	var result <-chan permitResult
	var issuerDone <-chan struct{}
	var cancelIssuer context.CancelFunc
	var expiry, retry *time.Timer
	var expiryC, retryC <-chan time.Time
	if c.permit != nil {
		expiry = time.NewTimer(time.Until(expires))
		expiryC = expiry.C
		defer expiry.Stop()
		retry = time.NewTimer(time.Hour)
		retry.Stop()
		defer retry.Stop()
	}
	defer func() {
		if cancelIssuer != nil {
			cancelIssuer()
			<-issuerDone
		}
	}()
	startRenewal := func() {
		if c.permit == nil || result != nil {
			return
		}
		call, cancel := context.WithDeadline(ctx, expires)
		results, done := make(chan permitResult, 1), make(chan struct{})
		result, issuerDone, cancelIssuer = results, done, cancel
		go func() {
			defer close(done)
			defer cancel()
			token, err := c.permit(call)
			results <- permitResult{token, err}
		}()
	}

	for {
		select {
		case message := <-messages:
			timeout.Reset(c.messageTimeout)
			l.Debugf("%s received message %T", c, message)

			switch msg := message.(type) {
			case protocol.Ping:
				if err := protocol.WriteMessage(c.conn, protocol.Pong{}); err != nil {
					l.Debugln("Relay write:", err)
					return err
				}
				l.Debugln(c, "sent pong")

			case protocol.SessionInvitation:
				ip := net.IP(msg.Address)
				if len(ip) == 0 || ip.IsUnspecified() {
					msg.Address, _ = osutil.IPFromAddr(c.conn.RemoteAddr())
				}
				select {
				case c.invitations <- msg:
				case <-ctx.Done():
					l.Debugln(c, "stopping")
					return ctx.Err()
				}

			case protocol.Response:
				if c.permit == nil || msg.Code != 0 {
					return errors.New("relay renewal rejected")
				}
			case protocol.RelayFull:
				l.Debugf("Disconnected from relay %s due to it becoming full.", c.uri)
				return errors.New("relay full")

			default:
				l.Debugf("Relay: protocol error: unexpected message %v", msg)
				return fmt.Errorf("protocol error: unexpected message %v", msg)
			}

		case <-renew:
			startRenewal()
		case <-retryC:
			retryC = nil
			startRenewal()
		case issued := <-result:
			cancelIssuer()
			<-issuerDone
			result, issuerDone, cancelIssuer = nil, nil, nil
			if issued.err != nil {
				var temporary interface{ Temporary() bool }
				if errors.As(issued.err, &temporary) && temporary.Temporary() {
					if err := ctx.Err(); err != nil {
						return err
					}
					remaining := time.Until(expires)
					if remaining <= 0 {
						return context.DeadlineExceeded
					}
					// Schedule a retry only while the accepted lease will still
					// be valid. The expiry timer owns the final interval.
					const retryDelay = 2 * time.Second
					retryC = nil
					if remaining > retryDelay {
						retry.Reset(retryDelay)
						retryC = retry.C
					}
					continue
				}
				return issued.err
			}
			nextExpiry, err := privatePermitExpiry(issued.token, time.Now())
			if err != nil {
				return err
			}
			if err := c.conn.SetWriteDeadline(time.Now().Add(c.connectTimeout)); err != nil {
				return err
			}
			if err := protocol.WriteMessage(c.conn, protocol.PrivateJoinRequest{Permit: issued.token}); err != nil {
				return err
			}
			if err := c.conn.SetWriteDeadline(time.Time{}); err != nil {
				return err
			}
			expires = nextExpiry
			expiry.Reset(time.Until(expires))
			if renewal != nil {
				delay, err := permitRenewalDelay(expires, time.Now())
				if err != nil {
					return err
				}
				renewal.Reset(delay)
			}
		case <-expiryC:
			return context.DeadlineExceeded
		case <-ctx.Done():
			l.Debugln(c, "stopping")
			return ctx.Err()

		case err := <-errorsc:
			l.Debugf("Disconnecting from relay %s due to error: %s", c.uri, err)
			return err

		case <-timeout.C:
			l.Debugln(c, "timed out")
			return errors.New("timed out")
		}
	}
}

func (c *staticClient) String() string {
	uri := c.URI()
	if uri == nil {
		return fmt.Sprintf("StaticClient:%p@<unjoined>", c)
	}
	return fmt.Sprintf("StaticClient:%p@%s", c, uri)
}

func (c *staticClient) URI() *url.URL {
	if c.permit != nil && !c.joined.Load() {
		return nil
	}
	return c.uri
}

func (c *staticClient) connect(ctx context.Context) error {
	if c.uri.Scheme != "relay" {
		return fmt.Errorf("unsupported relay scheme: %v", c.uri.Scheme)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, c.connectTimeout)
	defer cancel()
	tcpConn, err := dialer.DialContext(timeoutCtx, "tcp", c.uri.Host)
	if err != nil {
		return err
	}

	stopCancel := context.AfterFunc(timeoutCtx, func() { tcpConn.Close() })
	defer stopCancel()
	// Copy the TLS config and set the server name we're connecting to. In
	// many cases this will be an IP address, in which case it's a no-op. In
	// other cases it will be a hostname, which will cause the TLS stack to
	// send SNI.
	cfg := c.config
	if host, _, err := net.SplitHostPort(c.uri.Host); err == nil {
		cfg = cfg.Clone()
		cfg.ServerName = host
	}

	conn := tls.Client(tcpConn, cfg)

	if err := conn.SetDeadline(time.Now().Add(c.connectTimeout)); err != nil {
		conn.Close()
		return err
	}

	if err := performHandshakeProtocol(conn, c.uri, c.config.NextProtos[0]); err != nil {
		conn.Close()
		return err
	}

	c.conn = conn
	return nil
}

func (c *staticClient) disconnect() {
	l.Debugln(c, "disconnecting")
	c.conn.Close()
}

func (c *staticClient) join(ctx context.Context) (time.Time, error) {
	var expires time.Time
	var request any = protocol.JoinRelayRequest{Token: c.token}
	if c.permit != nil {
		token, err := c.permit(ctx)
		if err != nil {
			return time.Time{}, err
		}
		expires, err = privatePermitExpiry(token, time.Now())
		if err != nil {
			return time.Time{}, err
		}
		request = protocol.PrivateJoinRequest{Permit: token}
	}
	if err := protocol.WriteMessage(c.conn, request); err != nil {
		return time.Time{}, err
	}

	message, err := protocol.ReadMessage(c.conn)
	if err != nil {
		return time.Time{}, err
	}

	switch msg := message.(type) {
	case protocol.Response:
		if msg.Code != 0 {
			return time.Time{}, &incorrectResponseCodeErr{msg.Code, msg.Message}
		}

	case protocol.RelayFull:
		return time.Time{}, errors.New("relay full")

	default:
		return time.Time{}, fmt.Errorf("protocol error: expecting response got %v", msg)
	}

	return expires, nil
}

func performHandshakeAndValidation(conn *tls.Conn, uri *url.URL) error {
	return performHandshakeProtocol(conn, uri, protocol.ProtocolName)
}

func performHandshakeProtocol(conn *tls.Conn, uri *url.URL, alpn string) error {
	if alpn == protocol.ControlledProtocolName && uri.Query().Get("id") == "" {
		return errors.New("private relay requires identity pin")
	}
	if err := conn.Handshake(); err != nil {
		return err
	}

	cs := conn.ConnectionState()
	if cs.NegotiatedProtocol != alpn {
		return errors.New("protocol negotiation error")
	}

	q := uri.Query()
	relayIDs := q.Get("id")
	if relayIDs != "" {
		relayID, err := syncthingprotocol.DeviceIDFromString(relayIDs)
		if err != nil {
			return fmt.Errorf("relay address contains invalid verification id: %w", err)
		}

		certs := cs.PeerCertificates
		if cl := len(certs); cl != 1 {
			return fmt.Errorf("unexpected certificate count: %d", cl)
		}

		remoteID := syncthingprotocol.NewDeviceID(certs[0].Raw)
		if remoteID != relayID {
			return fmt.Errorf("relay id does not match. Expected %v got %v", relayID, remoteID)
		}
	}

	return nil
}

func messageReader(ctx context.Context, conn net.Conn, messages chan<- any, errors chan<- error) {
	for {
		msg, err := protocol.ReadMessage(conn)
		if err != nil {
			errors <- err
			return
		}
		select {
		case messages <- msg:
		case <-ctx.Done():
			return
		}
	}
}

// The issuer callback supplies the token. Its timestamps use the issuer's clock,
// so a future issued-at is not a client-side permission failure. Bound the local
// scheduling hint by both the absolute expiry and the signed lifetime; never add
// clock skew to that lifetime. The relay still verifies authenticity, identity
// and validity using its own clock.
func privatePermitExpiry(token protocol.PermitToken, now time.Time) (time.Time, error) {
	if len(token) > 4096 {
		return time.Time{}, protocol.ErrPermit
	}
	payload, signature, ok := strings.Cut(string(token), ".")
	if !ok || signature == "" {
		return time.Time{}, protocol.ErrPermit
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil {
		return time.Time{}, protocol.ErrPermit
	}
	var permit protocol.Permit
	if json.Unmarshal(raw, &permit) != nil || permit.Purpose != "join" || permit.IssuedAt <= 0 || permit.ExpiresAt <= now.Unix() || permit.ExpiresAt <= permit.IssuedAt || permit.ExpiresAt-permit.IssuedAt > 300 {
		return time.Time{}, protocol.ErrPermit
	}
	lifetime := time.Duration(permit.ExpiresAt-permit.IssuedAt) * time.Second
	remaining := min(time.Unix(permit.ExpiresAt, 0).Sub(now), lifetime)
	return now.Add(remaining), nil
}

// Private setup failures must be visible without logging the signed permit,
// endpoint, certificate identities or untrusted server response text.
func (c *staticClient) logPrivateSetupFailure(ctx context.Context, stage string, err error) {
	if c.permit == nil || ctx.Err() != nil {
		return
	}
	reason := "transport_or_protocol"
	var response *incorrectResponseCodeErr
	var network net.Error
	switch {
	case errors.Is(err, protocol.ErrPermit):
		reason = "permit_invalid"
	case errors.As(err, &response):
		reason = "relay_rejected"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		reason = "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		reason = "connection_closed"
	}
	slog.WarnContext(ctx, "Private relay setup failed", "stage", stage, "reason", reason)
}

func permitRenewalDelay(expires, now time.Time) (time.Duration, error) {
	remaining := expires.Sub(now)
	if remaining <= 0 {
		return 0, protocol.ErrPermit
	}
	// Renew with at least 90 seconds of conservative lifetime remaining.
	// Reserve both allowed five-second clock offsets as well. Short leases
	// still reserve half their remaining lifetime; no renewal extends a token.
	return remaining - min(remaining/2, 100*time.Second), nil
}
