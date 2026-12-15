package sonos

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// transportEvent is the shape an AVTransport NOTIFY takes: one LastChange
// property holding an escaped document of everything that moved.
const transportEvent = `<?xml version="1.0"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property><LastChange>&lt;Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/" xmlns:r="urn:schemas-rinconnetworks-com:metadata-1-0/"&gt;&lt;InstanceID val="0"&gt;&lt;TransportState val="PLAYING"/&gt;&lt;CurrentPlayMode val="NORMAL"/&gt;&lt;CurrentTrack val="3"/&gt;&lt;CurrentTrackDuration val="0:04:55"/&gt;&lt;CurrentTrackMetaData val="&amp;lt;DIDL-Lite xmlns:dc=&amp;quot;http://purl.org/dc/elements/1.1/&amp;quot; xmlns:upnp=&amp;quot;urn:schemas-upnp-org:metadata-1-0/upnp/&amp;quot; xmlns=&amp;quot;urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/&amp;quot;&amp;gt;&amp;lt;item&amp;gt;&amp;lt;dc:title&amp;gt;Blue Monday&amp;lt;/dc:title&amp;gt;&amp;lt;dc:creator&amp;gt;New Order&amp;lt;/dc:creator&amp;gt;&amp;lt;/item&amp;gt;&amp;lt;/DIDL-Lite&amp;gt;"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property>
</e:propertyset>`

// renderingEvent carries per-channel values, of which only the master is the
// room's volume.
const renderingEvent = `<?xml version="1.0"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property><LastChange>&lt;Event xmlns="urn:schemas-upnp-org:metadata-1-0/RCS/"&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="Master" val="36"/&gt;&lt;Volume channel="LF" val="100"/&gt;&lt;Volume channel="RF" val="100"/&gt;&lt;Mute channel="Master" val="1"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property>
</e:propertyset>`

func TestParsePropertiesAndLastChange(t *testing.T) {
	properties, err := parseProperties([]byte(transportEvent))
	if err != nil {
		t.Fatalf("parseProperties: %v", err)
	}
	if _, ok := properties["LastChange"]; !ok {
		t.Fatalf("properties = %v", properties)
	}

	values := parseLastChange(properties["LastChange"])
	if values["TransportState"] != "PLAYING" {
		t.Errorf("TransportState = %q", values["TransportState"])
	}
	if values["CurrentTrack"] != "3" || values["CurrentTrackDuration"] != "0:04:55" {
		t.Errorf("values = %v", values)
	}
}

// A stereo pair reports LF and RF alongside the master, and the master is the
// one a room's volume means.
func TestParseLastChangeKeepsChannelsApart(t *testing.T) {
	properties, err := parseProperties([]byte(renderingEvent))
	if err != nil {
		t.Fatalf("parseProperties: %v", err)
	}
	event := &Event{Address: "192.0.2.10:1400", Values: parseLastChange(properties["LastChange"])}

	volume, ok := event.Volume()
	if !ok || volume != 36 {
		t.Errorf("Volume() = %d, %v", volume, ok)
	}
	if event.Values["Volume/LF"] != "100" {
		t.Errorf("Volume/LF = %q", event.Values["Volume/LF"])
	}
	muted, ok := event.Muted()
	if !ok || !muted {
		t.Errorf("Muted() = %v, %v", muted, ok)
	}
}

func TestEventTrackMetadata(t *testing.T) {
	properties, err := parseProperties([]byte(transportEvent))
	if err != nil {
		t.Fatalf("parseProperties: %v", err)
	}
	event := &Event{Address: "192.0.2.10:1400", Values: parseLastChange(properties["LastChange"])}

	state, ok := event.TransportState()
	if !ok || state != Playing {
		t.Errorf("TransportState() = %q, %v", state, ok)
	}
	// The metadata is escaped twice over: once into LastChange, once into
	// the val attribute.
	metadata, ok := event.TrackMetadata()
	if !ok {
		t.Fatal("TrackMetadata: not found")
	}
	if metadata.Title != "Blue Monday" || metadata.Artist != "New Order" {
		t.Errorf("metadata = %+v", metadata)
	}
}

// A topology event carries the whole household document, so a grouping change
// needs no follow-up read.
func TestEventTopology(t *testing.T) {
	escaped := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(topologyXML)
	body := `<?xml version="1.0"?><e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">` +
		`<e:property><ZoneGroupState>` + escaped + `</ZoneGroupState></e:property>` +
		`<e:property><ThirdPartyMediaServersX></ThirdPartyMediaServersX></e:property>` +
		`</e:propertyset>`

	properties, err := parseProperties([]byte(body))
	if err != nil {
		t.Fatalf("parseProperties: %v", err)
	}
	event := &Event{Properties: properties}
	topology, ok := event.Topology()
	if !ok {
		t.Fatal("Topology: not found")
	}
	if len(topology.Groups) != 3 {
		t.Errorf("groups = %d, want 3", len(topology.Groups))
	}
}

func TestParseTimeoutHeader(t *testing.T) {
	if got := parseTimeoutHeader("Second-3600"); got != time.Hour {
		t.Errorf("Second-3600 = %v", got)
	}
	// Anything a player will not commit to falls back to the default rather
	// than to zero, which would renew forever.
	if got := parseTimeoutHeader("infinite"); got != DefaultSubscriptionTimeout {
		t.Errorf("infinite = %v", got)
	}
	if got := parseTimeoutHeader(""); got != DefaultSubscriptionTimeout {
		t.Errorf("empty = %v", got)
	}
}

// fakePlayer answers SUBSCRIBE and UNSUBSCRIBE, and can push a NOTIFY back to
// whatever callback it was given.
type fakePlayer struct {
	server *httptest.Server

	mu           sync.Mutex
	callback     string
	sid          string
	subscribes   int
	unsubscribes int
	renewals     int
	// forgetSID makes the next renewal fail the way a rebooted player does.
	forgetSID bool
}

func newFakePlayer(t *testing.T) *fakePlayer {
	t.Helper()
	player := &fakePlayer{sid: "uuid:test-subscription"}
	player.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		player.mu.Lock()
		defer player.mu.Unlock()
		switch r.Method {
		case "SUBSCRIBE":
			if sid := r.Header.Get("SID"); sid != "" {
				player.renewals++
				if player.forgetSID {
					player.forgetSID = false
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				w.Header().Set("SID", sid)
				w.Header().Set("TIMEOUT", "Second-3600")
				w.WriteHeader(http.StatusOK)
				return
			}
			player.subscribes++
			player.callback = strings.Trim(r.Header.Get("CALLBACK"), "<>")
			w.Header().Set("SID", player.sid)
			w.Header().Set("TIMEOUT", "Second-3600")
			w.WriteHeader(http.StatusOK)
		case "UNSUBSCRIBE":
			player.unsubscribes++
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(player.server.Close)
	return player
}

func (p *fakePlayer) address() string {
	return strings.TrimPrefix(p.server.URL, "http://")
}

// notify pushes an event the way a player does.
func (p *fakePlayer) notify(t *testing.T, seq string, body string) {
	t.Helper()
	p.mu.Lock()
	callback, sid := p.callback, p.sid
	p.mu.Unlock()
	if callback == "" {
		t.Fatal("player was given no callback")
	}

	req, err := http.NewRequest("NOTIFY", callback, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("build NOTIFY: %v", err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("NTS", "upnp:propchange")
	req.Header.Set("SID", sid)
	req.Header.Set("SEQ", seq)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send NOTIFY: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("NOTIFY: HTTP %s", resp.Status)
	}
}

func TestListenerReceivesEvents(t *testing.T) {
	player := newFakePlayer(t)

	events := make(chan *Event, 4)
	listener := NewListener(func(event *Event) { events <- event })
	if err := listener.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer listener.Close()

	subscription, err := listener.Subscribe(context.Background(), player.address(), AVTransport)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if subscription.SID() != "uuid:test-subscription" {
		t.Errorf("SID = %q", subscription.SID())
	}

	player.notify(t, "0", transportEvent)
	select {
	case event := <-events:
		if event.Address != player.address() {
			t.Errorf("Address = %q", event.Address)
		}
		if event.Service.Type != AVTransport.Type {
			t.Errorf("Service = %q", event.Service.Type)
		}
		if state, ok := event.TransportState(); !ok || state != Playing {
			t.Errorf("TransportState() = %q, %v", state, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event arrived")
	}

	// The sequence number is what tells a bridge it has missed something.
	player.notify(t, "7", renderingEvent)
	select {
	case event := <-events:
		if event.Seq != 7 {
			t.Errorf("Seq = %d, want 7", event.Seq)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no second event arrived")
	}
}

// Closing must unsubscribe. A player holds a dead subscription for its full
// timeout otherwise, retrying a callback nobody is listening on.
func TestListenerCloseUnsubscribes(t *testing.T) {
	player := newFakePlayer(t)

	listener := NewListener(nil)
	if err := listener.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := listener.Subscribe(context.Background(), player.address(), RenderingControl); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	player.mu.Lock()
	defer player.mu.Unlock()
	if player.unsubscribes != 1 {
		t.Errorf("unsubscribes = %d, want 1", player.unsubscribes)
	}
}

// A player that has rebooted answers a renewal with 412, and the subscription
// has to be established afresh rather than left silently dead.
func TestRenewAfterPlayerForgets(t *testing.T) {
	player := newFakePlayer(t)

	listener := NewListener(nil)
	if err := listener.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer listener.Close()

	subscription, err := listener.Subscribe(context.Background(), player.address(), AVTransport)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	player.mu.Lock()
	player.forgetSID = true
	player.mu.Unlock()

	if err := subscription.renew(context.Background()); err != nil {
		t.Fatalf("renew: %v", err)
	}

	player.mu.Lock()
	defer player.mu.Unlock()
	if player.renewals != 1 {
		t.Errorf("renewals = %d, want 1", player.renewals)
	}
	// Once for the original subscription, once after the 412.
	if player.subscribes != 2 {
		t.Errorf("subscribes = %d, want 2", player.subscribes)
	}
}

// A NOTIFY for a subscription that has been closed must be refused, not
// dispatched to a handler that no longer expects it.
func TestNotifyForUnknownSubscription(t *testing.T) {
	listener := NewListener(func(*Event) { t.Error("handler called for unknown subscription") })
	if err := listener.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer listener.Close()

	url := "http://127.0.0.1:" + strconv.Itoa(listener.Port()) + "/notify/999"
	req, err := http.NewRequest("NOTIFY", url, strings.NewReader(transportEvent))
	if err != nil {
		t.Fatalf("build NOTIFY: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send NOTIFY: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("status = %s, want 412", resp.Status)
	}
}

// A source change arrives as AVTransportURI on the event stream, so a switch
// to a station or a line-in does not have to wait for the next full read.
func TestEventSource(t *testing.T) {
	cases := []struct {
		uri  string
		want Source
	}{
		{"x-rincon-queue:RINCON_000AKITCHEN01400#0", SourceQueue},
		{"x-sonosapi-stream:s12345?sid=254", SourceRadio},
		{"x-sonos-htastream:RINCON_000AKITCHEN01400:spdif", SourceTV},
	}
	for _, c := range cases {
		event := &Event{Values: map[string]string{"AVTransportURI": c.uri}}
		uri, ok := event.TransportURI()
		if !ok || uri != c.uri {
			t.Errorf("TransportURI() = %q, %v", uri, ok)
		}
		source, ok := event.Source()
		if !ok || source != c.want {
			t.Errorf("Source(%q) = %q, %v; want %q", c.uri, source, ok, c.want)
		}
	}
}

// An event that says nothing about the transport URI has not changed it, which
// is not the same as having switched to nothing.
func TestEventSourceAbsent(t *testing.T) {
	event := &Event{Values: map[string]string{"TransportState": "PLAYING"}}
	if _, ok := event.TransportURI(); ok {
		t.Error("TransportURI() reported a change the event does not carry")
	}
	if _, ok := event.Source(); ok {
		t.Error("Source() reported a change the event does not carry")
	}
}

func TestListenerStartOnFixedPort(t *testing.T) {
	probe, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	listener := NewListener(func(*Event) {})
	if err := listener.StartOn(port); err != nil {
		t.Fatalf("StartOn(%d): %v", port, err)
	}
	defer listener.Close()
	if got := listener.Port(); got != port {
		t.Fatalf("Port() = %d, want %d", got, port)
	}

	// A second listener on the same port fails, naming it.
	other := NewListener(func(*Event) {})
	err = other.StartOn(port)
	if err == nil {
		other.Close()
		t.Fatal("second StartOn: want error")
	}
	if !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("error %q does not name port %d", err, port)
	}
}
