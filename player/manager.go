package player

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/woodhouseio/woodhouse-sonos/discovery"
	"github.com/woodhouseio/woodhouse-sonos/household"
	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

const (
	// describeTimeout bounds the one-off device description fetch made on
	// first adopting a player - see Manager.adopt.
	describeTimeout = 10 * time.Second
	// groupVolumeTimeout bounds the GroupRenderingControl reads a grouping
	// refresh makes, via the coordinator, for every member of a multi-member
	// group.
	groupVolumeTimeout = 10 * time.Second
	// libraryRefresh is how often favourites and playlists are re-browsed.
	// No ContentDirectory subscription exists yet to push a change as it
	// happens, and a Browse is one small SOAP call, so polling this rarely is
	// a trade worth making rather than building the subscription now.
	libraryRefresh = 5 * time.Minute
	// libraryRetry is how long to wait before trying again when no player was
	// online yet to ask - shorter than libraryRefresh, since "nothing is
	// online" is exactly the startup condition this exists to recover from
	// quickly.
	libraryRetry = 10 * time.Second
	// libraryTimeout bounds one Browse of FV:2 or SQ:.
	libraryTimeout = 30 * time.Second
)

// Manager keeps a woodhouse device running for every visible player in a
// Sonos household.
type Manager struct {
	bridge     *bridges.Bridge
	store      Store
	household  *household.Household
	httpClient *http.Client
	log        *log.Context

	mu      sync.Mutex
	devices map[string]*Device // key: woodhouse device ID
	// known is every player this bridge has met, so one switched off at the
	// wall still appears rather than waiting to be rediscovered.
	known map[string]Known
	// favourites and playlists are the household's current lists, household-
	// wide rather than per-player - see refreshLibrary - pushed to every
	// device and cached under sonos.library so a restart does not leave both
	// pickers empty until a player is reachable again.
	favourites []sonos.Item
	playlists  []sonos.Item
}

// NewManager builds a Manager that registers what the household finds with
// bridge. seed is passed straight through to household.Options.Seed, for
// when multicast discovery is unreliable. callbackPort and searchPort are the
// fixed TCP event-callback and UDP SSDP-search ports, 0 for ephemeral.
func NewManager(bridge *bridges.Bridge, store Store, seed []string, callbackPort, searchPort int) *Manager {
	m := &Manager{
		bridge:     bridge,
		store:      store,
		httpClient: &http.Client{Timeout: describeTimeout},
		log:        log.NewContext(log.DefaultLogger, "player", log.DebugLevel),
		devices:    make(map[string]*Device),
		known:      make(map[string]Known),
	}
	m.household = household.New(household.Options{
		Seed:         seed,
		CallbackPort: callbackPort,
		SearchPort:   searchPort,
		Logf:         m.log.Warnf,
	})
	// Registered before Run, as household.OnChange requires, so nothing
	// emitted during the initial discovery is missed.
	m.household.OnChange(m.handleChange)
	return m
}

// Run restores the players already known and then drives the household until
// ctx is done. Call this in its own goroutine, the way woodhouse-bravia's
// main.go runs tv.Manager.
func (m *Manager) Run(ctx context.Context) {
	m.restore()
	go m.runLibrary(ctx)
	if err := m.household.Run(ctx); err != nil {
		m.log.Warnf("household stopped: %s", err)
	}
}

// restore brings back the players this bridge has met before.
//
// A speaker switched off at the wall never appears in a fresh topology read -
// household itself starts from nothing on every run - so waiting for it would
// make the device vanish from woodhouse exactly when someone wants to turn it
// on. It is published straight away, offline until the household proves
// otherwise, the same reasoning as woodhouse-bravia's tv.Manager.restore.
func (m *Manager) restore() {
	favourites, playlists, err := LoadLibrary(m.store)
	if err != nil {
		m.log.Warnf("could not read favourites and playlists: %s", err)
	} else {
		m.mu.Lock()
		m.favourites, m.playlists = favourites, playlists
		m.mu.Unlock()
	}

	known, err := LoadKnown(m.store)
	if err != nil {
		m.log.Warnf("could not read known players: %s", err)
		return
	}
	for _, k := range known {
		if k.ID == "" {
			continue
		}
		m.mu.Lock()
		m.known[k.ID] = k
		m.mu.Unlock()
		m.adoptKnown(k)
	}
}

func (m *Manager) adoptKnown(k Known) {
	id := DeviceID(k.ID)
	if id == "" {
		m.log.Warnf("ignoring known player %q: no usable RINCON", k.ZoneName)
		return
	}
	dev := NewDevice(k, m.coordinatorFor, m.roomFor, m.httpClient)
	if !m.register(id, dev) {
		return
	}
	m.log.Infof("restored %q (%s) - offline until the household proves otherwise", k.ZoneName, k.ID)
}

// register adds dev to the bridge under id, unless something has already
// claimed that id - either a genuine race between two adopt calls for the
// same player (see handleChange: adopt runs on its own goroutine, so this is
// reachable, not just theoretical) or, for adoptKnown, simply calling it
// again for a player already restored. Reports whether dev was registered.
//
// bridges.NewDevice starts a goroutine of its own, so whichever caller loses
// must close what it built rather than leak it - the same rule
// woodhouse-bravia's tv/manager.go follows on its own lost-race path.
func (m *Manager) register(id string, dev *Device) bool {
	m.mu.Lock()
	if _, exists := m.devices[id]; exists {
		m.mu.Unlock()
		dev.Bridged().Close()
		return false
	}
	m.devices[id] = dev
	m.mu.Unlock()

	if err := m.bridge.AddDevice(dev.Bridged()); err != nil {
		m.log.Errorf("add device %s: %s", id, err)
		m.mu.Lock()
		delete(m.devices, id)
		m.mu.Unlock()
		dev.Bridged().Close()
		return false
	}
	// Pushed straight away rather than waiting for the next libraryRefresh
	// tick, which is what keeps a freshly restored or newly found device's
	// pickers from sitting empty for up to five minutes when the household
	// already has an answer.
	m.applyLibraryToDevice(dev)
	return true
}

// applyLibraryToDevice pushes whatever favourites and playlists Manager
// currently holds onto dev.
func (m *Manager) applyLibraryToDevice(dev *Device) {
	m.mu.Lock()
	favourites, playlists := m.favourites, m.playlists
	m.mu.Unlock()
	dev.applyLibrary(favourites, playlists)
}

// handleChange is household's OnChange callback.
//
// PlayerAdded, PlayerRemoved and the grouping refresh all touch the network -
// a one-off description fetch, or a GroupRenderingControl read on whichever
// player now coordinates a group - and OnChange runs on household's own
// event loop goroutine (see household.Household.emit), so blocking here
// would stall every other player's events until it returns. All three are
// dispatched to their own goroutine for that reason; PlayerUpdated/Online/
// Offline only ever set local attributes and are cheap enough to run inline.
func (m *Manager) handleChange(c household.Change) {
	switch c.Kind {
	case household.PlayerAdded:
		go m.adopt(c.Player)
	case household.PlayerUpdated, household.PlayerOnline, household.PlayerOffline:
		m.update(c.Player)
	case household.PlayerRemoved:
		go m.remove(c.Player)
	case household.GroupingChanged:
		go m.refreshGrouping()
	}
}

// adopt turns a newly discovered player into a device, or - if it already
// exists, restored from the known store or found earlier this run - just
// brings it up to date.
//
// household.Players filters out invisible players, but a Change carries the
// Player directly, so the check is repeated here: a bonded satellite, a
// stereo pair's silent half or a BOOST must never become a device.
func (m *Manager) adopt(p household.Player) {
	if p.Invisible {
		return
	}
	id := DeviceID(p.ID)
	if id == "" {
		m.log.Warnf("ignoring player %q: no usable RINCON", p.Name)
		return
	}

	m.mu.Lock()
	dev, exists := m.devices[id]
	m.mu.Unlock()

	if exists {
		dev.Apply(p)
		m.remember(m.knownFor(p))
		m.refreshGrouping()
		return
	}

	// Model, serial and software version are not in household.Player at all,
	// so they are fetched once here and cached in the known store. A failure
	// must not stop the device being published - it goes out with what the
	// topology gave, and the next adopt (there will not be one for this
	// player, since it now exists) is not relied on to fill the gap.
	known := Known{
		ID: p.ID, ZoneName: p.Name, Address: p.Address, Location: p.Location,
		SoftwareVersion: p.SoftwareVersion, HasBattery: p.Battery != nil,
	}
	if desc, err := m.describe(p); err != nil {
		m.log.Warnf("describe %s at %s: %s - publishing without model details", p.ID, p.Location, err)
	} else {
		known.ModelName, known.ModelNumber = desc.ModelName, desc.ModelNumber
		known.SerialNumber = desc.SerialNumber
		if desc.SoftwareVersion != "" {
			known.SoftwareVersion = desc.SoftwareVersion
		}
	}

	dev = NewDevice(known, m.coordinatorFor, m.roomFor, m.httpClient)
	if !m.register(id, dev) {
		return
	}
	dev.Apply(p)
	m.remember(known)
	m.refreshGrouping()
	m.log.Infof("found %q (%s) at %s", p.Name, known.ModelName, p.Address)
}

func (m *Manager) describe(p household.Player) (*discovery.Player, error) {
	if p.Location == "" {
		return nil, fmt.Errorf("no description location known for %s", p.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), describeTimeout)
	defer cancel()
	return discovery.Describe(ctx, m.httpClient, p.Location)
}

// update applies a state change to a device that already exists. A change for
// a player this manager has not adopted yet is not expected - PlayerAdded
// always precedes it - but is not an error if it happens; there is simply
// nothing to update until PlayerAdded arrives.
func (m *Manager) update(p household.Player) {
	if p.Invisible {
		return
	}
	m.mu.Lock()
	dev, ok := m.devices[DeviceID(p.ID)]
	m.mu.Unlock()
	if !ok {
		return
	}
	dev.Apply(p)
	m.remember(m.knownFor(p))
}

// remove marks a device offline when household stops tracking its player
// entirely.
//
// household only ever emits PlayerOffline for a player that *vanished* -
// still Present in the topology, just unreachable. One that leaves the
// topology outright gets PlayerRemoved instead, and nothing else ever tells
// its device to stop claiming it is online: a device can never be deleted,
// so left alone it would sit online forever.
func (m *Manager) remove(p household.Player) {
	if !p.Invisible {
		m.mu.Lock()
		dev, ok := m.devices[DeviceID(p.ID)]
		m.mu.Unlock()
		if ok {
			dev.setOffline(p.LastSeen)
		}
	}
	// The removed player is no longer available to join, and may have taken
	// a coordinator role with it.
	m.refreshGrouping()
}

// knownFor builds the record to persist for p, keeping whatever model,
// serial and software version details are already cached - discovery.Describe
// runs once per player, not on every update.
func (m *Manager) knownFor(p household.Player) Known {
	known := Known{
		ID: p.ID, ZoneName: p.Name, Address: p.Address, Location: p.Location,
		SoftwareVersion: p.SoftwareVersion, HasBattery: p.Battery != nil,
	}
	m.mu.Lock()
	if cached, ok := m.known[p.ID]; ok {
		known.ModelName = cached.ModelName
		known.ModelNumber = cached.ModelNumber
		known.SerialNumber = cached.SerialNumber
		if known.SoftwareVersion == "" {
			known.SoftwareVersion = cached.SoftwareVersion
		}
	}
	m.mu.Unlock()
	return known
}

// remember records what the household reported, so the next run knows this
// player exists and where it was last reachable.
func (m *Manager) remember(k Known) {
	m.mu.Lock()
	previous, seen := m.known[k.ID]
	if seen && sameKnown(previous, k) {
		m.mu.Unlock()
		return
	}
	m.known[k.ID] = k
	records := make([]Known, 0, len(m.known))
	for _, record := range m.known {
		records = append(records, record)
	}
	m.mu.Unlock()

	if err := SaveKnown(m.store, records); err != nil {
		m.log.Warnf("could not record known players: %s", err)
	}
}

// coordinatorFor resolves rincon's group coordinator to a client and the
// coordinator's own RINCON, backed by the household's own model rather than a
// network round trip - see sonos.Client.Coordinator, which this exists to
// avoid paying for on every action.
func (m *Manager) coordinatorFor(rincon string) (*sonos.Client, string, error) {
	p, ok := m.household.Player(rincon)
	if !ok {
		return nil, "", fmt.Errorf("player %s not known", rincon)
	}
	if p.Coordinator == "" {
		return nil, "", fmt.Errorf("player %s has no known coordinator", rincon)
	}
	coordinator, ok := m.household.Player(p.Coordinator)
	if !ok || coordinator.Address == "" {
		return nil, "", fmt.Errorf("coordinator for %s not known", rincon)
	}
	return sonos.New(coordinator.Address), coordinator.ID, nil
}

// roomFor resolves a visible player's zone name to a client, for joining a
// group by room name.
func (m *Manager) roomFor(zoneName string) (*sonos.Client, error) {
	for _, p := range m.household.Players() {
		if p.Name != zoneName {
			continue
		}
		if p.Address == "" {
			return nil, fmt.Errorf("player %q has no known address", zoneName)
		}
		return sonos.New(p.Address), nil
	}
	return nil, fmt.Errorf("no player named %q", zoneName)
}

// refreshGrouping recomputes the "group" service on every currently visible
// device: the rooms available to join, and who each is grouped with. Called
// on every GroupingChanged and whenever a player is added or removed, since
// either changes what is available to join.
//
// Group size is computed once per player here and threaded through to both
// groupOptions and groupValue, since both need it and only this loop has the
// whole household in view to compute it from.
func (m *Manager) refreshGrouping() {
	players := m.household.Players()
	byID := make(map[string]household.Player, len(players))
	for _, p := range players {
		byID[p.ID] = p
	}

	m.mu.Lock()
	devices := make(map[string]*Device, len(m.devices))
	for id, dev := range m.devices {
		devices[id] = dev
	}
	m.mu.Unlock()

	for _, p := range players {
		dev, ok := devices[DeviceID(p.ID)]
		if !ok {
			continue
		}
		size := groupSize(p, players)
		grouped := size > 1

		// One timeout per player, not one shared across the whole loop - a
		// household with several groups would otherwise let the later
		// coordinators' reads inherit an almost-expired deadline left over
		// from the earlier ones.
		ctx, cancel := context.WithTimeout(context.Background(), groupVolumeTimeout)
		dev.applyGrouping(ctx, groupOptions(p, players, size), groupValue(p, byID, size), grouped)
		cancel()
	}
}

// groupOptions is "standalone" plus the zone name of every other visible
// player - what target could be joined to. Names are deduplicated: two rooms
// sharing a name is unusual, but the enum's options must not repeat.
//
// target's own name is included only when it coordinates a group of more
// than one - the one case groupValue reports target's own name back as the
// current value, which must always be one of the options. A standalone
// player, or a plain member, never offers its own room: joining yourself
// makes no sense either way.
func groupOptions(target household.Player, all []household.Player, size int) []string {
	includeOwn := size > 1 && (target.Coordinator == target.ID || target.Coordinator == "")

	options := make([]string, 0, len(all)+1)
	options = append(options, standalone)
	seen := make(map[string]bool, len(all)+1)
	for _, p := range all {
		if p.ID == target.ID && !includeOwn {
			continue
		}
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		options = append(options, p.Name)
	}
	return options
}

// groupValue is the coordinator's zone name whenever the group has more than
// one visible member - including on the coordinator itself, which is
// grouped exactly as much as everyone else in it - and "standalone" only for
// a group of one, whoever nominally coordinates it.
func groupValue(target household.Player, byID map[string]household.Player, size int) string {
	if size <= 1 {
		return standalone
	}
	coordinatorID := target.Coordinator
	if coordinatorID == "" {
		coordinatorID = target.ID
	}
	if coordinator, ok := byID[coordinatorID]; ok {
		return coordinator.Name
	}
	return standalone
}

// groupSize counts the visible players sharing target's group, including
// target itself.
func groupSize(target household.Player, all []household.Player) int {
	n := 0
	for _, p := range all {
		if p.GroupID == target.GroupID {
			n++
		}
	}
	return n
}

// runLibrary keeps favourites and playlists refreshed for as long as ctx
// lasts, on its own goroutine.
//
// This is deliberately not driven from handleChange: PlayerOnline would be
// the obvious trigger, but handleChange runs on household's own event loop
// goroutine (see its own comment), and a Browse is a SOAP call slow enough
// that using it there would stall every other player's events until it
// returned. Retrying on libraryRetry until the first refresh succeeds covers
// the "once a player is online" half of the requirement without needing that
// event at all.
func (m *Manager) runLibrary(ctx context.Context) {
	for !m.refreshLibrary(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(libraryRetry):
		}
	}

	ticker := time.NewTicker(libraryRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refreshLibrary(ctx)
		}
	}
}

// refreshLibrary browses FV:2 and SQ: from any online visible player - the
// lists are household-wide, so any one of them answers for all of them - and
// pushes the result to every device. Reports whether a player was reachable
// to ask at all, which is what runLibrary retries quickly on when it is not.
func (m *Manager) refreshLibrary(ctx context.Context) bool {
	address := m.onlinePlayerAddress()
	if address == "" {
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, libraryTimeout)
	defer cancel()
	client := sonos.New(address)
	favourites, err := client.Favourites(ctx)
	if err != nil {
		m.log.Warnf("read favourites: %s", err)
		return true
	}
	playlists, err := client.Playlists(ctx)
	if err != nil {
		m.log.Warnf("read playlists: %s", err)
		return true
	}

	m.recordLibrary(favourites, playlists)
	return true
}

// recordLibrary is refreshLibrary's non-network half: push what was read onto
// every device, and rewrite the store only when something actually changed -
// the same short circuit remember applies to known.go, kept separate here so
// a test can drive it without a household or a live player to browse.
func (m *Manager) recordLibrary(favourites, playlists []sonos.Item) {
	m.mu.Lock()
	changed := !sameLibrary(m.favourites, favourites) || !sameLibrary(m.playlists, playlists)
	m.favourites, m.playlists = favourites, playlists
	devices := make([]*Device, 0, len(m.devices))
	for _, dev := range m.devices {
		devices = append(devices, dev)
	}
	m.mu.Unlock()

	for _, dev := range devices {
		dev.applyLibrary(favourites, playlists)
	}
	if changed {
		if err := SaveLibrary(m.store, favourites, playlists); err != nil {
			m.log.Warnf("could not record favourites and playlists: %s", err)
		}
	}
}

// onlinePlayerAddress finds one player currently online to ask about the
// household's favourites and playlists - any of them will do, since
// ContentDirectory answers the same for all of them.
func (m *Manager) onlinePlayerAddress() string {
	for _, p := range m.household.Players() {
		if p.Online && p.Address != "" {
			return p.Address
		}
	}
	return ""
}
