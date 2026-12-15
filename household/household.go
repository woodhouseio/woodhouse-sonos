// Package household is a live picture of a Sonos household, keyed by RINCON
// and driven by events rather than polling. It is the layer a bridge sits
// on: it does not know about woodhouse, only about what players exist, how
// they are grouped, and what each is doing - a bridge asks it that and
// listens for what changes, rather than talking to players directly.
package household

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/woodhouseio/woodhouse-sonos/discovery"
	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

const (
	// defaultSearchInterval is the rediscovery backstop, the interval
	// woodhouse-bravia sweeps at: multicast is not reliable enough to be the
	// only way a player is found or recovered.
	defaultSearchInterval = time.Minute
	// defaultTopologySettle is how long to wait for the topology to stop
	// moving before a change is applied.
	defaultTopologySettle = 250 * time.Millisecond
	// defaultProbeTimeout bounds one player's reachability probe. A player
	// on wifi that takes longer than this to answer a SOAP call is not
	// usefully online, and the probe runs once per visible player on every
	// sweep, so it needs to stay short.
	defaultProbeTimeout = 3 * time.Second
)

// Player is one player's live state, keyed by RINCON - the identity that
// survives a rename and an address change.
type Player struct {
	ID   string
	Name string // ZoneName from the topology, which is the authority - the
	// description document goes stale after a rename.
	Address         string
	Location        string // description document URL, e.g. for a one-off discovery.Describe.
	SoftwareVersion string
	BootSeq         int
	// Invisible marks the other half of a stereo pair, a bonded satellite or
	// a BOOST: still tracked, since Player(id) can be asked for it directly,
	// but excluded from Players().
	Invisible bool
	Battery   *sonos.Battery

	GroupID     string
	Coordinator string // RINCON of the group's coordinator.

	// Present says the topology currently lists this player as a group
	// member. Reachable says it answered the last time it was asked. Online
	// is the two together, and deliberately not either on its own: an
	// unplugged speaker stays Present until the topology notices, which can
	// be a long time, and nothing but a probe ever moves Reachable.
	Present   bool
	Reachable bool
	Online    bool
	LastSeen  time.Time
	// Vanished is why the household says this player is gone, e.g. "powered
	// off". Empty when it is present.
	Vanished string

	Transport sonos.Transport
	Media     sonos.Media
	Track     *sonos.TrackMetadata
	Volume    int
	Muted     bool

	// Position is only as fresh as the last full read: events carry a track
	// change but never a position, so this does not tick.
	Position sonos.Position
	ReadAt   time.Time
}

// clone deep copies p, so a caller holding the result cannot reach back into
// the model through one of its pointer fields.
func (p Player) clone() Player {
	c := p
	if p.Battery != nil {
		b := *p.Battery
		c.Battery = &b
	}
	if p.Track != nil {
		t := *p.Track
		c.Track = &t
	}
	if p.Position.Metadata != nil {
		m := *p.Position.Metadata
		c.Position.Metadata = &m
	}
	return c
}

// Group is a set of players playing in sync: the household's view of a
// sonos.Group reduced to what identifies one. Naming a group is
// sonos.Group's job already - see sonos.Group.Name - so that shape is reused
// rather than duplicated here.
type Group struct {
	ID          string
	Coordinator string
	// Members are the group's visible player IDs, coordinator first.
	Members []string
}

// ChangeKind is what happened to the household in one Change.
type ChangeKind string

const (
	PlayerAdded     ChangeKind = "added"
	PlayerRemoved   ChangeKind = "removed"
	PlayerUpdated   ChangeKind = "updated"
	PlayerOnline    ChangeKind = "online"
	PlayerOffline   ChangeKind = "offline"
	GroupingChanged ChangeKind = "grouping"
)

// Change is one thing that happened to the household.
type Change struct {
	Kind ChangeKind
	// Player is the player the change concerns: the zero Player for
	// GroupingChanged, which is about the household rather than any one of
	// them.
	Player Player
}

// Options configures a Household.
type Options struct {
	// Seed are addresses to start from. Empty means discover.
	Seed []string
	// CallbackPort is the TCP port event callbacks are received on. 0 means
	// an ephemeral port; set it when a firewall only allows declared ports.
	CallbackPort int
	// SearchPort is the local UDP port SSDP searches are sent from, which is
	// also where players unicast their replies. 0 means an ephemeral port;
	// set it when a firewall only allows declared ports.
	SearchPort int
	// SearchInterval is the rediscovery backstop. Default one minute, the
	// way bravia sweeps: multicast is not reliable enough to be the only way
	// a player is found.
	SearchInterval time.Duration
	// TopologySettle is how long to wait for the topology to stop moving
	// before applying it. Default 250ms.
	TopologySettle time.Duration
	// ProbeTimeout bounds one player's reachability probe, run on every
	// sweep. Default 3 seconds - a player on wifi that takes longer than
	// that to answer is not usefully online.
	ProbeTimeout time.Duration
	// Logf is where warnings go. nil discards them.
	Logf func(format string, args ...any)
}

// Household is a live picture of a Sonos household.
//
// It is built from a ZoneGroupTopology read and kept current by subscribing
// to every visible player's events; Run drives that until its context is
// cancelled. Players, Player and Groups each take a copy of the model under
// lock, so a caller can hold what it gets while the model keeps moving
// underneath it.
type Household struct {
	opts Options

	mu        sync.Mutex
	ctx       context.Context
	players   map[string]*playerRecord
	byAddress map[string]string
	groups    []Group
	changeFns []func(Change)

	pendingTopology *sonos.Topology
	settleTimer     *time.Timer

	// topoSub is the household's one ZoneGroupTopology subscription, and
	// topoHost the player holding it. Every visible player gets its own
	// AVTransport and RenderingControl subscription, but the topology
	// answers for the whole household, so one is enough - see PLAN.md's
	// open question on this, settled here in favour of every player rather
	// than coordinators only: it is simpler and costs little while the
	// house is quiet.
	topoSub  subscription
	topoHost string

	subscriber subscriber
	reader     stateReader
	// prober is nil until Run wires up the live one. A Household driven
	// directly - which is how the recovery logic is tested - never touches
	// it unless a test substitutes its own: see prober's doc in network.go
	// for why the default cannot be a no-op that reports everything
	// reachable.
	prober prober

	events chan *sonos.Event
}

// New builds a Household. Call Run to start it.
func New(opts Options) *Household {
	if opts.SearchInterval <= 0 {
		opts.SearchInterval = defaultSearchInterval
	}
	if opts.TopologySettle <= 0 {
		opts.TopologySettle = defaultTopologySettle
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = defaultProbeTimeout
	}
	return &Household{
		opts:       opts,
		ctx:        context.Background(),
		players:    make(map[string]*playerRecord),
		byAddress:  make(map[string]string),
		subscriber: noopSubscriber{},
		reader:     noopStateReader{},
	}
}

func (h *Household) logf(format string, args ...any) {
	if h.opts.Logf != nil {
		h.opts.Logf(format, args...)
	}
}

// actionContext bounds one recovery network call. h.ctx is Run's context in
// production, and context.Background() when the model is driven directly,
// which is how the recovery logic is tested.
func (h *Household) actionContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(h.ctx, sonos.DefaultTimeout)
}

// emit calls every registered change function, with the model's lock not
// held.
//
// A callback that calls back into Players or Player - which is the point of
// OnChange, a consumer wants to know both what changed and the state it
// changed to - would deadlock against its own read if this ran under the
// same lock those methods take. The function list is copied out and the
// lock released before any of them runs.
func (h *Household) emit(changes []Change) {
	if len(changes) == 0 {
		return
	}
	h.mu.Lock()
	fns := make([]func(Change), len(h.changeFns))
	copy(fns, h.changeFns)
	h.mu.Unlock()
	for _, change := range changes {
		for _, fn := range fns {
			fn(change)
		}
	}
}

// OnChange registers fn to be called for every Change from here on. It may
// be called before Run.
func (h *Household) OnChange(fn func(Change)) {
	h.mu.Lock()
	h.changeFns = append(h.changeFns, fn)
	h.mu.Unlock()
}

// Players is a snapshot of every visible player, sorted by name.
func (h *Household) Players() []Player {
	h.mu.Lock()
	defer h.mu.Unlock()
	players := make([]Player, 0, len(h.players))
	for _, record := range h.players {
		if record.Invisible {
			continue
		}
		players = append(players, record.clone())
	}
	sort.Slice(players, func(i, j int) bool { return players[i].Name < players[j].Name })
	return players
}

// Player is a snapshot of one player, visible or not, found by RINCON.
func (h *Household) Player(id string) (Player, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.players[id]
	if !ok {
		return Player{}, false
	}
	return record.clone(), true
}

// Groups is a snapshot of the household's current grouping.
func (h *Household) Groups() []Group {
	h.mu.Lock()
	defer h.mu.Unlock()
	groups := make([]Group, len(h.groups))
	for i, group := range h.groups {
		members := make([]string, len(group.Members))
		copy(members, group.Members)
		groups[i] = Group{ID: group.ID, Coordinator: group.Coordinator, Members: members}
	}
	return groups
}

// Run drives the household until ctx is done: an initial topology read and
// subscriptions to every visible player, then events as they arrive and a
// rediscovery sweep every SearchInterval as the backstop for a missed
// multicast or a dead subscription.
func (h *Household) Run(ctx context.Context) error {
	events := make(chan *sonos.Event, 64)
	listener := sonos.NewListener(func(event *sonos.Event) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	})
	if err := listener.StartOn(h.opts.CallbackPort); err != nil {
		return fmt.Errorf("household: start listener: %w", err)
	}
	defer listener.Close()

	h.mu.Lock()
	h.ctx = ctx
	h.events = events
	h.subscriber = &listenerSubscriber{listener: listener}
	h.reader = liveStateReader{}
	h.prober = liveProber{}
	h.mu.Unlock()

	if err := h.discoverAndApply(ctx); err != nil {
		h.logf("household: initial discovery: %v", err)
	}

	ticker := time.NewTicker(h.opts.SearchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := h.discoverAndApply(ctx); err != nil {
				h.logf("household: sweep: %v", err)
			}
		case event := <-events:
			h.applyEvent(event)
		}
	}
}

// discoverAndApply finds one reachable player - a seed if any are given,
// otherwise whatever answers a search - and reconciles the model against
// the topology it reports for the whole household.
func (h *Household) discoverAndApply(ctx context.Context) error {
	for _, address := range h.opts.Seed {
		topology, err := sonos.New(address).Topology(ctx)
		if err != nil {
			h.logf("household: seed %s did not answer: %v", address, err)
			continue
		}
		h.applyTopology(topology)
		h.probeAndApply(ctx)
		return nil
	}
	if len(h.opts.Seed) > 0 {
		return fmt.Errorf("no seed address answered")
	}

	players, err := discovery.SearchFrom(ctx, discovery.DefaultSearchTimeout, h.opts.SearchPort)
	if err != nil {
		return err
	}
	if len(players) == 0 {
		return fmt.Errorf("no players found")
	}
	topology, err := sonos.New(players[0].Address).Topology(ctx)
	if err != nil {
		return err
	}
	h.applyTopology(topology)
	h.probeAndApply(ctx)
	return nil
}

// probeAndApply asks every visible player whether it still answers,
// concurrently and with a short per-player timeout, and applies what it
// finds. This is the only place liveness is ever checked - the topology
// itself never reports a player going quiet, only one leaving or rejoining
// the group list, so without this step a player that stops responding but
// stays listed would never be noticed.
func (h *Household) probeAndApply(ctx context.Context) []Change {
	players := h.Players()
	if len(players) == 0 {
		return nil
	}

	// Taken under the lock rather than read from the field in each goroutine:
	// Run installs it, and a probe that ran before it did would panic on a
	// nil interface rather than simply finding nothing to ask.
	h.mu.Lock()
	probe := h.prober
	h.mu.Unlock()
	if probe == nil {
		return nil
	}

	reachable := make(map[string]bool, len(players))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, player := range players {
		wg.Add(1)
		go func(player Player) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, h.opts.ProbeTimeout)
			defer cancel()
			ok := probe.Reachable(probeCtx, player.Address)
			mu.Lock()
			reachable[player.ID] = ok
			mu.Unlock()
		}(player)
	}
	wg.Wait()

	return h.applyReachability(reachable)
}
