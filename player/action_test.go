package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v1/clients"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

// stubSOAP answers every action with a bare success envelope and records the
// SOAPACTION and body of each call it receives, so a test can tell which
// server - standing in for a player's own address, or its coordinator's - an
// action actually landed on, and check an argument on the wire when the
// action name alone is not enough (see bodyContaining).
type stubSOAP struct {
	mu      sync.Mutex
	actions []string
	bodies  []string
	srv     *httptest.Server
}

func newStubSOAP(t *testing.T) *stubSOAP {
	t.Helper()
	s := &stubSOAP{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("SOAPACTION")
		_, action, _ := strings.Cut(strings.Trim(header, `"`), "#")
		var body bytes.Buffer
		body.ReadFrom(r.Body)
		s.mu.Lock()
		s.actions = append(s.actions, action)
		s.bodies = append(s.bodies, body.String())
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<s:Body><u:%sResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"></u:%sResponse></s:Body></s:Envelope>`,
			action, action)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stubSOAP) address() string { return strings.TrimPrefix(s.srv.URL, "http://") }

func (s *stubSOAP) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.actions...)
}

func (s *stubSOAP) called(action string) bool {
	for _, a := range s.calls() {
		if a == action {
			return true
		}
	}
	return false
}

// bodyContaining reports whether some call to action carried substr in its
// request body - used to check an argument value, e.g. the coordinator's
// RINCON inside a x-rincon-queue: URI, when the action name alone does not
// say enough.
func (s *stubSOAP) bodyContaining(action, substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.actions {
		if a == action && strings.Contains(s.bodies[i], substr) {
			return true
		}
	}
	return false
}

// testCoordinatorRINCON is the coordinator RINCON handed back alongside the
// coordinator client in tests - a fictional address, never dialed, since
// PlayItem's queue path only needs it to build an x-rincon-queue: URI.
const testCoordinatorRINCON = "RINCON_000ACOORD001400"

// newRoutingTestDevice wires a device with distinguishable own/coordinator
// servers, so a test can tell which one an action reached.
func newRoutingTestDevice(t *testing.T, own, coordinator *stubSOAP) *Device {
	t.Helper()
	d := NewDevice(exampleKnownDevice, func(string) (*sonos.Client, string, error) {
		return sonos.New(coordinator.address()), testCoordinatorRINCON, nil
	}, noRoom, nil)
	d.log = testLog()
	d.address = own.address()
	d.dev.Online.Online.Set(true)
	return d
}

// Level and mute are per-player: they must go to the player's own address,
// never the coordinator's, even while grouped.
func TestActionRoutesLevelAndMutedToOwnPlayer(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)

	req := &clientsapi.ActionRequest{ServiceId: "volume", Values: []*clientsapi.Value{
		{Id: "level", Int: &clientsapi.IntValue{Value: 50}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(level): %v", err)
	}
	if !own.called("SetVolume") {
		t.Errorf("own calls = %v, want SetVolume", own.calls())
	}
	if len(coordinator.calls()) != 0 {
		t.Errorf("coordinator calls = %v, want none - level is per-player", coordinator.calls())
	}

	req = &clientsapi.ActionRequest{ServiceId: "volume", Values: []*clientsapi.Value{
		{Id: "muted", Bool: &clientsapi.BoolValue{Value: true}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(muted): %v", err)
	}
	if !own.called("SetMute") {
		t.Errorf("own calls = %v, want SetMute", own.calls())
	}
}

// group_level and group_muted move a whole group at once, which only the
// coordinator can do - GroupRenderingControl on a member answers 800.
func TestActionRoutesGroupVolumeToCoordinator(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)

	req := &clientsapi.ActionRequest{ServiceId: "volume", Values: []*clientsapi.Value{
		{Id: "group_level", Int: &clientsapi.IntValue{Value: 30}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(group_level): %v", err)
	}
	if !coordinator.called("SetGroupVolume") {
		t.Errorf("coordinator calls = %v, want SetGroupVolume", coordinator.calls())
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - group volume goes to the coordinator", own.calls())
	}

	req = &clientsapi.ActionRequest{ServiceId: "volume", Values: []*clientsapi.Value{
		{Id: "group_muted", Bool: &clientsapi.BoolValue{Value: true}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(group_muted): %v", err)
	}
	if !coordinator.called("SetGroupMute") {
		t.Errorf("coordinator calls = %v, want SetGroupMute", coordinator.calls())
	}
}

// Every transport action goes to the coordinator - a member accepts the call
// and does nothing useful with it.
func TestActionRoutesPlaybackToCoordinator(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)

	for _, tc := range []struct {
		state, wantAction string
	}{
		{statePlaying, "Play"},
		{statePaused, "Pause"},
		{stateStopped, "Stop"},
	} {
		req := &clientsapi.ActionRequest{ServiceId: "playback", Values: []*clientsapi.Value{
			{Id: "state", Enum: &clientsapi.EnumValue{Value: tc.state}},
		}}
		if err := d.dev.HandleAction(req, nil); err != nil {
			t.Fatalf("HandleAction(state=%s): %v", tc.state, err)
		}
		if !coordinator.called(tc.wantAction) {
			t.Errorf("state=%s: coordinator calls = %v, want %s", tc.state, coordinator.calls(), tc.wantAction)
		}
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - transport goes to the coordinator", own.calls())
	}

	for _, tc := range []struct {
		attr, wantAction string
	}{
		{"next", "Next"},
		{"previous", "Previous"},
	} {
		req := &clientsapi.ActionRequest{ServiceId: "playback", Values: []*clientsapi.Value{
			{Id: tc.attr, Bool: &clientsapi.BoolValue{Value: true}},
		}}
		if err := d.dev.HandleAction(req, nil); err != nil {
			t.Fatalf("HandleAction(%s): %v", tc.attr, err)
		}
		if !coordinator.called(tc.wantAction) {
			t.Errorf("%s: coordinator calls = %v, want %s", tc.attr, coordinator.calls(), tc.wantAction)
		}
	}
}

// "transitioning" is something a player reports, not something a caller can
// ask it to become.
func TestSetStateRefusesTransitioning(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)
	if err := d.setState(context.Background(), stateTransitioning); err == nil {
		t.Fatal("want an error for writing \"transitioning\" directly")
	}
	if len(coordinator.calls()) != 0 {
		t.Errorf("no network call should have been made: %v", coordinator.calls())
	}
}

func TestSetStateUnknownValue(t *testing.T) {
	d := newRoutingTestDevice(t, newStubSOAP(t), newStubSOAP(t))
	if err := d.setState(context.Background(), "sideways"); err == nil {
		t.Fatal("want an error for an unrecognised state")
	}
}

// Leaving a group is per-player - it goes to the address that is leaving,
// not to whoever currently coordinates it.
func TestSetGroupStandaloneLeavesOwnGroup(t *testing.T) {
	own := newStubSOAP(t)
	d := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	d.log = testLog()
	d.address = own.address()

	if err := d.setGroup(context.Background(), standalone); err != nil {
		t.Fatalf("setGroup(standalone): %v", err)
	}
	if !own.called("BecomeCoordinatorOfStandaloneGroup") {
		t.Errorf("calls = %v, want BecomeCoordinatorOfStandaloneGroup on the player's own address", own.calls())
	}
}

// The target room has to resolve before anything is sent over the network -
// a name nobody currently has must fail cleanly, not by mangling a URI.
func TestSetGroupUnknownRoomMakesNoNetworkCall(t *testing.T) {
	own := newStubSOAP(t)
	d := NewDevice(exampleKnownDevice, noCoordinator, func(string) (*sonos.Client, error) {
		return nil, errors.New("no player named that")
	}, nil)
	d.log = testLog()
	d.address = own.address()

	if err := d.setGroup(context.Background(), "Nonexistent"); err == nil {
		t.Fatal("want an error when the target room cannot be resolved")
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - resolution failed before any request was sent", own.calls())
	}
}

// An action on an offline player must fail with a plain message, not time out
// against an address nothing is answering on.
func TestActionRefusesWhenOffline(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice) // starts offline; ownClient points nowhere reachable

	req := &clientsapi.ActionRequest{ServiceId: "volume", Values: []*clientsapi.Value{
		{Id: "level", Int: &clientsapi.IntValue{Value: 50}},
	}}
	err := d.dev.HandleAction(req, nil)
	if err == nil {
		t.Fatal("want an error for an action on an offline device")
	}
	if !strings.Contains(err.Error(), "offline") {
		t.Errorf("error = %v, want it to say the player is offline", err)
	}
}

func TestActionRouterUnknownAttribute(t *testing.T) {
	router := actionRouter{}
	err := router.handle(context.Background(), &clientsapi.ActionRequest{
		ServiceId: "volume", Values: []*clientsapi.Value{{Id: "nope"}},
	})
	if err == nil {
		t.Fatal("want an error for an unknown attribute")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("error should name the attribute: %v", err)
	}
}

func TestActionRouterNoValues(t *testing.T) {
	err := actionRouter{}.handle(context.Background(), &clientsapi.ActionRequest{ServiceId: "volume"})
	if err == nil {
		t.Fatal("want an error for an action with no values")
	}
}

// 701 means "nothing to skip to" - a stopped queue or a line-in - which is a
// different problem from the speaker not answering at all.
func TestDescribeActionError(t *testing.T) {
	got := describeActionError(sonos.ErrTransitionNotAvailable)
	if got == nil || !strings.Contains(got.Error(), "nothing to skip") {
		t.Errorf("describeActionError(ErrTransitionNotAvailable) = %v", got)
	}

	got = describeActionError(sonos.ErrNotCoordinator)
	if got == nil || !strings.Contains(got.Error(), "coordinator") {
		t.Errorf("describeActionError(ErrNotCoordinator) = %v", got)
	}

	other := errors.New("something else")
	if got := describeActionError(other); !errors.Is(got, other) {
		t.Errorf("unrelated error was rewritten to %v", got)
	}
	if describeActionError(nil) != nil {
		t.Error("nil must stay nil")
	}
}

// A favourite that plays directly (a radio station) goes to the coordinator,
// never the player itself - the same rule every other transport action
// follows.
func TestActionRoutesFavouritePlayToCoordinator(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)
	d.applyLibrary([]sonos.Item{
		{ID: "FV:2/0", Title: "Kitchen Radio", Class: "object.item.audioItem.audioBroadcast", URI: "x-sonosapi-stream:s1"},
	}, nil)

	req := &clientsapi.ActionRequest{ServiceId: "favourites", Values: []*clientsapi.Value{
		{Id: "play", Enum: &clientsapi.EnumValue{Value: "Kitchen Radio"}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(favourites play): %v", err)
	}
	if !coordinator.called("SetAVTransportURI") || !coordinator.called("Play") {
		t.Errorf("coordinator calls = %v, want SetAVTransportURI and Play", coordinator.calls())
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - favourites play goes to the coordinator", own.calls())
	}
}

// A playlist plays through the queue, and the queue URI SetAVTransportURI is
// pointed at must carry the coordinator's own RINCON - coordinatorFor hands
// it over for exactly this, rather than PlayItem having to ask for it again.
func TestActionRoutesPlaylistPlayToCoordinatorQueueURI(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)
	d.applyLibrary(nil, []sonos.Item{
		{ID: "SQ:1", Title: "Dinner Party", Class: "object.container.playlistContainer", URI: "file:///jffs/settings/savedqueues.rsq#1"},
	})

	req := &clientsapi.ActionRequest{ServiceId: "playlists", Values: []*clientsapi.Value{
		{Id: "play", Enum: &clientsapi.EnumValue{Value: "Dinner Party"}},
	}}
	if err := d.dev.HandleAction(req, nil); err != nil {
		t.Fatalf("HandleAction(playlists play): %v", err)
	}
	if !coordinator.called("RemoveAllTracksFromQueue") || !coordinator.called("AddURIToQueue") {
		t.Fatalf("coordinator calls = %v, want the queue path", coordinator.calls())
	}
	if !coordinator.bodyContaining("SetAVTransportURI", "x-rincon-queue:"+testCoordinatorRINCON+"#0") {
		t.Errorf("SetAVTransportURI did not carry the coordinator's own RINCON in the queue URI")
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - playlist play goes to the coordinator", own.calls())
	}
}

// A title no longer in the last-published list must be refused with a
// message that says so, not the generic "no attribute" a stale enum write
// would otherwise produce - and must reach the network nowhere.
func TestActionRefusesUnknownFavouriteTitle(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)
	d.applyLibrary([]sonos.Item{
		{ID: "FV:2/0", Title: "Kitchen Radio", URI: "x-sonosapi-stream:s1"},
	}, nil)

	req := &clientsapi.ActionRequest{ServiceId: "favourites", Values: []*clientsapi.Value{
		{Id: "play", Enum: &clientsapi.EnumValue{Value: "Not A Favourite"}},
	}}
	err := d.dev.HandleAction(req, nil)
	if err == nil {
		t.Fatal("want an error for a title that is not in the current favourites list")
	}
	if !strings.Contains(err.Error(), "Not A Favourite") {
		t.Errorf("error = %v, want it to name the unknown title", err)
	}
	if len(coordinator.calls()) != 0 || len(own.calls()) != 0 {
		t.Errorf("calls = coordinator %v, own %v, want none - refused before any network call",
			coordinator.calls(), own.calls())
	}
}
