# Plan

Where this is going, and what is left. Done so far: discovery, zone group
topology, read-only state, GENA event subscriptions, control, grouping, a
live household model, and the bridge itself, deployed and running. All of it
exercised against real speakers.

The order below is deliberate - each phase is usable on its own, and each one
answers a question the next depends on.

## Phase 1: control - done

The write side of the same three services, in `sonos`.

- **AVTransport**: `Play`, `Pause`, `Stop`, `Next`, `Previous`, `Seek` (by
  `REL_TIME` and `TRACK_NR`), `SetPlayMode` for shuffle and repeat.
- **RenderingControl**: `SetVolume`, `SetRelativeVolume`, `SetMute`.
- **GroupRenderingControl**: `SetGroupVolume`, `SetRelativeGroupVolume`,
  `SetGroupMute` - the level a whole group moves around, which the per-player
  service cannot do.
- **Everything transport-related goes to the coordinator.** A member accepts
  the call and does nothing useful with it, so the client should take the group
  from the topology rather than trusting the caller to have picked right.
- **Faults are the interesting part.** `701` is "transition not available",
  which is what a stopped queue or a line-in answers to `Next`. These need to
  come back as something a bridge can act on, not just an error string.
- `sonosctl play|pause|next|volume` to drive it by hand.

Done: the writes live in `sonos/control.go` and `sonos/volume.go`, with
`Client.Coordinator` taking the group from the topology so a transport call
cannot land on a member. Faults carry sentinel errors, so
`errors.Is(err, sonos.ErrTransitionNotAvailable)` tells "nothing to skip to"
apart from a speaker that is not answering. `sonosctl -room <name>` drives it
by hand: `play`, `pause`, `stop`, `next`, `prev`, `seek`, `playmode`, `volume`,
`groupvolume`, `mute`, `groupmute`. Every action has a success test and a fault
test.

Two things the live run turned up, worth keeping for the phases that follow.
Setting shuffle has to read the current mode first, or it clobbers repeat - the
six-value enum conflates them, and `SHUFFLE` means shuffle *and* repeat all.
And `seek track N` indexes the *shuffled* order, so restoring a saved position
only works once the play mode is back.

**Live testing needs care.** These are the speakers in the house. Nominate one
player, save its volume and transport state first, restore after. Never touch a
player that is playing to someone.

## Phase 2: grouping - done

Grouping is control, but it is a different model and worth separating.

- **Join**: `SetAVTransportURI("x-rincon:" + coordinatorID)` on the player that
  is joining.
- **Leave**: `BecomeCoordinatorOfStandaloneGroup` on the player that is
  leaving.
- Group membership changes arrive as a `ZoneGroupTopology` event, so the model
  updates itself without a follow-up read.
- Open question, still open and deliberately deferred to Phase 4: what a group
  looks like in woodhouse. A device per room is the obvious mapping, but then
  "play in the kitchen and the bedroom together" has nowhere to live. Decide
  before the bridge is written, since it sets the device layout.

Done: `sonos/grouping.go` has `Join`, `JoinGroupOf`, `Leave` and
`DelegateCoordination`. `JoinGroupOf` is the one to call - it resolves the
group's coordinator itself, so naming a member still joins the right player.
`Client.Locate` came out of `Coordinator` to support it, and is the only way to
get a player's own RINCON, since a `Client` is nothing but an address.

`DelegateGroupCoordinationTo` sent to a non-coordinator answers success and
changes nothing, so `DelegateCoordination` checks the caller's position with
`Locate` first and refuses rather than failing silently. Joining or delegating
to yourself is refused for the same reason.

Two things the live run settled. Membership changes do arrive as
`ZoneGroupTopology` events, as assumed above - but a leave emits *two* of them,
an intermediate grouping and then the final one, so a model driven by events
sees a stale picture for a moment and must not treat the first as settled.
That belongs in Phase 3. And a coordinator leaving a group hands the role on by
itself: the response names the player it delegated to, and the rest of the
group carries on.

**A regroup can cost a queue.** During the live run one player's queue contents
were replaced and could not be put back - the transport state had been saved,
the queue listing had not. Save the queue with `Browse` on `Q:0` before
regrouping anything whose queue matters, not just its position.

## Phase 3: household model - done

A live picture of the household, in a package of its own, driven by events
rather than polling. This is what the bridge sits on.

- Topology plus per-player state, keyed by RINCON.
- Updated from events; re-read state when a `SEQ` gap says an event was missed.
- **Recovery is the whole job here.** A player that reboots gets a new
  `BootSeq` and forgets its subscriptions; one that moves address stops
  answering. Each needs a different response, and none of them should look
  like a device disappearing.
- **An unplugged player does not go to `VanishedDevices`.** That was the
  assumption here and it is wrong: a speaker pulled off the wall for two
  minutes stayed listed as a present group member the whole time, so nothing
  in the topology ever said it had gone. `VanishedDevices` is a real signal
  and still worth handling, but it is not the one that catches a power cut.
  Reachability has to be asked about separately - probe each player on the
  sweep - and it has to be kept apart from what the topology says, or a
  player that is present but dead gets resurrected on every pass.
- Rediscover on a timer as a backstop, the way woodhouse-bravia sweeps every
  minute - multicast is not reliable enough to be the only way a player is
  found.

Done: package `household`, which imports nothing outside this module and knows
nothing about woodhouse. `Players`, `Player` and `Groups` hand out copies safe
to hold while the model moves; `OnChange` pushes what changed, called outside
the lock so a consumer can read the model back from its own callback.

`Online` turned out to be two facts wearing one name. It is now `Present` (the
topology lists it) and `Reachable` (it answered the last probe), with `Online`
the two together. Keeping them apart is what stops a present-but-dead player
being resurrected on every sweep.

A source change does arrive on the event stream, in `AVTransportURI`, so
`sonos.Event` grew `TransportURI` and `Source`. Without them the source would
have sat wrong until the next sweep read it back, which is most of the point of
being event-driven.

Confirmed by pulling a speaker off the wall for two minutes: offline about 80
seconds later - one sweep plus the probe, so this is never instant - the record
kept and still listed throughout, no flapping, then online again on being
plugged back in, with the `BootSeq` change driving the resubscribe and the
re-read. No restart.

## Phase 4: the bridge - done

`woodhouse-sonos` at the repo root, following woodhouse-bravia: a `Manager`
that keeps a `bridges.Device` per visible player.

- **Identity**: the RINCON, which survives renames and address changes. Name
  from the topology's `ZoneName`, not the description document - it goes stale
  after a rename.
- **Only visible players.** Bonded satellites, the far half of a stereo pair
  and a BOOST must not become devices.
- **Services**, from what `wh` provides:
  - `info` - model, serial, firmware, a link to the player's own web page
  - `online` - reachable or not, last seen
  - `generic` "playback" - transport state, what is playing, position
  - `generic` "volume" - level and mute
  - `enum` "source" - queue, radio, line-in, TV
  - `battery` - portables only, from the topology's `MoreInfo`
- **Known players survive being switched off**, stored the way bravia stores
  `bravia.known`. A speaker at the wall switch should not take its device with
  it.
- Album art: the player serves it at `/getaa`, so it can be exposed as an image
  attribute. Worth checking how heavy that is before wiring it to every track
  change.

Done when: the bridge runs against woodhouse-core, and the speakers appear,
respond and recover from being unplugged.

Done: run against core for over a day, with a speaker pulled off the wall and
plugged back in - its device stayed, went offline, and came back. Package
`player` has the `Manager` and the per-player `Device`, with `main.go` wiring
them to a bridge the way woodhouse-bravia does. `household.Player` grew a `Location`, so
the model, serial and firmware can be read once from the description document
and cached in `sonos.known` beside everything else a restored player needs.

The open question from Phase 2 is settled: grouping is an enum on each player,
offering `standalone` and every other room. A device can never be removed from
woodhouse, so a device per live group would leave one behind after every
regroup. Everyone in a group reads the same value - the coordinator's room,
the coordinator included, which is the one case worth stating because reading
`standalone` there would be a lie.

Four things the review caught, all of them the kind that only bite later. A
coordinator read as `standalone` while genuinely grouped. An abandoned
`bridges.Device` leaked its goroutine, since the SDK starts one per device and
only `Close` stops it. A player that leaves the topology outright gets
`PlayerRemoved` and no `PlayerOffline` - household only emits that for one
that *vanished* - so its device would have claimed to be online forever, on a
device nothing can delete. And metadata was only written when non-empty, so a
move to line-in kept serving the last track's artist and album art.

Noted while stress-testing and not fixed here: `bridges.Device.Init` writes
`sendState` unsynchronised against the read in `Device.run`, which `-race`
catches on a plain `AddDevice`. That is the `wh` module's, not this one's.

## Phase 5: ship it - done

- Bridge tasks in the Taskfile (`build`, `deploy`) - only the tool tasks exist
  so far.
- systemd unit, `.env` deploy variables, README for running it.
- Run it for a few days before calling it done. Subscription renewal only
  happens every half hour, and nothing has yet run long enough to see one.

Done: `task build`, `task run` and `task deploy` alongside
the tool tasks, and `misc/systemd/woodhouse-sonos.service` as a user unit with
the placeholder paths `init-deploy` already defaults to. That unit carries a
`Restart=on-failure` the other woodhouse units do not, because a player holds
its GENA subscription for a full hour after the process behind it dies and
spends that hour POSTing at nothing.

The `.env` variables needed no work - `init-deploy` already wrote the same
`DEPLOY_*` set woodhouse-bravia uses. The README now covers running it, what
each service carries, and how grouping reads.

## Later, maybe

- **Announcements over the 1443 API.** `audioClip` plays over the top of what
  is on without stopping it, which is the interesting one for a house. It is a
  different transport - TLS, a websocket, and a well-known API key - so it is a
  separate piece of work, not an extension of the SOAP client.
- **Favourites and playlists** through `ContentDirectory`, so something other
  than what is already queued can be started - built, awaiting a live run.
  `Browse` on `FV:2` and `SQ:`, household-wide, so the Manager reads them
  from any online player every five minutes and pushes the titles to every
  device as write-only enums, the way bravia's `remote` offers a key table.
  A favourite carries `r:resMD`, which is the metadata to send back verbatim;
  a playlist carries none, so the minimal document SoCo builds is sent
  instead. Radio, streams, line-in, TV and audiobooks go straight to
  `SetAVTransportURI`; everything else is cleared into the queue and played
  from track 1. Fault 804 on an already-empty queue is the state wanted and
  is swallowed. No `ContentDirectory` subscription yet - a five-minute
  re-browse is one small SOAP call, and favourites do not change often.
- **Renaming a player from woodhouse** through `DeviceProperties` - done.
  `SetZoneAttributes` takes the name, the icon and a configuration string
  together, and nothing documents whether writing the icon as empty - which is
  what SoCo has always done - clears the one chosen in the app. So `Rename`
  reads the current attributes first and writes only the name over them. The
  topology event that follows is what confirms it; the device sets the name
  at once so the UI need not wait. Confirmed live on a single player. What
  renaming the visible half of a stereo pair does to the pair is unknown -
  there is no pair in the house to try it on.
- **Alarms**, which Sonos keeps in its own service and which nothing else
  exposes.
- **A read-only enum that the schema agrees is read-only.** `attributes.Enum`
  in the `wh` SDK has no `SetPerms`, unlike `attributes.Text` - which is what
  `services.Info.EnableRename` uses for exactly this. So the `source` service
  is read-only only because its action handler refuses every write: the
  schema woodhouse publishes still claims read-write, and the web UI will
  offer a picker that always errors. The fix belongs in the `wh` module, as a
  `SetPerms` on `attributes.Enum` to match `attributes.Text`. The alternative
  - a `generic` service carrying a read-only enum attribute of its own -
  works without touching `wh`, but gives up the `ENUM` service type and
  whatever the web UI renders differently for it.

## Open questions

- How a group is represented in woodhouse (see Phase 2). Everything downstream
  depends on it.
- Whether a stereo pair should read as one device with the pair's name, which
  is what the app shows, or as the visible player it technically is.
- Whether the bridge should hold subscriptions to every player, or only to
  coordinators and re-subscribe as grouping changes. Every player is simpler
  and costs little while the house is quiet.
