package sonos

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultSubscriptionTimeout is how long a subscription is asked to last.
	// Players cap this at an hour, and renew well before it runs out.
	DefaultSubscriptionTimeout = 30 * time.Minute
	// minRenewInterval keeps a player that grants a very short subscription
	// from turning renewal into a busy loop.
	minRenewInterval = 30 * time.Second
	// maxEventBody bounds a NOTIFY body read. A topology event on a large
	// household is the biggest of them.
	maxEventBody = 4 << 20
)

// Event is one change a player has pushed.
//
// Players send the state that changed, not the whole of it, so an event says
// what moved and nothing else. A field that is absent has not changed.
type Event struct {
	// Address is the player the event came from.
	Address string
	// Service is the service that sent it.
	Service Service
	// SID is the subscription identifier the player assigned.
	SID string
	// Seq is the event's sequence number, counting from 0 at subscription.
	// A gap means an event was missed, and the state should be re-read.
	Seq int
	// Properties are the raw property values, keyed by name. Most services
	// send a single "LastChange" holding everything else.
	Properties map[string]string
	// Values are the LastChange contents for instance 0, flattened. Keys are
	// the property names, e.g. "TransportState" or "CurrentTrackMetaData".
	// Channel-scoped values keep their channel: "Volume" is the master
	// volume, "Volume/LF" the left of a stereo pair.
	Values map[string]string
}

// Value returns a LastChange value.
func (e *Event) Value(name string) (string, bool) {
	value, ok := e.Values[name]
	return value, ok
}

// TransportState is the playback state the event reports, if it reports one.
func (e *Event) TransportState() (TransportState, bool) {
	value, ok := e.Values["TransportState"]
	return TransportState(value), ok
}

// Volume is the master volume the event reports, if it reports one.
func (e *Event) Volume() (int, bool) {
	value, ok := e.Values["Volume"]
	if !ok {
		return 0, false
	}
	volume, err := strconv.Atoi(value)
	return volume, err == nil
}

// Muted is the master mute the event reports, if it reports one.
func (e *Event) Muted() (bool, bool) {
	value, ok := e.Values["Mute"]
	return value == "1", ok
}

// TrackMetadata is what the event says is now playing, if it says anything.
func (e *Event) TrackMetadata() (*TrackMetadata, bool) {
	value, ok := e.Values["CurrentTrackMetaData"]
	if !ok {
		return nil, false
	}
	client := &Client{Address: e.Address}
	metadata := client.parseMetadata(value)
	return metadata, metadata != nil
}

// TransportURI is what the player has been handed to play, if the event says
// it changed. This is the URI Media.Source classifies, so a switch from the
// queue to a station, a line-in or the TV arrives on the event stream rather
// than waiting for the next full read.
func (e *Event) TransportURI() (string, bool) {
	value, ok := e.Values["AVTransportURI"]
	return value, ok
}

// Source is where the player's audio has just started coming from, if the
// event says it changed.
func (e *Event) Source() (Source, bool) {
	uri, ok := e.TransportURI()
	if !ok {
		return "", false
	}
	return Media{URI: uri}.Source(), true
}

// Topology is the household state a ZoneGroupTopology event carries. It is the
// same document GetZoneGroupState returns, so a grouping change needs no
// follow-up read.
func (e *Event) Topology() (*Topology, bool) {
	value, ok := e.Properties["ZoneGroupState"]
	if !ok || strings.TrimSpace(value) == "" {
		return nil, false
	}
	topology, err := parseTopology([]byte(value))
	if err != nil {
		return nil, false
	}
	return topology, true
}

// Listener subscribes to players and receives what they push.
//
// UPnP eventing is a callback: the player is given a URL and POSTs a NOTIFY to
// it whenever something changes, so a listener has to be a reachable HTTP
// server. That is the whole reason to prefer it over polling - a track change
// or a volume knob arrives in milliseconds instead of on the next sweep.
type Listener struct {
	handler func(*Event)

	mu            sync.Mutex
	listener      net.Listener
	server        *http.Server
	port          int
	subscriptions map[string]*Subscription
	nextPath      int
	closed        bool
}

// NewListener builds a listener that calls handler for each event.
//
// The handler runs on the goroutine that received the NOTIFY, one at a time
// per subscription, which is what keeps events in the order the player sent
// them. A handler that blocks holds up that player's events, so anything slow
// belongs on a queue of its own.
func NewListener(handler func(*Event)) *Listener {
	return &Listener{
		handler:       handler,
		subscriptions: make(map[string]*Subscription),
	}
}

// Start begins listening for callbacks on an ephemeral port on every
// interface. The port has to be reachable from the players themselves, which
// rules out running behind a NAT they cannot see through.
func (l *Listener) Start() error {
	return l.StartOn(0)
}

// StartOn is Start on a fixed TCP port, so a host firewall can allow the
// callbacks in. Port 0 picks an ephemeral port.
func (l *Listener) StartOn(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("sonos: invalid callback port %d", port)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listener != nil {
		return errors.New("sonos: listener already started")
	}

	tcp, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		if port != 0 {
			return fmt.Errorf("open callback listener on TCP port %d: %w", port, err)
		}
		return fmt.Errorf("open callback listener: %w", err)
	}
	l.listener = tcp
	l.port = tcp.Addr().(*net.TCPAddr).Port
	l.server = &http.Server{Handler: http.HandlerFunc(l.serve)}
	go l.server.Serve(tcp)
	return nil
}

// Port is the port callbacks are received on.
func (l *Listener) Port() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.port
}

// serve handles a NOTIFY from a player.
func (l *Listener) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != "NOTIFY" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	l.mu.Lock()
	subscription := l.subscriptions[r.URL.Path]
	l.mu.Unlock()
	if subscription == nil {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxEventBody))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	properties, err := parseProperties(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	seq, _ := strconv.Atoi(r.Header.Get("SEQ"))
	event := &Event{
		Address:    subscription.Address,
		Service:    subscription.Service,
		SID:        r.Header.Get("SID"),
		Seq:        seq,
		Properties: properties,
		Values:     parseLastChange(properties["LastChange"]),
	}

	// Answer before doing anything with the event: a player that is kept
	// waiting will drop the subscription.
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if l.handler != nil {
		l.handler(event)
	}
}

// Subscribe asks a player to push changes from one of its services.
//
// The subscription renews itself until it is closed. If a player forgets it -
// which is what a reboot looks like from here - it is established afresh
// rather than left silently dead.
func (l *Listener) Subscribe(ctx context.Context, address string, service Service) (*Subscription, error) {
	l.mu.Lock()
	if l.listener == nil {
		l.mu.Unlock()
		return nil, errors.New("sonos: listener not started")
	}
	if l.closed {
		l.mu.Unlock()
		return nil, errors.New("sonos: listener closed")
	}
	l.nextPath++
	path := fmt.Sprintf("/notify/%d", l.nextPath)
	port := l.port
	l.mu.Unlock()

	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(address, strconv.Itoa(ControlPort))
	}

	// The callback host has to be the address this machine has on the
	// player's own network, which on a multi-homed host is not something
	// that can be assumed.
	local, err := localAddrFor(address)
	if err != nil {
		return nil, err
	}
	callback := "http://" + net.JoinHostPort(local, strconv.Itoa(port)) + path

	subscription := &Subscription{
		Address:  address,
		Service:  service,
		Callback: callback,
		path:     path,
		listener: l,
		client:   &http.Client{Timeout: DefaultTimeout},
	}
	if err := subscription.subscribe(ctx); err != nil {
		return nil, err
	}

	l.mu.Lock()
	l.subscriptions[path] = subscription
	l.mu.Unlock()

	renewCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	subscription.cancel = cancel
	go subscription.keepAlive(renewCtx)
	return subscription, nil
}

// Close unsubscribes everything and stops listening.
func (l *Listener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	subscriptions := make([]*Subscription, 0, len(l.subscriptions))
	for _, subscription := range l.subscriptions {
		subscriptions = append(subscriptions, subscription)
	}
	l.subscriptions = make(map[string]*Subscription)
	server := l.server
	l.mu.Unlock()

	// Unsubscribing is a courtesy that matters: a player holds a dead
	// subscription open for its full timeout, retrying a callback nobody is
	// listening on.
	for _, subscription := range subscriptions {
		subscription.stop()
	}
	if server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(ctx)
	}
	return nil
}

// Subscription is one service on one player pushing to a Listener.
type Subscription struct {
	Address  string
	Service  Service
	Callback string

	path     string
	listener *Listener
	client   *http.Client
	cancel   context.CancelFunc

	mu      sync.Mutex
	sid     string
	timeout time.Duration
}

// SID is the identifier the player gave the subscription.
func (s *Subscription) SID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sid
}

// Close ends the subscription.
func (s *Subscription) Close() error {
	if s.listener != nil {
		s.listener.mu.Lock()
		delete(s.listener.subscriptions, s.path)
		s.listener.mu.Unlock()
	}
	s.stop()
	return nil
}

func (s *Subscription) stop() {
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.unsubscribe(ctx)
}

// subscribe opens a new subscription and records the SID the player returns.
func (s *Subscription) subscribe(ctx context.Context) error {
	target, err := eventURL(s.Address, s.Service)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "SUBSCRIBE", target, nil)
	if err != nil {
		return fmt.Errorf("build SUBSCRIBE: %w", err)
	}
	req.Header.Set("CALLBACK", "<"+s.Callback+">")
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("TIMEOUT", timeoutHeader(DefaultSubscriptionTimeout))

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("subscribe to %s on %s: %w", s.Service.ControlPath, s.Address, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("subscribe to %s on %s: HTTP %s", s.Service.ControlPath, s.Address, resp.Status)
	}
	sid := resp.Header.Get("SID")
	if sid == "" {
		return fmt.Errorf("subscribe to %s on %s: no SID", s.Service.ControlPath, s.Address)
	}

	s.mu.Lock()
	s.sid = sid
	s.timeout = parseTimeoutHeader(resp.Header.Get("TIMEOUT"))
	s.mu.Unlock()
	return nil
}

// renew extends the subscription. A player that has forgotten it answers 412,
// which is the signal to subscribe again rather than to give up.
func (s *Subscription) renew(ctx context.Context) error {
	s.mu.Lock()
	sid := s.sid
	s.mu.Unlock()
	if sid == "" {
		return s.subscribe(ctx)
	}

	target, err := eventURL(s.Address, s.Service)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "SUBSCRIBE", target, nil)
	if err != nil {
		return fmt.Errorf("build renewal: %w", err)
	}
	req.Header.Set("SID", sid)
	req.Header.Set("TIMEOUT", timeoutHeader(DefaultSubscriptionTimeout))

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("renew %s on %s: %w", s.Service.ControlPath, s.Address, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusPreconditionFailed {
		s.mu.Lock()
		s.sid = ""
		s.mu.Unlock()
		return s.subscribe(ctx)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("renew %s on %s: HTTP %s", s.Service.ControlPath, s.Address, resp.Status)
	}
	s.mu.Lock()
	s.timeout = parseTimeoutHeader(resp.Header.Get("TIMEOUT"))
	s.mu.Unlock()
	return nil
}

func (s *Subscription) unsubscribe(ctx context.Context) {
	s.mu.Lock()
	sid := s.sid
	s.sid = ""
	s.mu.Unlock()
	if sid == "" {
		return
	}
	target, err := eventURL(s.Address, s.Service)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, "UNSUBSCRIBE", target, nil)
	if err != nil {
		return
	}
	req.Header.Set("SID", sid)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

// keepAlive renews the subscription until the context is cancelled. Renewal
// happens at half the granted timeout, so a single failure is not enough to
// lose the subscription.
func (s *Subscription) keepAlive(ctx context.Context) {
	for {
		s.mu.Lock()
		timeout := s.timeout
		s.mu.Unlock()
		if timeout <= 0 {
			timeout = DefaultSubscriptionTimeout
		}
		interval := max(timeout/2, minRenewInterval)

		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		if err := s.renew(ctx); err != nil && ctx.Err() == nil {
			// Nothing to do but try again at the next tick; the player may
			// simply be busy or briefly off the network.
			continue
		}
	}
}

func timeoutHeader(timeout time.Duration) string {
	return "Second-" + strconv.Itoa(int(timeout.Seconds()))
}

// parseTimeoutHeader reads "Second-3600". An infinite subscription, which
// Sonos does not grant, reads as the default.
func parseTimeoutHeader(value string) time.Duration {
	_, seconds, found := strings.Cut(strings.TrimSpace(value), "-")
	if !found {
		return DefaultSubscriptionTimeout
	}
	number, err := strconv.Atoi(seconds)
	if err != nil || number <= 0 {
		return DefaultSubscriptionTimeout
	}
	return time.Duration(number) * time.Second
}

// localAddrFor is the address this machine has on the route to a player. No
// packet is sent; the connection only asks the routing table which interface
// would be used.
func localAddrFor(address string) (string, error) {
	conn, err := net.Dial("udp", address)
	if err != nil {
		return "", fmt.Errorf("find local address for %s: %w", address, err)
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return "", fmt.Errorf("find local address for %s: %w", address, err)
	}
	return host, nil
}

// parseProperties reads the property set a NOTIFY carries.
func parseProperties(raw []byte) (map[string]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	properties := make(map[string]string)
	inProperty := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse event body: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			if element.Name.Local == "property" {
				inProperty = true
				continue
			}
			if !inProperty {
				continue
			}
			var value string
			if err := decoder.DecodeElement(&value, &element); err != nil {
				return nil, fmt.Errorf("parse event property %s: %w", element.Name.Local, err)
			}
			properties[element.Name.Local] = value
		case xml.EndElement:
			if element.Name.Local == "property" {
				inProperty = false
			}
		}
	}
	return properties, nil
}

// lastChange is the document AVTransport and RenderingControl wrap their
// changes in, one instance per transport - of which Sonos only ever uses 0.
type lastChange struct {
	Instances []struct {
		ID     string `xml:"val,attr"`
		Values []struct {
			XMLName xml.Name
			Val     string `xml:"val,attr"`
			Channel string `xml:"channel,attr"`
		} `xml:",any"`
	} `xml:"InstanceID"`
}

// parseLastChange flattens the LastChange property for instance 0. Values for
// a channel other than the master keep the channel in their key, so a stereo
// pair's per-side volumes do not overwrite the one that matters.
func parseLastChange(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var document lastChange
	if err := xml.Unmarshal([]byte(raw), &document); err != nil {
		return nil
	}
	values := make(map[string]string)
	for _, instance := range document.Instances {
		if instance.ID != "0" && instance.ID != "" {
			continue
		}
		for _, value := range instance.Values {
			key := value.XMLName.Local
			if value.Channel != "" && value.Channel != masterChannel {
				key += "/" + value.Channel
			}
			values[key] = value.Val
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// eventURL is where a service's subscriptions are made. It exists to keep the
// URL building in one place, and to fail loudly on a service with no event
// path rather than subscribing to the player's root.
func eventURL(address string, service Service) (string, error) {
	if service.EventPath == "" {
		return "", fmt.Errorf("service %s has no event path", service.Type)
	}
	return (&url.URL{Scheme: "http", Host: address, Path: service.EventPath}).String(), nil
}
