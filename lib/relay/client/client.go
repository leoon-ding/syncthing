// Copyright (C) 2015 Audrius Butkevicius and Contributors (see the CONTRIBUTORS file).

package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/url"
	"time"

	"github.com/syncthing/syncthing/lib/relay/protocol"
	"github.com/syncthing/syncthing/lib/svcutil"

	"github.com/thejerf/suture/v4"
)

type RelayClient interface {
	suture.Service
	Error() error
	String() string
	Invitations() <-chan protocol.SessionInvitation
	URI() *url.URL
}

func NewClient(uri *url.URL, certs []tls.Certificate, timeout time.Duration) (RelayClient, error) {
	invitations := make(chan protocol.SessionInvitation)

	switch uri.Scheme {
	case "relay":
		return newStaticClient(uri, certs, invitations, timeout), nil
	case "dynamic+http", "dynamic+https":
		return newDynamicClient(uri, certs, invitations, timeout), nil
	default:
		return nil, fmt.Errorf("unsupported scheme: %s", uri.Scheme)
	}
}

// NewPrivateClient registers only with a pinned, explicitly configured relay.
// permit must return a fresh, bounded Join permit; tokens never enter the URI.
// It must honor cancellation. After joining, errors with Temporary() == true
// are retried while the accepted permit remains valid; heartbeats continue and
// cancellation/expiry cancels and joins the single outstanding issuer call.
func NewPrivateClient(uri *url.URL, certs []tls.Certificate, timeout time.Duration, permit func(context.Context) (protocol.PermitToken, error), ready ...func()) (RelayClient, error) {
	if uri == nil || uri.Scheme != "relay" || uri.Query().Get("id") == "" || uri.Query().Get("token") != "" || permit == nil {
		return nil, protocol.ErrPermit
	}
	snapshot := *uri
	c := newStaticClient(&snapshot, certs, make(chan protocol.SessionInvitation), timeout)
	if len(ready) > 1 {
		return nil, protocol.ErrPermit
	}
	if len(ready) == 1 {
		c.joinedReady = ready[0]
	}
	// Private relays send a control heartbeat every 30 seconds. Bound loss
	// detection to two heartbeat intervals so the owner can close attached BEP
	// connections and reassign within the 120-second recovery budget. Public
	// relay clients keep their historical timeout.
	c.messageTimeout = time.Minute
	c.permit = permit
	c.config.NextProtos = []string{protocol.ControlledProtocolName}
	return c, nil
}

type commonClient struct {
	svcutil.ServiceWithError

	invitations chan protocol.SessionInvitation
}

func newCommonClient(invitations chan protocol.SessionInvitation, serve func(context.Context) error, creator string) commonClient {
	return commonClient{
		ServiceWithError: svcutil.AsService(serve, creator),
		invitations:      invitations,
	}
}

func (c *commonClient) Invitations() <-chan protocol.SessionInvitation {
	return c.invitations
}
