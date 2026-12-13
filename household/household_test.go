package household

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

const (
	kitchenID   = "RINCON_000A99999999901400"
	loungeID    = "RINCON_000A88888888801400"
	bedroomID   = "RINCON_000A77777777701400"
	satelliteID = "RINCON_000A66666666601400"

	kitchenAddr   = "192.0.2.60:1400"
	loungeAddr    = "192.0.2.61:1400"
	bedroomAddr   = "192.0.2.62:1400"
	satelliteAddr = "192.0.2.63:1400"
)

// testDIDL is the minimal DIDL-Lite document TrackMetadata() knows how to
// read, used to give events something to carry for Track.
const testDIDL = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item><dc:title>Test Track</dc:title><dc:creator>Test Artist</dc:creator></item></DIDL-Lite>`

// --- test doubles for the two network-facing interfaces ----------------

type subscribeCall struct {
	address string
	service sonos.Service
}

type fakeSubscription struct {
	mu     sync.Mutex
	closed bool
}

func (s *fakeSubscription) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *fakeSubscription) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type fakeSubscriber struct {
	mu    sync.Mutex
	calls []subscribeCall
	last  map[string]*fakeSubscription
}

func newFakeSubscriber() *fakeSubscriber {
	return &fakeSubscriber{last: make(map[string]*fakeSubscription)}
}

func (f *fakeSubscriber) Subscribe(ctx context.Context, address string, service sonos.Service) (subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, subscribeCall{address, service})
	sub := &fakeSubscription{}
	f.last[address+"|"+service.Type] = sub
	return sub, nil
}

func (f *fakeSubscriber) count(address string, service sonos.Service) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call.address == address && call.service.Type == service.Type {
			n++
		}
	}
	return n
}

func (f *fakeSubscriber) subscription(address string, service sonos.Service) *fakeSubscription {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last[address+"|"+service.Type]
}

type fakeReader struct {
	mu    sync.Mutex
	calls []string
	state *sonos.State
}

func (f *fakeReader) State(ctx context.Context, address string) (*sonos.State, error) {
	f.mu.Lock()
	f.calls = append(f.calls, address)
	state := f.state
	f.mu.Unlock()
	if state == nil {
		state = &sonos.State{}
	}
	return state, nil
}

func (f *fakeReader) count(address string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.calls {
		if a == address {
			n++
		}
	}
	return n
}

// newTestHousehold builds a Household wired to fakes, ready to drive
// directly - no Run, no network.
func newTestHousehold() (*Household, *fakeSubscriber, *fakeReader) {
	h := New(Options{TopologySettle: 20 * time.Millisecond})
	sub := newFakeSubscriber()
	reader := &fakeReader{}
	h.subscriber = sub
	h.reader = reader
	return h, sub, reader
}

func singlePlayerTopology(id, address, name string, bootSeq int) *sonos.Topology {
	return &sonos.Topology{
		Groups: []sonos.Group{{
			ID:          id + ":1",
			Coordinator: id,
			Members: []sonos.Member{
				{ID: id, ZoneName: name, Address: address, BootSeq: bootSeq},
			},
		}},
	}
}

// --- building the model from a topology read ----------------------------

func TestApplyTopologyBuildsPlayers(t *testing.T) {
	h, _, _ := newTestHousehold()
	topology := &sonos.Topology{
		Groups: []sonos.Group{
			{
				ID:          kitchenID + ":1",
				Coordinator: kitchenID,
				Members: []sonos.Member{
					{ID: kitchenID, ZoneName: "Kitchen", Address: kitchenAddr},
				},
			},
			{
				ID:          loungeID + ":1",
				Coordinator: loungeID,
				Members: []sonos.Member{
					{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
					{ID: satelliteID, ZoneName: "Lounge", Address: satelliteAddr, Invisible: true},
					{ID: bedroomID, ZoneName: "Bedroom", Address: bedroomAddr},
				},
			},
		},
	}

	changes := h.applyTopology(topology)
	added := 0
	for _, c := range changes {
		if c.Kind == PlayerAdded {
			added++
		}
	}
	if added != 3 {
		t.Fatalf("PlayerAdded changes = %d, want 3 (satellite excluded)", added)
	}

	players := h.Players()
	if len(players) != 3 {
		t.Fatalf("Players() = %d, want 3 (satellite must be excluded)", len(players))
	}

	bedroom, ok := h.Player(bedroomID)
	if !ok {
		t.Fatal("Bedroom not found")
	}
	if bedroom.GroupID != loungeID+":1" || bedroom.Coordinator != loungeID {
		t.Errorf("Bedroom group = %+v", bedroom)
	}

	// The satellite is still reachable directly by RINCON, just not listed
	// among the rooms.
	satellite, ok := h.Player(satelliteID)
	if !ok || !satellite.Invisible {
		t.Errorf("satellite = %+v, %v", satellite, ok)
	}
}

func TestRenameKeepsIdentity(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Snug", 1))
	for _, c := range changes {
		if c.Kind == PlayerAdded || c.Kind == PlayerRemoved {
			t.Fatalf("rename produced a %s change, want neither added nor removed", c.Kind)
		}
	}

	player, ok := h.Player(kitchenID)
	if !ok || player.Name != "Snug" {
		t.Errorf("player = %+v, %v", player, ok)
	}
	if len(h.Players()) != 1 {
		t.Fatalf("Players() = %d, want 1", len(h.Players()))
	}
}

func TestRegroupEmitsGroupingChanged(t *testing.T) {
	h, _, _ := newTestHousehold()
	joined := &sonos.Topology{Groups: []sonos.Group{{
		ID:          kitchenID + ":1",
		Coordinator: kitchenID,
		Members: []sonos.Member{
			{ID: kitchenID, ZoneName: "Kitchen", Address: kitchenAddr},
			{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
		},
	}}}
	h.applyTopology(joined)

	split := &sonos.Topology{Groups: []sonos.Group{
		{ID: kitchenID + ":2", Coordinator: kitchenID, Members: []sonos.Member{
			{ID: kitchenID, ZoneName: "Kitchen", Address: kitchenAddr},
		}},
		{ID: loungeID + ":2", Coordinator: loungeID, Members: []sonos.Member{
			{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
		}},
	}}
	changes := h.applyTopology(split)

	found := false
	for _, c := range changes {
		if c.Kind == GroupingChanged {
			found = true
		}
	}
	if !found {
		t.Fatalf("changes = %+v, want a GroupingChanged", changes)
	}
	if groups := h.Groups(); len(groups) != 2 {
		t.Fatalf("Groups() = %d, want 2", len(groups))
	}
}

// settleIntermediateXML and settleFinalXML are what a leave's two topology
// events report: an intermediate grouping, oddly ordered as GetZoneGroupState
// itself can be mid-transition, and then the settled one. Only the settled
// one should ever be visible.
const settleIntermediateXML = `<ZoneGroupState><ZoneGroups>
  <ZoneGroup Coordinator="RINCON_SETTLEB" ID="RINCON_SETTLEB:2">
    <ZoneGroupMember UUID="RINCON_SETTLEB" Location="http://192.0.2.71:1400/xml/device_description.xml" ZoneName="Lounge" BootSeq="1"/>
  </ZoneGroup>
  <ZoneGroup Coordinator="RINCON_SETTLEA" ID="RINCON_SETTLEA:1">
    <ZoneGroupMember UUID="RINCON_SETTLEA" Location="http://192.0.2.70:1400/xml/device_description.xml" ZoneName="Kitchen" BootSeq="1"/>
  </ZoneGroup>
</ZoneGroups></ZoneGroupState>`

const settleFinalXML = `<ZoneGroupState><ZoneGroups>
  <ZoneGroup Coordinator="RINCON_SETTLEA" ID="RINCON_SETTLEA:3">
    <ZoneGroupMember UUID="RINCON_SETTLEA" Location="http://192.0.2.70:1400/xml/device_description.xml" ZoneName="Kitchen" BootSeq="1"/>
  </ZoneGroup>
  <ZoneGroup Coordinator="RINCON_SETTLEB" ID="RINCON_SETTLEB:2">
    <ZoneGroupMember UUID="RINCON_SETTLEB" Location="http://192.0.2.71:1400/xml/device_description.xml" ZoneName="Lounge" BootSeq="1"/>
  </ZoneGroup>
</ZoneGroups></ZoneGroupState>`

func TestTwoEventLeaveSettlesOnFinalGrouping(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.opts.TopologySettle = 30 * time.Millisecond

	joined := &sonos.Topology{Groups: []sonos.Group{{
		ID:          "RINCON_SETTLEA:1",
		Coordinator: "RINCON_SETTLEA",
		Members: []sonos.Member{
			{ID: "RINCON_SETTLEA", ZoneName: "Kitchen", Address: "192.0.2.70:1400"},
			{ID: "RINCON_SETTLEB", ZoneName: "Lounge", Address: "192.0.2.71:1400"},
		},
	}}}
	h.applyTopology(joined)

	changesCh := make(chan Change, 8)
	h.OnChange(func(c Change) { changesCh <- c })

	intermediateEvent := &sonos.Event{Service: sonos.ZoneGroupTopology, Properties: map[string]string{"ZoneGroupState": settleIntermediateXML}}
	finalEvent := &sonos.Event{Service: sonos.ZoneGroupTopology, Properties: map[string]string{"ZoneGroupState": settleFinalXML}}

	if changes := h.applyEvent(intermediateEvent); changes != nil {
		t.Fatalf("intermediate topology event returned changes directly: %v, want nil (deferred)", changes)
	}
	if changes := h.applyEvent(finalEvent); changes != nil {
		t.Fatalf("final topology event returned changes directly: %v, want nil (deferred)", changes)
	}

	var got []Change
	deadline := time.After(2 * time.Second)
	quiet := time.NewTimer(200 * time.Millisecond)
	defer quiet.Stop()
collect:
	for {
		select {
		case c := <-changesCh:
			got = append(got, c)
			if !quiet.Stop() {
				<-quiet.C
			}
			quiet.Reset(200 * time.Millisecond)
		case <-quiet.C:
			break collect
		case <-deadline:
			t.Fatal("timed out waiting for the settled topology to be applied")
		}
	}

	groupingChanges := 0
	for _, c := range got {
		if c.Kind == GroupingChanged {
			groupingChanges++
		}
	}
	if groupingChanges != 1 {
		t.Fatalf("GroupingChanged emitted %d times, want 1 - the intermediate grouping must settle unseen", groupingChanges)
	}
	if groups := h.Groups(); len(groups) != 2 {
		t.Fatalf("Groups() = %d, want 2 (the final, settled grouping)", len(groups))
	}
}

// --- recovery ------------------------------------------------------------

func TestVanishedGoesOffline(t *testing.T) {
	h, sub, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	changes := h.applyTopology(&sonos.Topology{
		Vanished: []sonos.Vanished{{ID: kitchenID, ZoneName: "Kitchen", Reason: "powered off"}},
	})

	if len(changes) != 1 || changes[0].Kind != PlayerOffline {
		t.Fatalf("changes = %+v, want one PlayerOffline", changes)
	}
	player, ok := h.Player(kitchenID)
	if !ok {
		t.Fatal("player removed from the model, want it kept")
	}
	if player.Online || player.Vanished != "powered off" {
		t.Errorf("player = %+v", player)
	}
	kitchenAV := sub.subscription(kitchenAddr, sonos.AVTransport)
	if kitchenAV == nil || !kitchenAV.isClosed() {
		t.Error("AVTransport subscription was not closed when the player vanished")
	}
}

func TestVanishedComesBack(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	h.applyTopology(&sonos.Topology{
		Vanished: []sonos.Vanished{{ID: kitchenID, ZoneName: "Kitchen", Reason: "powered off"}},
	})

	beforeSubs := sub.count(kitchenAddr, sonos.AVTransport)
	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	found := false
	for _, c := range changes {
		if c.Kind == PlayerOnline {
			found = true
		}
	}
	if !found {
		t.Fatalf("changes = %+v, want PlayerOnline", changes)
	}
	if after := sub.count(kitchenAddr, sonos.AVTransport); after <= beforeSubs {
		t.Errorf("resubscribe did not happen: before=%d after=%d", beforeSubs, after)
	}
	if reader.count(kitchenAddr) == 0 {
		t.Error("no state re-read on return")
	}
	player, _ := h.Player(kitchenID)
	if !player.Online || player.Vanished != "" {
		t.Errorf("player = %+v", player)
	}
}

// A sweep applies the topology before it probes, so a player that comes back
// after being unplugged has its BootSeq change seen here while the model
// still has it marked unreachable. Resubscribing or re-reading it now would
// be a guaranteed timeout, and reporting a change would tell a consumer the
// player is back when it is not - see diffTopology's bootSeqChanged branch.
func TestBootSeqChangeWhileUnreachablePlansNothing(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	h.applyReachability(map[string]bool{kitchenID: false})

	beforeSubs := sub.count(kitchenAddr, sonos.AVTransport)
	beforeReads := reader.count(kitchenAddr)

	// The ordering guard: BootSeq changes while the player is still marked
	// unreachable.
	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 2))
	if len(changes) != 0 {
		t.Fatalf("changes = %+v, want none - the player is still unreachable", changes)
	}
	if got := sub.count(kitchenAddr, sonos.AVTransport); got != beforeSubs {
		t.Errorf("subscribe attempted for a player known unreachable: before=%d after=%d", beforeSubs, got)
	}
	if got := reader.count(kitchenAddr); got != beforeReads {
		t.Errorf("state read attempted for a player known unreachable: before=%d after=%d", beforeReads, got)
	}
	player, _ := h.Player(kitchenID)
	if player.Online {
		t.Errorf("player = %+v, want still offline", player)
	}
	if player.BootSeq != 2 {
		t.Errorf("BootSeq = %d, want 2 - the field still updates even though nothing is planned", player.BootSeq)
	}

	// The probe now finds it answering again - this is what actually brings
	// the resubscribe and reread, attached to the transition that says the
	// player is back, not to the earlier topology sweep.
	changes = h.applyReachability(map[string]bool{kitchenID: true})
	online := 0
	for _, c := range changes {
		if c.Kind == PlayerOnline {
			online++
		}
	}
	if online != 1 {
		t.Fatalf("changes = %+v, want exactly one PlayerOnline", changes)
	}
	if got := sub.count(kitchenAddr, sonos.AVTransport); got <= beforeSubs {
		t.Errorf("resubscribe did not happen on return: before=%d after=%d", beforeSubs, got)
	}
	if got := reader.count(kitchenAddr); got <= beforeReads {
		t.Errorf("no state re-read on return: before=%d after=%d", beforeReads, got)
	}
}

// A BootSeq change for a player that is online is the ordinary reboot case,
// and must behave exactly as before the ordering guard above was added.
func TestBootSeqChangeWhileOnlineStillResubscribesAndRereads(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	oldSub := sub.subscription(kitchenAddr, sonos.AVTransport)
	beforeSubs := sub.count(kitchenAddr, sonos.AVTransport)
	beforeReads := reader.count(kitchenAddr)

	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 2))

	updated := 0
	for _, c := range changes {
		if c.Kind == PlayerUpdated {
			updated++
		}
	}
	if updated != 1 {
		t.Fatalf("changes = %+v, want exactly one PlayerUpdated", changes)
	}
	if oldSub == nil || !oldSub.isClosed() {
		t.Error("old subscription was not closed after a reboot")
	}
	if got := sub.count(kitchenAddr, sonos.AVTransport); got <= beforeSubs {
		t.Errorf("resubscribe did not happen: before=%d after=%d", beforeSubs, got)
	}
	if got := reader.count(kitchenAddr); got <= beforeReads {
		t.Errorf("no state re-read after reboot: before=%d after=%d", beforeReads, got)
	}
}

func TestBootSeqChangeResubscribes(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	oldSub := sub.subscription(kitchenAddr, sonos.AVTransport)
	// The initial add already triggers its own read; only the change from
	// here on belongs to the reboot.
	before := reader.count(kitchenAddr)

	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 2))

	if oldSub == nil || !oldSub.isClosed() {
		t.Error("old subscription was not closed after a reboot")
	}
	if got := sub.count(kitchenAddr, sonos.AVTransport); got != 2 {
		t.Errorf("AVTransport subscribes = %d, want 2 (initial + after reboot)", got)
	}
	if got := reader.count(kitchenAddr); got != before+1 {
		t.Errorf("state reads = %d, want %d", got, before+1)
	}
	found := false
	for _, c := range changes {
		if c.Kind == PlayerUpdated {
			found = true
		}
	}
	if !found {
		t.Fatalf("changes = %+v, want PlayerUpdated", changes)
	}
}

func TestAddressChangeResubscribes(t *testing.T) {
	h, sub, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	const newAddr = "192.0.2.99:1400"
	h.applyTopology(singlePlayerTopology(kitchenID, newAddr, "Kitchen", 1))

	if sub.count(newAddr, sonos.AVTransport) == 0 {
		t.Error("no subscription made against the new address")
	}
	oldSub := sub.subscription(kitchenAddr, sonos.AVTransport)
	if oldSub == nil || !oldSub.isClosed() {
		t.Error("old subscription at the old address was not closed")
	}
	player, _ := h.Player(kitchenID)
	if player.Address != newAddr {
		t.Errorf("Address = %q, want %q", player.Address, newAddr)
	}
}

func TestPlayerRemovedWhenAbsent(t *testing.T) {
	h, _, _ := newTestHousehold()
	both := &sonos.Topology{Groups: []sonos.Group{
		{ID: kitchenID + ":1", Coordinator: kitchenID, Members: []sonos.Member{
			{ID: kitchenID, ZoneName: "Kitchen", Address: kitchenAddr},
		}},
		{ID: loungeID + ":1", Coordinator: loungeID, Members: []sonos.Member{
			{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
		}},
	}}
	h.applyTopology(both)

	onlyLounge := &sonos.Topology{Groups: []sonos.Group{
		{ID: loungeID + ":1", Coordinator: loungeID, Members: []sonos.Member{
			{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
		}},
	}}
	changes := h.applyTopology(onlyLounge)

	if len(changes) != 1 || changes[0].Kind != PlayerRemoved || changes[0].Player.ID != kitchenID {
		t.Fatalf("changes = %+v, want one PlayerRemoved for Kitchen", changes)
	}
	if _, ok := h.Player(kitchenID); ok {
		t.Error("removed player still found")
	}
	if len(h.Players()) != 1 {
		t.Errorf("Players() = %d, want 1", len(h.Players()))
	}
}

// --- reachability ----------------------------------------------------------

func TestUnreachablePlayerGoesOffline(t *testing.T) {
	h, sub, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	changes := h.applyReachability(map[string]bool{kitchenID: false})

	if len(changes) != 1 || changes[0].Kind != PlayerOffline {
		t.Fatalf("changes = %+v, want one PlayerOffline", changes)
	}
	player, ok := h.Player(kitchenID)
	if !ok {
		t.Fatal("player removed from the model, want it kept")
	}
	if player.Online || !player.Present || player.Reachable {
		t.Errorf("player = %+v, want Present but not Reachable or Online", player)
	}
	kitchenAV := sub.subscription(kitchenAddr, sonos.AVTransport)
	if kitchenAV == nil || !kitchenAV.isClosed() {
		t.Error("AVTransport subscription was not closed when the player stopped answering")
	}
}

// A player that stops answering but is still listed as present in the
// topology must not be brought back online just because the topology says so
// again - that is the exact failure a real unplug test turned up: presence
// lagged reality for the whole two minutes the speaker was unplugged, so
// presence on its own cannot be trusted to mean "still working". Only
// answering again is allowed to clear this.
func TestUnreachablePlayerNotResurrectedByTopology(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	h.applyReachability(map[string]bool{kitchenID: false})

	changes := h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	for _, c := range changes {
		if c.Kind == PlayerOnline {
			t.Fatalf("changes = %+v, want no PlayerOnline - topology presence alone must not resurrect an unreachable player", changes)
		}
	}
	player, _ := h.Player(kitchenID)
	if player.Online || !player.Present || player.Reachable {
		t.Errorf("player = %+v, want still present but unreachable", player)
	}
}

func TestReachablePlayerComesBackOnline(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	h.applyReachability(map[string]bool{kitchenID: false})

	beforeSubs := sub.count(kitchenAddr, sonos.AVTransport)
	beforeReads := reader.count(kitchenAddr)

	changes := h.applyReachability(map[string]bool{kitchenID: true})

	found := false
	for _, c := range changes {
		if c.Kind == PlayerOnline {
			found = true
		}
	}
	if !found {
		t.Fatalf("changes = %+v, want PlayerOnline", changes)
	}
	if after := sub.count(kitchenAddr, sonos.AVTransport); after <= beforeSubs {
		t.Errorf("resubscribe did not happen: before=%d after=%d", beforeSubs, after)
	}
	if reader.count(kitchenAddr) <= beforeReads {
		t.Error("no state re-read on return")
	}
	player, _ := h.Player(kitchenID)
	if !player.Online || !player.Present || !player.Reachable {
		t.Errorf("player = %+v", player)
	}
}

func TestUnreachablePlayerNotResubscribedOrReread(t *testing.T) {
	h, sub, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	beforeSubs := sub.count(kitchenAddr, sonos.AVTransport)
	beforeReads := reader.count(kitchenAddr)

	h.applyReachability(map[string]bool{kitchenID: false})

	if got := sub.count(kitchenAddr, sonos.AVTransport); got != beforeSubs {
		t.Errorf("subscribe attempted for a player known unreachable: before=%d after=%d", beforeSubs, got)
	}
	if got := reader.count(kitchenAddr); got != beforeReads {
		t.Errorf("state read attempted for a player known unreachable: before=%d after=%d", beforeReads, got)
	}
}

func TestTopologyHostMovesWhenHolderUnreachable(t *testing.T) {
	h, sub, _ := newTestHousehold()
	joined := &sonos.Topology{Groups: []sonos.Group{{
		ID:          kitchenID + ":1",
		Coordinator: kitchenID,
		Members: []sonos.Member{
			{ID: kitchenID, ZoneName: "Kitchen", Address: kitchenAddr},
			{ID: loungeID, ZoneName: "Lounge", Address: loungeAddr},
		},
	}}}
	h.applyTopology(joined)

	// loungeID sorts before kitchenID, so the initial election gives it the
	// household's one topology subscription.
	if sub.count(loungeAddr, sonos.ZoneGroupTopology) == 0 {
		t.Fatal("setup: lounge did not get the initial topology subscription")
	}
	oldSub := sub.subscription(loungeAddr, sonos.ZoneGroupTopology)

	h.applyReachability(map[string]bool{loungeID: false})

	if oldSub == nil || !oldSub.isClosed() {
		t.Error("old topology subscription was not closed when its holder went unreachable")
	}
	if sub.count(kitchenAddr, sonos.ZoneGroupTopology) == 0 {
		t.Error("topology subscription did not move to the remaining present and reachable player")
	}
}

func TestOnlineRequiresPresentAndReachable(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	// Present but unreachable.
	h.applyReachability(map[string]bool{kitchenID: false})
	player, _ := h.Player(kitchenID)
	if player.Online {
		t.Errorf("Online = true, want false (present but unreachable): %+v", player)
	}

	// Reachable again, then genuinely vanished - reachable but not present.
	h.applyReachability(map[string]bool{kitchenID: true})
	h.applyTopology(&sonos.Topology{
		Vanished: []sonos.Vanished{{ID: kitchenID, ZoneName: "Kitchen", Reason: "powered off"}},
	})
	player, _ = h.Player(kitchenID)
	if player.Online || player.Present {
		t.Errorf("Online = %v, Present = %v, want both false (vanished): %+v", player.Online, player.Present, player)
	}
	if !player.Reachable {
		t.Errorf("Reachable = false, want the value from before the vanish left untouched: %+v", player)
	}
}

// --- events ---------------------------------------------------------------

func TestAVTransportEventUpdatesTransportAndTrack(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	event := &sonos.Event{
		Address: kitchenAddr,
		Service: sonos.AVTransport,
		Seq:     0,
		Values: map[string]string{
			"TransportState":       "PLAYING",
			"CurrentTrackMetaData": testDIDL,
		},
	}
	changes := h.applyEvent(event)
	if len(changes) != 1 || changes[0].Kind != PlayerUpdated {
		t.Fatalf("changes = %+v, want one PlayerUpdated", changes)
	}

	player, _ := h.Player(kitchenID)
	if player.Transport.State != sonos.Playing {
		t.Errorf("Transport.State = %q", player.Transport.State)
	}
	if player.Track == nil || player.Track.Title != "Test Track" || player.Track.Artist != "Test Artist" {
		t.Errorf("Track = %+v", player.Track)
	}
}

func TestRenderingControlEventUpdatesVolumeAndMute(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	event := &sonos.Event{
		Address: kitchenAddr,
		Service: sonos.RenderingControl,
		Seq:     0,
		Values:  map[string]string{"Volume": "42", "Mute": "1"},
	}
	changes := h.applyEvent(event)
	if len(changes) != 1 || changes[0].Kind != PlayerUpdated {
		t.Fatalf("changes = %+v, want one PlayerUpdated", changes)
	}

	player, _ := h.Player(kitchenID)
	if player.Volume != 42 || !player.Muted {
		t.Errorf("player = %+v", player)
	}
}

func TestSeqGapTriggersReread(t *testing.T) {
	h, _, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	// The initial add already triggers its own read; only reads from here
	// on are what the events below cause.
	before := reader.count(kitchenAddr)
	reader.mu.Lock()
	reader.state = &sonos.State{Transport: sonos.Transport{State: sonos.Paused}, Volume: 7}
	reader.mu.Unlock()

	// Seq 0 is a fresh subscription, not a gap.
	first := &sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 0,
		Values: map[string]string{"TransportState": "PLAYING"}}
	h.applyEvent(first)
	if reader.count(kitchenAddr) != before {
		t.Fatal("seq 0 triggered a reread")
	}
	player, _ := h.Player(kitchenID)
	if player.Transport.State != sonos.Playing {
		t.Fatalf("Transport.State = %q after seq 0", player.Transport.State)
	}

	// Seq 2 skips 1: an event was missed.
	second := &sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 2,
		Values: map[string]string{"TransportState": "STOPPED"}}
	changes := h.applyEvent(second)
	if reader.count(kitchenAddr) != before+1 {
		t.Fatalf("seq gap did not trigger a reread: reads = %d, want %d", reader.count(kitchenAddr), before+1)
	}
	found := false
	for _, c := range changes {
		if c.Kind == PlayerUpdated {
			found = true
		}
	}
	if !found {
		t.Fatal("no PlayerUpdated from the reread")
	}

	player, _ = h.Player(kitchenID)
	// The gap event's own STOPPED must be discarded in favour of what the
	// re-read reported, not trusted as part of the picture.
	if player.Transport.State != sonos.Paused || player.Volume != 7 {
		t.Errorf("player = %+v, want the re-read's state, not the gap event's", player)
	}
}

// An event only ever carries values, never a diff, so a seq-0 event from a
// fresh subscription - the case a startup burst hits twice per player, once
// per service - must not be reported as a change when it carries exactly
// what the model already holds.
func TestEventWithUnchangedValuesEmitsNoChange(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 0,
		Values: map[string]string{"TransportState": "PLAYING"}})

	changes := h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 1,
		Values: map[string]string{"TransportState": "PLAYING"}})
	if len(changes) != 0 {
		t.Fatalf("changes = %+v, want none - the event carried nothing new", changes)
	}
}

// A field that repeats what the model already holds must not block a field
// alongside it that has actually moved - the event still reports exactly one
// PlayerUpdated.
func TestEventChangingOneFieldEmitsExactlyOnePlayerUpdated(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 0,
		Values: map[string]string{"TransportState": "PLAYING"}})

	// TransportState repeats what the model already holds; Volume is new.
	changes := h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 1,
		Values: map[string]string{"TransportState": "PLAYING", "Volume": "10"}})
	if len(changes) != 1 || changes[0].Kind != PlayerUpdated {
		t.Fatalf("changes = %+v, want exactly one PlayerUpdated", changes)
	}
	if changes[0].Player.Volume != 10 {
		t.Errorf("Volume = %d, want 10", changes[0].Player.Volume)
	}
}

// A re-read is the other place a value arrives without saying whether it is
// new, so it needs the same suppression as an event: nothing to report when
// the read finds the model already holds it, and one PlayerUpdated when it
// does not.
func TestRereadEmitsChangeOnlyWhenStateDiffers(t *testing.T) {
	h, _, reader := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
	h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 0,
		Values: map[string]string{"TransportState": "PLAYING"}})

	reader.mu.Lock()
	reader.state = &sonos.State{Transport: sonos.Transport{State: sonos.Playing}}
	reader.mu.Unlock()

	// Seq 5 skips ahead of the last seen seq (0): an event was missed,
	// triggering a reread. The reread reports exactly what the model already
	// holds.
	changes := h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 5,
		Values: map[string]string{"TransportState": "PLAYING"}})
	if len(changes) != 0 {
		t.Fatalf("changes = %+v, want none - the reread found nothing new", changes)
	}

	reader.mu.Lock()
	reader.state = &sonos.State{Transport: sonos.Transport{State: sonos.Paused}}
	reader.mu.Unlock()

	// Another gap, another reread - this time the state has actually moved.
	changes = h.applyEvent(&sonos.Event{Address: kitchenAddr, Service: sonos.AVTransport, Seq: 10,
		Values: map[string]string{"TransportState": "PLAYING"}})
	if len(changes) != 1 || changes[0].Kind != PlayerUpdated {
		t.Fatalf("changes = %+v, want one PlayerUpdated - the reread found the state had moved", changes)
	}
	player, _ := h.Player(kitchenID)
	if player.Transport.State != sonos.Paused {
		t.Errorf("Transport.State = %q, want %q from the reread", player.Transport.State, sonos.Paused)
	}
}

// --- snapshots and callbacks ----------------------------------------------

func TestSnapshotsAreCopies(t *testing.T) {
	h, _, _ := newTestHousehold()
	topology := singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1)
	topology.Groups[0].Members[0].Battery = &sonos.Battery{Percent: 80}
	h.applyTopology(topology)

	event := &sonos.Event{
		Address: kitchenAddr,
		Service: sonos.AVTransport,
		Values:  map[string]string{"CurrentTrackMetaData": testDIDL},
	}
	h.applyEvent(event)

	snapshot, ok := h.Player(kitchenID)
	if !ok {
		t.Fatal("player not found")
	}
	if snapshot.Battery == nil || snapshot.Track == nil {
		t.Fatal("snapshot missing battery or track needed to prove the copy is deep")
	}
	snapshot.Name = "Hacked"
	snapshot.Battery.Percent = 1
	snapshot.Track.Title = "Hacked"

	again, _ := h.Player(kitchenID)
	if again.Name == "Hacked" || again.Battery.Percent == 1 || again.Track.Title == "Hacked" {
		t.Errorf("mutating a returned snapshot changed the model: %+v", again)
	}
}

func TestOnChangeNotCalledWithLockHeld(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.OnChange(func(Change) {
		// If emit ran under h.mu, this call would deadlock against it.
		h.Players()
	})

	done := make(chan struct{})
	go func() {
		h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("OnChange callback deadlocked calling back into the model")
	}
}

// A source change arrives on the event stream as AVTransportURI, so switching
// a player to a station must not wait for the next sweep to be visible.
func TestEventUpdatesSource(t *testing.T) {
	h, _, _ := newTestHousehold()
	h.applyTopology(singlePlayerTopology(kitchenID, kitchenAddr, "Kitchen", 1))

	event := &sonos.Event{
		Address: kitchenAddr,
		Service: sonos.AVTransport,
		Seq:     0,
		Values:  map[string]string{"AVTransportURI": "x-sonosapi-stream:s12345?sid=254"},
	}
	changes := h.applyEvent(event)
	if len(changes) != 1 || changes[0].Kind != PlayerUpdated {
		t.Fatalf("changes = %+v, want one PlayerUpdated", changes)
	}
	player, _ := h.Player(kitchenID)
	if got := player.Media.Source(); got != sonos.SourceRadio {
		t.Errorf("Source() = %q, want %q", got, sonos.SourceRadio)
	}
}
