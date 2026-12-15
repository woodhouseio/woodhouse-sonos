package player

import (
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/woodhouseio/woodhouse-sonos/household"
)

// newTestManager builds a Manager wired to a real bridge, which is safe to
// do hermetically: bridges.NewBridge and AddDevice never touch the network -
// only Run (never called here) dials the server address.
func newTestManager(t *testing.T) *Manager {
	t.Helper()
	store := newMemStore()
	bridge := bridges.NewBridge(bridges.BridgeConfig{
		ClientConfig: clients.ClientConfig{
			Store:      store,
			ServerAddr: "192.0.2.1:12345", // TEST-NET-1; never dialed in this test
			ClientID:   "test",
		},
	})
	m := NewManager(bridge, store, nil, 0, 0)
	m.log = testLog()
	return m
}

func TestGroupOptionsStandaloneAndCoordinator(t *testing.T) {
	kitchen := household.Player{ID: "RINCON_KITCHEN", Name: "Kitchen", GroupID: "g1", Coordinator: "RINCON_KITCHEN"}
	lounge := household.Player{ID: "RINCON_LOUNGE", Name: "Lounge", GroupID: "g1", Coordinator: "RINCON_KITCHEN"}
	study := household.Player{ID: "RINCON_STUDY", Name: "Study", GroupID: "g2", Coordinator: "RINCON_STUDY"}
	all := []household.Player{kitchen, lounge, study}

	// Kitchen coordinates a group of two, so its own name has to be one of
	// its options - it is the value groupValue reports back for it.
	got := groupOptions(kitchen, all, 2)
	want := []string{standalone, "Kitchen", "Lounge", "Study"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groupOptions(kitchen, size 2) = %v, want %v", got, want)
	}

	// Lounge is a member, not the coordinator: its own room is still never
	// offered, same as a standalone player's.
	got = groupOptions(lounge, all, 2)
	want = []string{standalone, "Kitchen", "Study"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groupOptions(lounge, size 2) = %v, want %v", got, want)
	}

	// Study coordinates a group of one - standalone - so its own name is not
	// offered: joining yourself makes no sense.
	got = groupOptions(study, all, 1)
	want = []string{standalone, "Kitchen", "Lounge"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groupOptions(study, size 1) = %v, want %v", got, want)
	}
}

// Two rooms sharing a name is unusual, but the enum's options must never
// repeat a value.
func TestGroupOptionsDeduplicatesNames(t *testing.T) {
	a := household.Player{ID: "RINCON_A", Name: "Study", GroupID: "g1", Coordinator: "RINCON_A"}
	b := household.Player{ID: "RINCON_B", Name: "Study", GroupID: "g2", Coordinator: "RINCON_B"}
	c := household.Player{ID: "RINCON_C", Name: "Kitchen", GroupID: "g3", Coordinator: "RINCON_C"}

	got := groupOptions(c, []household.Player{a, b, c}, 1)
	want := []string{standalone, "Study"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groupOptions = %v, want %v", got, want)
	}
}

func TestGroupValue(t *testing.T) {
	kitchen := household.Player{ID: "RINCON_KITCHEN", Name: "Kitchen", Coordinator: "RINCON_KITCHEN"}
	lounge := household.Player{ID: "RINCON_LOUNGE", Name: "Lounge", Coordinator: "RINCON_KITCHEN"}
	byID := map[string]household.Player{kitchen.ID: kitchen, lounge.ID: lounge}

	// The coordinator of a multi-member group reads as its own name, not
	// standalone - it is grouped, exactly as much as everyone else in it.
	if got := groupValue(kitchen, byID, 2); got != "Kitchen" {
		t.Errorf("groupValue(coordinator, size 2) = %q, want %q", got, "Kitchen")
	}
	// A member reads as the coordinator's room.
	if got := groupValue(lounge, byID, 2); got != "Kitchen" {
		t.Errorf("groupValue(member, size 2) = %q, want %q", got, "Kitchen")
	}
	// A group of one is standalone, whatever Coordinator still says - a
	// coordinator whose members have all left does not stay "grouped" with
	// itself.
	if got := groupValue(kitchen, byID, 1); got != standalone {
		t.Errorf("groupValue(coordinator, size 1) = %q, want %q", got, standalone)
	}
	// No coordinator recorded at all defaults to standalone.
	if got := groupValue(household.Player{ID: "RINCON_X"}, byID, 1); got != standalone {
		t.Errorf("groupValue(no coordinator) = %q, want %q", got, standalone)
	}
	// A coordinator this snapshot does not know about (a race against a
	// player being removed) must not crash the lookup.
	orphan := household.Player{ID: "RINCON_Y", Coordinator: "RINCON_GONE"}
	if got := groupValue(orphan, byID, 2); got != standalone {
		t.Errorf("groupValue(unknown coordinator) = %q, want %q", got, standalone)
	}
}

func TestGroupSize(t *testing.T) {
	kitchen := household.Player{ID: "RINCON_KITCHEN", GroupID: "g1"}
	lounge := household.Player{ID: "RINCON_LOUNGE", GroupID: "g1"}
	study := household.Player{ID: "RINCON_STUDY", GroupID: "g2"}
	all := []household.Player{kitchen, lounge, study}

	if got := groupSize(kitchen, all); got != 2 {
		t.Errorf("groupSize(kitchen) = %d, want 2", got)
	}
	if got := groupSize(study, all); got != 1 {
		t.Errorf("groupSize(study) = %d, want 1", got)
	}
}

// household never emits PlayerOffline for a player that leaves the topology
// outright - only for one that vanishes but stays listed. Manager.remove is
// what has to notice PlayerRemoved instead, since a device can never be
// deleted and nothing else will ever say this one stopped being tracked.
func TestManagerRemoveSetsDeviceOffline(t *testing.T) {
	m := newTestManager(t)
	k := Known{ID: "RINCON_KITCHEN", ZoneName: "Kitchen", Address: "192.0.2.10:1400"}
	m.adoptKnown(k)

	dev := m.devices[DeviceID(k.ID)]
	t.Cleanup(dev.Bridged().Close)
	dev.dev.Online.Online.Set(true) // pretend the household had brought it online

	seen := time.Now()
	m.remove(household.Player{ID: k.ID, LastSeen: seen})

	if dev.dev.Online.Online.Get() {
		t.Error("device should be marked offline once household stops tracking it")
	}
	if got := dev.dev.Online.LastSeen.Get(); !got.Equal(seen) {
		t.Errorf("last seen = %v, want %v (the last known reading, not now)", got, seen)
	}
}

// A PlayerRemoved for something this manager never adopted must not panic -
// it just has nothing to mark offline.
func TestManagerRemoveUnknownPlayerDoesNotPanic(t *testing.T) {
	m := newTestManager(t)
	m.remove(household.Player{ID: "RINCON_NEVER_SEEN"})
}

// register is the shared close-on-abandon logic behind both adopt's race
// window (only reachable, in the real code, by two concurrent adopt calls
// racing for the same player - see handleChange) and adoptKnown's simpler
// one (reachable just by calling it twice). Testing register directly avoids
// having to reproduce a genuine goroutine race to exercise it: bridges.
// NewDevice starts a goroutine for whatever loses, and it must be closed
// rather than leaked.
func TestRegisterClosesAbandonedDeviceOnCollision(t *testing.T) {
	m := newTestManager(t)
	id := DeviceID("RINCON_KITCHEN")

	first := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	t.Cleanup(first.Bridged().Close)
	if !m.register(id, first) {
		t.Fatal("first register for a free id should have succeeded")
	}

	settleGoroutines(t)
	before := runtime.NumGoroutine()

	second := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	if m.register(id, second) {
		t.Fatal("second register for the same id should have been refused")
	}

	settleGoroutines(t)
	if got := runtime.NumGoroutine(); got > before {
		t.Errorf("goroutines = %d, want <= %d - the losing device's goroutine was not closed", got, before)
	}
	if got, ok := m.devices[id]; !ok || got != first {
		t.Error("devices[id] should still be the first, winning registration")
	}
}

// adoptKnown builds a fresh Device unconditionally before checking for a
// collision - unlike adopt, which only does that for a genuinely new player
// - so calling it twice for the same known record hits register's collision
// path deterministically, in sequence, with no goroutines required. This is
// exactly what happens if the known store ever ends up with the bridge
// trying to restore the same player more than once.
func TestAdoptKnownClosesAbandonedDeviceOnRepeat(t *testing.T) {
	m := newTestManager(t)
	k := Known{ID: "RINCON_KITCHEN", ZoneName: "Kitchen", Address: "192.0.2.10:1400"}

	m.adoptKnown(k)
	t.Cleanup(m.devices[DeviceID(k.ID)].Bridged().Close)
	settleGoroutines(t)
	before := runtime.NumGoroutine()

	m.adoptKnown(k)

	settleGoroutines(t)
	if got := runtime.NumGoroutine(); got > before {
		t.Errorf("goroutines = %d, want <= %d - the repeat's abandoned device was not closed", got, before)
	}
	if len(m.devices) != 1 {
		t.Errorf("devices = %d, want 1 - the repeat must not replace the map entry", len(m.devices))
	}
}

// settleGoroutines gives background goroutines - most importantly the ones
// bridges.Device.Close is meant to have already stopped - a chance to
// actually exit before the test reads runtime.NumGoroutine.
func settleGoroutines(t *testing.T) {
	t.Helper()
	for range 5 {
		runtime.Gosched()
	}
	time.Sleep(20 * time.Millisecond)
}
