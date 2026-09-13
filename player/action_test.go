package player

import (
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
// SOAPACTION of each call it receives, so a test can tell which server -
// standing in for a player's own address, or its coordinator's - an action
// actually landed on.
type stubSOAP struct {
	mu      sync.Mutex
	actions []string
	srv     *httptest.Server
}

func newStubSOAP(t *testing.T) *stubSOAP {
	t.Helper()
	s := &stubSOAP{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("SOAPACTION")
		_, action, _ := strings.Cut(strings.Trim(header, `"`), "#")
		s.mu.Lock()
		s.actions = append(s.actions, action)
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

// newRoutingTestDevice wires a device with distinguishable own/coordinator
// servers, so a test can tell which one an action reached.
func newRoutingTestDevice(t *testing.T, own, coordinator *stubSOAP) *Device {
	t.Helper()
	d := NewDevice(exampleKnownDevice, func(string) (*sonos.Client, error) {
		return sonos.New(coordinator.address()), nil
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
