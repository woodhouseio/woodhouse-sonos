package household

import (
	"context"

	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

// subscriber is the part of sonos.Listener the model needs: subscribing one
// player's service. It is an interface so the recovery logic can be driven
// in a test without a network - see network_test.go's fakes, and the real
// implementation below wrapping sonos.Listener.
type subscriber interface {
	Subscribe(ctx context.Context, address string, service sonos.Service) (subscription, error)
}

// subscription is what Subscribe hands back - just enough to close it
// again. *sonos.Subscription already satisfies this.
type subscription interface {
	Close() error
}

// stateReader is the part of sonos.Client the model needs: a player's whole
// playback state, for the re-read a recovery or a seq gap calls for.
type stateReader interface {
	State(ctx context.Context, address string) (*sonos.State, error)
}

// prober reports whether a player answers at all. Liveness is a separate
// question from what the topology says, since a player that has been
// unplugged stays listed in it.
type prober interface {
	Reachable(ctx context.Context, address string) bool
}

// listenerSubscriber wraps a real sonos.Listener.
type listenerSubscriber struct {
	listener *sonos.Listener
}

func (l *listenerSubscriber) Subscribe(ctx context.Context, address string, service sonos.Service) (subscription, error) {
	return l.listener.Subscribe(ctx, address, service)
}

// liveStateReader wraps a real sonos.Client per call - a player is not kept
// around once its state has been read, so there is nothing worth holding
// between calls.
type liveStateReader struct{}

func (liveStateReader) State(ctx context.Context, address string) (*sonos.State, error) {
	return sonos.New(address).State(ctx)
}

// liveProber wraps a real sonos.Client. TransportInfo is the probe: the
// cheapest call worth making over a player's normal control path, since
// "answers a SOAP call" is the actual question - not merely that a TCP port
// is open.
type liveProber struct{}

func (liveProber) Reachable(ctx context.Context, address string) bool {
	_, err := sonos.New(address).TransportInfo(ctx)
	return err == nil
}

// noopSubscriber and noopStateReader are what a Household starts with
// before Run wires up the real network. Driving the model directly - which
// is how the recovery logic is tested - never touches them unless a test
// substitutes its own.
type noopSubscriber struct{}

func (noopSubscriber) Subscribe(context.Context, string, sonos.Service) (subscription, error) {
	return noopSubscription{}, nil
}

type noopSubscription struct{}

func (noopSubscription) Close() error { return nil }

type noopStateReader struct{}

func (noopStateReader) State(context.Context, string) (*sonos.State, error) {
	return &sonos.State{}, nil
}
