package household

import (
	"sort"
	"time"

	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

// playerRecord is a player's bookkeeping alongside its public Player state:
// the subscriptions held for it, and the per-service sequence numbers that
// say whether an event was missed.
type playerRecord struct {
	Player

	avSub subscription
	rcSub subscription
	seq   map[string]seqState
}

// seqState is the last sequence number seen from one service, and whether
// any has been seen at all. Seq 0 always means a fresh subscription, never a
// gap, so "have we seen one yet" has to be tracked apart from the number
// itself - otherwise the very first event after a resubscribe would read as
// a jump from whatever the old subscription last reported.
type seqState struct {
	known bool
	last  int
}

// noteSeq records seq for service and reports whether it is a gap: anything
// other than the next number in sequence, except seq 0.
func (r *playerRecord) noteSeq(service string, seq int) bool {
	if r.seq == nil {
		r.seq = make(map[string]seqState)
	}
	state := r.seq[service]
	gap := seq != 0 && (!state.known || seq != state.last+1)
	r.seq[service] = seqState{known: true, last: seq}
	return gap
}

// resetSeq forgets tracked sequence numbers. A fresh subscription starts
// counting from 0 again, and without this the next event would read as a
// gap against whatever the old subscription last reported.
func (r *playerRecord) resetSeq() {
	r.seq = nil
}

// recoveryPlan is what a diff decided needs a network call, collected while
// the model is locked and carried out once it is not.
type recoveryPlan struct {
	resubscribe []string
	reread      []string
	closeSubs   []subscription

	needTopologySub bool
	topologyHostID  string
	topologyTarget  string
}

// applyTopology reconciles the model against a full topology read - the
// initial read, a sweep, or a settled ZoneGroupTopology event - and reports
// what changed. It is where recovery is decided: a new player, a rename, a
// regroup, a reboot, an address change, a vanish or a return from one all
// come through here as a comparison against what the model held before.
func (h *Household) applyTopology(topology *sonos.Topology) []Change {
	changes, plan := h.diffTopology(topology)
	changes = append(changes, h.executePlan(plan)...)
	h.emit(changes)
	return changes
}

func (h *Household) diffTopology(topology *sonos.Topology) ([]Change, recoveryPlan) {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := time.Now()
	var changes []Change
	var plan recoveryPlan
	regrouped := false

	type located struct {
		member sonos.Member
		group  sonos.Group
	}
	present := make(map[string]located)
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			present[member.ID] = located{member: member, group: group}
		}
	}
	vanished := make(map[string]sonos.Vanished, len(topology.Vanished))
	for _, v := range topology.Vanished {
		vanished[v.ID] = v
	}

	for id, loc := range present {
		record, existed := h.players[id]
		if !existed {
			record = &playerRecord{}
			record.ID = id
			h.players[id] = record
		}

		oldAddress, oldBootSeq := record.Address, record.BootSeq
		oldName, oldSoftware, oldBattery := record.Name, record.SoftwareVersion, record.Battery
		// wasAbsent tracks presence, not the composite Online. A player that
		// has been present the whole time but has gone unreachable must
		// stay present here - existed && record.Present is already true -
		// or this would read a stale probe as the topology having found the
		// player again and resurrect it on every single sweep. Only an
		// actual return to the topology, present now having not been a
		// moment ago, is allowed through the recovery branch below.
		wasAbsent := existed && !record.Present
		groupingChanged := existed && (record.GroupID != loc.group.ID || record.Coordinator != loc.group.Coordinator)

		if record.Address != "" && record.Address != loc.member.Address {
			delete(h.byAddress, record.Address)
		}
		record.Name = loc.member.ZoneName
		record.Address = loc.member.Address
		record.Location = loc.member.Location
		record.SoftwareVersion = loc.member.SoftwareVersion
		record.BootSeq = loc.member.BootSeq
		record.Invisible = loc.member.Invisible
		record.Battery = loc.member.Battery
		record.GroupID = loc.group.ID
		record.Coordinator = loc.group.Coordinator
		record.Present = true
		if !existed || wasAbsent {
			// Newly found, or found again after having actually left the
			// topology: either way this is the topology reporting the
			// player back, which is direct enough evidence to call it
			// reachable without waiting on the next probe.
			record.Reachable = true
		}
		record.Online = record.Present && record.Reachable
		record.LastSeen = now
		record.Vanished = ""
		if loc.member.Address != "" {
			h.byAddress[loc.member.Address] = id
		}

		addressChanged := existed && oldAddress != "" && oldAddress != loc.member.Address
		bootSeqChanged := existed && oldBootSeq != 0 && oldBootSeq != loc.member.BootSeq
		cosmeticChanged := existed && (oldName != loc.member.ZoneName ||
			oldSoftware != loc.member.SoftwareVersion || !sameBattery(oldBattery, loc.member.Battery))

		switch {
		case !existed:
			if !loc.member.Invisible {
				changes = append(changes, Change{Kind: PlayerAdded, Player: record.clone()})
				plan.resubscribe = append(plan.resubscribe, id)
				plan.reread = append(plan.reread, id)
			}
		case wasAbsent:
			if !loc.member.Invisible {
				changes = append(changes, Change{Kind: PlayerOnline, Player: record.clone()})
				plan.resubscribe = append(plan.resubscribe, id)
				plan.reread = append(plan.reread, id)
			}
		case bootSeqChanged || addressChanged:
			// A reboot gets a new BootSeq and forgets its subscriptions; a
			// moved address stops answering on the old one. Either way the
			// old subscriptions are dead and the player's live state is
			// stale until both are redone - but only when the player is
			// actually reachable to redo them on. A sweep applies the
			// topology before it probes, so a returning player's BootSeq
			// change is seen here while the model still has it marked
			// unreachable; resubscribing or re-reading it now is a
			// guaranteed timeout, and reporting a change would tell a
			// consumer the player has come back when it has not. The probe
			// later in the same sweep flips Reachable, and the existing
			// PlayerOnline path in diffReachability does the resubscribe
			// and re-read then - once, in the right order.
			if !loc.member.Invisible && record.Online {
				plan.closeSubs = append(plan.closeSubs, record.avSub, record.rcSub)
				record.avSub, record.rcSub = nil, nil
				plan.resubscribe = append(plan.resubscribe, id)
				plan.reread = append(plan.reread, id)
				changes = append(changes, Change{Kind: PlayerUpdated, Player: record.clone()})
			}
		default:
			// A pure regroup is reported once for the household below, not
			// per player - GroupID and Coordinator still need updating,
			// which the assignment above already did.
			if groupingChanged {
				regrouped = true
			}
			if cosmeticChanged && !loc.member.Invisible {
				changes = append(changes, Change{Kind: PlayerUpdated, Player: record.clone()})
			}
		}
	}

	for id, v := range vanished {
		record, existed := h.players[id]
		if !existed {
			// Never seen online by this household run, but worth keeping a
			// record of: it may come back, and Player(id) should find it.
			record = &playerRecord{}
			record.ID = id
			record.Name = v.ZoneName
			record.Present = false
			record.Reachable = false
			record.Online = false
			record.Vanished = v.Reason
			h.players[id] = record
			changes = append(changes, Change{Kind: PlayerAdded, Player: record.clone()})
			continue
		}

		wasOnline := record.Online
		if record.Present {
			if record.Address != "" {
				delete(h.byAddress, record.Address)
			}
			plan.closeSubs = append(plan.closeSubs, record.avSub, record.rcSub)
			record.avSub, record.rcSub = nil, nil
		}
		record.Present = false
		// Reachable is deliberately left alone: a player already known
		// unreachable by a probe should not read as a fresh transition
		// here, and one that was still answering when the topology dropped
		// it keeps that fact until a probe says otherwise. Online is false
		// either way once Present is false, which is all this branch needs.
		record.Online = record.Present && record.Reachable
		record.Vanished = v.Reason
		if wasOnline && !record.Invisible {
			changes = append(changes, Change{Kind: PlayerOffline, Player: record.clone()})
		}
	}

	for id, record := range h.players {
		if _, ok := present[id]; ok {
			continue
		}
		if _, ok := vanished[id]; ok {
			continue
		}
		// Genuinely gone from the topology, not vanished - the household no
		// longer remembers it at all.
		plan.closeSubs = append(plan.closeSubs, record.avSub, record.rcSub)
		if record.Address != "" {
			delete(h.byAddress, record.Address)
		}
		if !record.Invisible {
			changes = append(changes, Change{Kind: PlayerRemoved, Player: record.clone()})
		}
		delete(h.players, id)
	}

	h.electTopologyHost(&plan)

	if regrouped {
		changes = append(changes, Change{Kind: GroupingChanged})
	}
	h.groups = buildGroups(topology)

	return changes, plan
}

// electTopologyHost fills in plan's topology-subscription fields if the
// household's current holder is no longer fit for it: gone, turned
// invisible, or not Online - which by construction means not Present or not
// Reachable. Whichever visible, online player sorts first gets it; any of
// them answers for the whole household, so which one does not matter.
//
// Called with the lock already held, from diffTopology - where a regroup can
// knock the holder out - and from diffReachability, because a holder that
// simply stops answering must be replaced too, even though it can go on
// sitting in the topology the whole time. That second path is exactly what
// keeps topology events flowing when the holder is the speaker that got
// unplugged.
func (h *Household) electTopologyHost(plan *recoveryPlan) {
	needsHost := h.topoHost == ""
	if !needsHost {
		holder, ok := h.players[h.topoHost]
		needsHost = !ok || !holder.Online || holder.Invisible
	}
	if !needsHost {
		return
	}
	ids := make([]string, 0, len(h.players))
	for candidateID := range h.players {
		ids = append(ids, candidateID)
	}
	sort.Strings(ids)
	for _, candidateID := range ids {
		candidate := h.players[candidateID]
		if candidate.Online && !candidate.Invisible && candidate.Address != "" {
			plan.needTopologySub = true
			plan.topologyHostID = candidateID
			plan.topologyTarget = candidate.Address
			break
		}
	}
	if plan.needTopologySub && h.topoSub != nil {
		plan.closeSubs = append(plan.closeSubs, h.topoSub)
	}
	h.topoSub = nil
	h.topoHost = ""
}

// buildGroups reduces a topology to the household's grouping snapshot:
// visible members only, coordinator first.
func buildGroups(topology *sonos.Topology) []Group {
	groups := make([]Group, 0, len(topology.Groups))
	for _, group := range topology.Groups {
		visible := group.VisibleMembers()
		if len(visible) == 0 {
			continue
		}
		members := make([]string, 0, len(visible))
		for _, member := range visible {
			if member.ID == group.Coordinator {
				members = append(members, member.ID)
			}
		}
		for _, member := range visible {
			if member.ID != group.Coordinator {
				members = append(members, member.ID)
			}
		}
		groups = append(groups, Group{ID: group.ID, Coordinator: group.Coordinator, Members: members})
	}
	return groups
}

// sameBattery compares two readings for the purposes of deciding whether a
// player's record has changed enough to report - percent, charge state and
// temperature, not pointer identity.
func sameBattery(a, b *sonos.Battery) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameTrack compares two track readings for the purposes of deciding whether
// an event or a re-read actually changed the model - title, artist and the
// rest of what TrackMetadata carries, not pointer identity. Both Player.Track
// and Position.Metadata are read straight from a fresh sonos parse each time,
// so a value that has not moved still arrives behind a new pointer.
func sameTrack(a, b *sonos.TrackMetadata) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameMedia compares two Media readings the same way sameTrack does, field by
// field rather than by the Metadata pointer.
func sameMedia(a, b sonos.Media) bool {
	return a.Tracks == b.Tracks && a.URI == b.URI && a.PlayMedium == b.PlayMedium && sameTrack(a.Metadata, b.Metadata)
}

// samePosition compares two Position readings the same way.
func samePosition(a, b sonos.Position) bool {
	return a.Track == b.Track && a.Duration == b.Duration && a.Elapsed == b.Elapsed &&
		a.Timed == b.Timed && a.URI == b.URI && sameTrack(a.Metadata, b.Metadata)
}

// applyEvent updates the model from one event and reports what changed.
//
// AVTransport and RenderingControl events are applied immediately.
// ZoneGroupTopology events carry the whole household document, but a leave
// sends two of them - an intermediate grouping, then the settled one - so
// applying the first would report a regroup that never actually happened.
// The topology is coalesced instead: each one received replaces whatever
// was pending and restarts a TopologySettle timer, and only the topology
// still pending when the timer fires gets applied. This method always
// returns nil for a topology event because of that - the settled result is
// reported later, through OnChange, not through this call's return value.
func (h *Household) applyEvent(event *sonos.Event) []Change {
	if event.Service == sonos.ZoneGroupTopology {
		if topology, ok := event.Topology(); ok {
			h.scheduleTopologySettle(topology)
		}
		return nil
	}
	changes, plan := h.diffEvent(event)
	changes = append(changes, h.executePlan(plan)...)
	h.emit(changes)
	return changes
}

func (h *Household) diffEvent(event *sonos.Event) ([]Change, recoveryPlan) {
	h.mu.Lock()
	defer h.mu.Unlock()

	id, ok := h.byAddress[event.Address]
	if !ok {
		return nil, recoveryPlan{}
	}
	record := h.players[id]

	if record.noteSeq(event.Service.Type, event.Seq) {
		// An event was missed, so whatever this one carries is only part of
		// the picture. Re-read the player's state in full rather than
		// patch the model from a partial view of it.
		return nil, recoveryPlan{reread: []string{id}}
	}

	// A subscription's seq-0 event, and the recovery re-read that usually
	// runs just before it, both carry the player's whole current state
	// rather than a genuine change - so only a value that actually differs
	// from what the model already holds counts. Without this, resubscribing
	// two fresh services to a player that has not moved reports two
	// PlayerUpdated for nothing.
	changed := false
	if state, ok := event.TransportState(); ok {
		if record.Transport.State != state {
			changed = true
		}
		record.Transport.State = state
	}
	if track, ok := event.TrackMetadata(); ok {
		if !sameTrack(record.Track, track) {
			changed = true
		}
		record.Track = track
	}
	// The source is the one part of Media an event does carry, and it is the
	// part that matters: a switch to a station, a line-in or the TV would
	// otherwise sit wrong until the next sweep read it back. The rest of
	// Media still only moves on a full read.
	if uri, ok := event.TransportURI(); ok {
		if record.Media.URI != uri {
			changed = true
		}
		record.Media.URI = uri
	}
	if volume, ok := event.Volume(); ok {
		if record.Volume != volume {
			changed = true
		}
		record.Volume = volume
	}
	if muted, ok := event.Muted(); ok {
		if record.Muted != muted {
			changed = true
		}
		record.Muted = muted
	}
	if !changed {
		return nil, recoveryPlan{}
	}
	return []Change{{Kind: PlayerUpdated, Player: record.clone()}}, recoveryPlan{}
}

// applyReachability updates the model from a reachability probe - reachable
// maps player ID to whether it answered - and reports what changed. It is
// the other half of Online alongside applyTopology: that sets Present, this
// sets Reachable, and it is only ever a change in the pair together that is
// an online or offline transition - see diffReachability for why presence on
// its own must never be enough to undo what a probe decided.
func (h *Household) applyReachability(reachable map[string]bool) []Change {
	changes, plan := h.diffReachability(reachable)
	changes = append(changes, h.executePlan(plan)...)
	h.emit(changes)
	return changes
}

func (h *Household) diffReachability(reachable map[string]bool) ([]Change, recoveryPlan) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var changes []Change
	var plan recoveryPlan

	for id, ok := range reachable {
		record, exists := h.players[id]
		if !exists || record.Reachable == ok {
			continue
		}

		wasOnline := record.Online
		record.Reachable = ok
		record.Online = record.Present && record.Reachable

		switch {
		case wasOnline && !record.Online:
			// Answered before, does not now, while the topology still lists
			// it as present - this is the unplug case the vanished branch
			// above was written for, just discovered a different way. Same
			// recovery: close its subscriptions, keep the record, say so.
			plan.closeSubs = append(plan.closeSubs, record.avSub, record.rcSub)
			record.avSub, record.rcSub = nil, nil
			if !record.Invisible {
				changes = append(changes, Change{Kind: PlayerOffline, Player: record.clone()})
			}
		case !wasOnline && record.Online:
			// Answering again. Present alone never drives this - the sweep
			// applies the topology first, and it can easily still list a
			// player that stopped answering, which is the whole bug this
			// split exists to fix. Only Reachable actually going true here
			// is allowed to bring a player back.
			plan.resubscribe = append(plan.resubscribe, id)
			plan.reread = append(plan.reread, id)
			if !record.Invisible {
				changes = append(changes, Change{Kind: PlayerOnline, Player: record.clone()})
			}
		}
	}

	h.electTopologyHost(&plan)

	return changes, plan
}

// scheduleTopologySettle stashes topology as the latest grouping seen and
// (re)starts the settle timer, cancelling whatever was pending. A topology
// event that arrives while a timer is already running - the two-event leave
// - replaces what it was waiting to apply rather than queuing behind it, so
// only the last one received ever gets applied.
func (h *Household) scheduleTopologySettle(topology *sonos.Topology) {
	h.mu.Lock()
	h.pendingTopology = topology
	if h.settleTimer != nil {
		h.settleTimer.Stop()
	}
	h.settleTimer = time.AfterFunc(h.opts.TopologySettle, h.fireSettledTopology)
	h.mu.Unlock()
}

func (h *Household) fireSettledTopology() {
	h.mu.Lock()
	topology := h.pendingTopology
	h.pendingTopology = nil
	h.settleTimer = nil
	h.mu.Unlock()
	if topology == nil {
		return
	}
	h.applyTopology(topology)
}

// executePlan carries out what a diff decided needs a network call: closing
// subscriptions that no longer apply, subscribing and re-reading players
// that need it, and moving the household's ZoneGroupTopology subscription
// if its holder is gone. It runs unlocked - subscribing and reading a
// player's state are the two things in this package that touch the network
// - and returns the further changes a re-read produces.
func (h *Household) executePlan(plan recoveryPlan) []Change {
	for _, sub := range plan.closeSubs {
		if sub == nil {
			continue
		}
		if err := sub.Close(); err != nil {
			h.logf("household: close subscription: %v", err)
		}
	}

	for _, id := range plan.resubscribe {
		address, ok := h.addressOf(id)
		if !ok || address == "" {
			continue
		}
		ctx, cancel := h.actionContext()
		avSub, avErr := h.subscriber.Subscribe(ctx, address, sonos.AVTransport)
		rcSub, rcErr := h.subscriber.Subscribe(ctx, address, sonos.RenderingControl)
		cancel()

		h.mu.Lock()
		if record, ok := h.players[id]; ok {
			if avErr == nil {
				record.avSub = avSub
			}
			if rcErr == nil {
				record.rcSub = rcSub
			}
			record.resetSeq()
		}
		h.mu.Unlock()
		if avErr != nil {
			h.logf("household: subscribe %s to AVTransport: %v", id, avErr)
		}
		if rcErr != nil {
			h.logf("household: subscribe %s to RenderingControl: %v", id, rcErr)
		}
	}

	var changes []Change
	for _, id := range plan.reread {
		address, ok := h.addressOf(id)
		if !ok || address == "" {
			continue
		}
		ctx, cancel := h.actionContext()
		state, err := h.reader.State(ctx, address)
		cancel()
		if err != nil {
			h.logf("household: read state for %s: %v", id, err)
			continue
		}

		h.mu.Lock()
		record, ok := h.players[id]
		var snapshot Player
		var changed bool
		if ok {
			// ReadAt is bookkeeping, not part of the player's state, so it
			// plays no part in this comparison - counting it would mean a
			// re-read that found nothing new still reported a change every
			// time. Same reasoning as diffEvent: a re-read that lands right
			// after a fresh subscription's seq-0 event, or after the
			// recovery plan that scheduled it already re-read this same
			// state, must not report a change for carrying a value the
			// model already held.
			changed = record.Transport != state.Transport ||
				!sameMedia(record.Media, state.Media) ||
				!sameTrack(record.Track, state.Position.Metadata) ||
				record.Volume != state.Volume ||
				record.Muted != state.Muted ||
				!samePosition(record.Position, state.Position)
			record.Transport = state.Transport
			record.Media = state.Media
			record.Track = state.Position.Metadata
			record.Volume = state.Volume
			record.Muted = state.Muted
			record.Position = state.Position
			record.ReadAt = time.Now()
			snapshot = record.clone()
		}
		h.mu.Unlock()
		if ok && changed {
			changes = append(changes, Change{Kind: PlayerUpdated, Player: snapshot})
		}
	}

	if plan.needTopologySub && plan.topologyTarget != "" {
		ctx, cancel := h.actionContext()
		sub, err := h.subscriber.Subscribe(ctx, plan.topologyTarget, sonos.ZoneGroupTopology)
		cancel()
		if err != nil {
			h.logf("household: subscribe topology on %s: %v", plan.topologyTarget, err)
		} else {
			h.mu.Lock()
			h.topoSub = sub
			h.topoHost = plan.topologyHostID
			h.mu.Unlock()
		}
	}

	return changes
}

func (h *Household) addressOf(id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.players[id]
	if !ok {
		return "", false
	}
	return record.Address, true
}
