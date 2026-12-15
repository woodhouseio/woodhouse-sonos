# woodhouse-sonos

A woodhouse bridge for Sonos speakers, driven entirely over the local network.

Sonos publishes a cloud Control API and no supported LAN one, so this uses the
UPnP/SOAP interface every player has served on port 1400 since the beginning:
SSDP to find them, SOAP to control them, GENA subscriptions for state that
arrives as it changes. No account, no OAuth, no traffic leaving the house. It
is undocumented and unsupported, which is the price of local, and it is the
same interface Home Assistant and SoCo have run on for years.

Two binaries share one library:

- **`woodhouse-sonos`** - the bridge. Finds the household and publishes every
  visible player as a woodhouse device.
- **`sonosctl`** - a command-line tool for probing players directly. This is
  where the protocol gets worked out, and it stays the quickest way to see what
  a player actually does.

```sh
task build        # the bridge
task tool -- discover
task test
```

## Where it has got to

Finding players, reading the household's grouping and playback state,
subscribing to changes so they arrive on their own, driving transport, volume
and grouping, and publishing all of it to woodhouse. The bridge is deployed and
has run for days, through subscription renewals and a speaker being unplugged
and put back.

```
$ sonosctl discover
ROOM        ADDRESS            MODEL               VERSION     ID
Kitchen     192.0.2.10:1400    Sonos One SL (S18)  84.1-60110  RINCON_000ABBCCDDEE01400

$ sonosctl topology
Lounge + 1
  Lounge   192.0.2.11:1400  coordinator  stereo pair
  Lounge   192.0.2.12:1400  bonded
  Bedroom  192.0.2.13:1400               battery 100% charging
Kitchen
  Kitchen  192.0.2.10:1400  coordinator

$ sonosctl state
GROUP    STATE            SOURCE    VOLUME  POSITION  NOW PLAYING
Bedroom  PLAYING          radio     36      24:49     Rain
Kitchen  PAUSED_PLAYBACK  line-in   35                Spotify

$ sonosctl -for 20s watch
23:12:25  Bedroom  AVTransport       PLAYING  Rain
23:12:25  Bedroom  RenderingControl  volume 36
23:12:25  Kitchen  AVTransport       PLAYING  Kid Drama - In Mind
23:13:07  Kitchen  AVTransport       PLAYING  Naibu - Achille
```

Flags go before the command. `watch -for 20s` would leave the flag unparsed,
so a command that takes no arguments rejects them rather than quietly waiting
on a default nobody asked for.

`sonosctl describe <host>` does the same for one known address, skipping
multicast entirely. That path matters: multicast does not cross VLANs, wifi
isolation or most container networks, so a bridge that can only find players by
searching is a bridge that stops working the moment the network gets
interesting.

## The bridge

```sh
woodhouse-sonos --store ./sonos.db --addr core.example:4000
```

`--store` is required, and so is `--addr` unless `WOODHOUSE_CORE_ADDR` is set.
`--id` names the bridge to woodhouse (default `$WOODHOUSE_CLIENT_ID`, else
`sonos`), `-v` turns on debug logging, and `--seed` names a player address to
start from, repeatable, for a network where multicast does not carry.

Nothing else needs configuring: one reachable player enumerates the whole
household, and everything after that arrives as events rather than being
polled for.

**The bridge host has to be reachable from the speakers**, not just the other
way round. A player is handed a callback URL and POSTs to it when something
changes, so a bridge NATed away from its own speakers gets no events at all -
see the event notes below.

### Installing from Woodhouse

woodhouse-core can install this bridge as a container from its client store,
and asks for the settings in `woodhouse-client.json` (`config_schema`). Inside
the container the bridge reads its configuration from the environment:

| Variable | Meaning |
|---|---|
| `WOODHOUSE_CORE_ADDR` | core address, e.g. `unix:///run/woodhouse/core.sock`; used when `--addr` is not given |
| `WOODHOUSE_CLIENT_ID` | bridge ID; used when `--id` is not given |
| `WOODHOUSE_PAIR_TOKEN_FILE` | file holding the install token, so the bridge pairs without a manual comparison |
| `WOODHOUSE_CLIENT_CONFIG` | JSON of the settings entered at install: `seed` (array of player addresses) and `debug` (bool) |

A flag set on the command line wins over `WOODHOUSE_CLIENT_CONFIG`, which wins
over the built-in default.

### What a player looks like in woodhouse

Schema v2: endpoint `0` holds what is true of the whole device, endpoint `1`
is the player. A player is one logical unit - one transport, one volume, one
queue - so it has no reason for a second endpoint. A stereo pair or a bonded
surround set is already one visible player to Sonos.

| Endpoint | Service | What it carries |
| --- | --- | --- |
| `0` | `info` | room name (renameable), model, serial, firmware, a link to the player's own page |
| `0` | `online` | reachable or not, last seen |
| `0` | `battery` | portables only: level, and whether it is charging |
| `1` | `media_playback` | state, title, artist, album, now playing, elapsed, duration, art; `play`, `pause`, `stop`, `next`, `previous` |
| `1` | `volume` | this room's level and mute; the group's level and mute (feature `group`); `step(delta)` |
| `1` | `media_sources` | the household's favourites then playlists; `play(id)` starts one here |
| `1` | `group` (a `mode`) | which room this one is playing with, or standalone |
| `1` | `source` (a `generic`) | queue, radio, line-in, TV, or following another player |

**Only visible players become devices.** A bonded satellite, the silent half
of a stereo pair and a BOOST all answer discovery like any other player, and
none of them is a room anyone can address. The topology is what tells them
apart.

`source` has no home in the v2 catalogue, so it stays a generic service with
one read-only enum, `value`.

Album art is pulled only when something asks for it, rather than pushed on
every track change, which is what makes exposing it at all affordable.

### Volume in a group

`level` and `muted` are always this player's own, and are written to its own
address. `group_level` and `group_muted` are the whole group's:

- Every member of a group of two or more shows the same values, read from the
  coordinator, and writes go to the coordinator whichever member is used.
- A player on its own is a group of one, so they mirror its own level and
  mute. That keeps them honest when a group dissolves, since an attribute that
  has appeared cannot be hidden again.
- `step(delta)` moves this player's own level, not the group's.
- The group values are read when the topology changes, not on every
  `GroupRenderingControl` change: nothing subscribes to that service, so a
  group volume changed from the Sonos app shows up late.

### Identity

A device is keyed by the player's RINCON - `sonos` plus its digits, so
`sonos000abbccddee01400`. It survives a rename in the app and an address
change from DHCP, which is what woodhouse needs of a device ID: zone
membership and favourites hang off it.

The name comes from the topology's `ZoneName`, never from the description
document, which can still be reporting the old name hours after a rename.

### Favourites and playlists

Both lists are household-wide - `ContentDirectory` answers the same from
every player - so the bridge reads them from whichever player is online,
every five minutes, and lists them on every device in `media_sources`:
favourites first, then playlists. Each entry's id is its `ContentDirectory`
object ID (`FV:2/N` or `SQ:N`), which is a position in the player's own list,
so an id is only as stable as the list. `play(id)` starts one in that player's
group. The lists are cached
under `sonos.library`, so a restart does not leave the pickers empty until a
speaker answers.

How a favourite starts depends on what it is. A radio station, a stream, a
line-in, the TV or an audiobook goes straight to the transport, with the
`r:resMD` the favourite carries sent back as its metadata word for word. An
album, a track or a service playlist is cleared into the queue first and
played from the top, which is what the Sonos app does too. Sonos playlists
always take the queue path.

`sonosctl favourites` and `sonosctl playlists` list them;
`sonosctl -room Kitchen favourite "Kitchen Radio"` and
`sonosctl -room Kitchen playlist "Dinner Party"` play one by hand.

### Renaming

The name is writable, and unlike a BRAVIA the player itself can be told:
`DeviceProperties.SetZoneAttributes` renames the room for the Sonos app and
everything else on the network, not just for woodhouse. It takes the icon and
a configuration string alongside the name, and nothing says whether writing
those as empty clears the icon chosen in the app, so the current values are
read back first and only the name is replaced.

The topology event that follows is what confirms the rename; the device sets
the name straight away so the UI does not wait on it, and the next topology
reading corrects it if the player disagreed. `sonosctl -room Kitchen rename
Snug` does the same by hand.

### Grouping

Grouping is an attribute on each player, not a device of its own. woodhouse
has no way to remove a device once added, so a device per live group would
leave a dead one behind after every regroup.

Each player's `group` offers `standalone` and the other rooms in the
household. Picking a room joins that room's group - naming a member works as
well as naming its coordinator, since the join resolves the coordinator
itself. Picking `standalone` leaves. Everyone in a group reads the same value,
the coordinator's room, including the coordinator.

Group volume and group mute appear on the coordinator alone, because
`GroupRenderingControl` answers for the whole group and only the coordinator
can act on it. `volume` and `muted` stay per-room throughout.

Everything transport-related goes to the coordinator, resolved from the
household model rather than by asking the network each time. A member accepts
a play or a skip and does nothing useful with it.

### Players it has already met

Every player met is recorded under `sonos.known` and republished at the next
start, offline, before anything is discovered. A speaker switched off at the
wall never appears in a fresh topology read, so waiting for discovery would
drop its device exactly when someone wants it back - and the device would take
its history with it.

A player that stops answering is marked offline and kept, never removed. One
that reboots gets a new boot sequence, which is the cue to resubscribe and
re-read rather than to treat it as a new speaker.

### Deploying

```sh
task init-deploy   # writes the DEPLOY_* variables into .env
task deploy        # build for the target, copy it over, restart the service
```

`misc/systemd/woodhouse-sonos.service` is a user unit for the far end, with
placeholder paths matching what `init-deploy` defaults to. Install it to
`~/.config/systemd/user/` and enable it before the first `task deploy`, which
restarts it by name.

## Discovery notes

- The search target is `urn:schemas-upnp-org:device:ZonePlayer:1`, which only
  Sonos answers, and the description document has to agree it is a ZonePlayer.
  Two filters, because a device published to woodhouse in error is harder to
  remove than one never published.
- The search goes out once per interface address rather than from a single
  socket, so a host with a VPN or docker bridge up still reaches the network the
  speakers are actually on.
- Three probes per interface. A lost datagram is a missing speaker, and nothing
  retries UDP.
- `X-RINCON-HOUSEHOLD` names the system a player belongs to. Two households on
  one network share nothing, and only this header tells them apart.
- `X-RINCON-BOOTSEQ` bumps on reboot. Once event subscriptions exist, a changed
  boot sequence is the signal that they are gone and need renewing.
- Bonded players answer the search like any other: a sub, or the two surrounds
  of a home theatre set, each show up as their own player. They should not
  become their own woodhouse devices. The topology is what tells them apart.

## Topology notes

`GetZoneGroupState` on any one player returns the whole household, so a single
reachable player is enough to enumerate the rest - including any that a search
missed. It is the source of truth for three things a bridge cannot work
without:

- **Names.** `ZoneName` follows a rename at once; the `roomName` in a player's
  own description document can still be the old one hours later. Observed on a
  renamed Roam, which discovery called by its factory name while the topology
  already called it by its room. The topology wins.
- **Which players are real.** Bonded players carry `Invisible="1"`, and a home
  theatre's satellites are nested inside their player. Only the visible ones
  should become woodhouse devices.
- **Where control goes.** Every player sits in a group, alone or not, and only
  the coordinator answers usefully to play, pause or a track change. Group IDs
  change whenever grouping does, so nothing may be keyed on them - the player's
  RINCON is the stable identity.

## State notes

`sonosctl state` reads each group's coordinator: `GetTransportInfo`,
`GetPositionInfo`, `GetMediaInfo`, `GetVolume`, `GetMute`, plus
`GetGroupVolume`. All reads, none of them touch playback.

- **`NOT_IMPLEMENTED` is an answer.** Players return it for the position and
  the metadata of anything that has no position to report - an analogue line-in
  and, observed here, a Spotify Connect session (`x-sonos-vli:`). That is not
  the same as being at 0:00 of a zero-length track, so `Position.Timed` says
  which it is. An endless stream is the other way round: a real `0:00:00`
  length that is genuinely playing.
- **What is playing hides in three different places.** A queued track has
  `dc:title` and `dc:creator`; a station puts its name in the media metadata
  and the current track in `r:streamContent`; a line-in has nothing at all.
  `State.NowPlaying()` looks in that order.
- **The source is only knowable from the URI scheme.** `x-rincon-queue:` is the
  queue, `x-sonosapi-*` a station, `x-sonos-vli:` and `x-rincon-stream:` a line
  in, `x-sonos-htastream:` the TV. `x-rincon:` means the player is following
  another one, so its own transport is worthless and the coordinator has to be
  asked.
- **Album art comes back as a path, not a URL** (`/getaa?...`), and is resolved
  against the player's own address. Art from a streaming service arrives
  absolute and is left alone.
- **Group volume and player volume are separate services.**
  `GroupRenderingControl` holds the level the whole group moves around;
  `RenderingControl` holds each room's own. Both read the same on a group of
  one.

## Event notes

`sonos.Listener` subscribes over GENA: the player is handed a callback URL and
POSTs a `NOTIFY` to it whenever something changes. State arrives in
milliseconds instead of on the next sweep, and a household of any size costs
nothing while it is quiet.

- **The callback has to be reachable from the player.** The listener serves on
  an ephemeral port on every interface (the bridge binary uses fixed TCP 3500
  instead, and sends SSDP searches from fixed UDP 1901, so a host firewall can
  allow both from the players' network), and the callback host is the address
  this machine has *on the route to that player*, taken from the routing table
  rather than assumed - a bridge host with a VPN up would otherwise hand out an
  address the speaker cannot answer. A bridge behind NAT from its own speakers
  cannot use eventing at all.
- **Subscriptions expire and must be renewed.** Players grant an hour; renewal
  goes out at half that, so one failure is not enough to lose the subscription.
  A player that has rebooted answers a renewal `412 Precondition Failed`, which
  is the cue to subscribe afresh rather than to give up - the same event
  `X-RINCON-BOOTSEQ` announces from the other direction.
- **Unsubscribing on the way out matters.** A player holds a dead subscription
  for its full timeout, retrying a callback nobody is listening on.
- **Events carry only what changed.** `AVTransport` and `RenderingControl` wrap
  it in a `LastChange` document, doubly escaped, keyed by instance - always 0.
  `ZoneGroupTopology` instead sends the whole household document, so a grouping
  change needs no follow-up read. `SEQ` counts from 0 per subscription; a gap
  means an event was missed and the state should be re-read.
- **Volume arrives per channel.** `Master` is the room's volume; `LF` and `RF`
  only mean anything on a stereo pair and must not overwrite it.

Two extras fall out of the topology document: `VanishedDevices` names players the
household remembers but cannot reach, which is how a switched-off speaker keeps
its woodhouse device instead of disappearing; and portables report battery in
the `MoreInfo` attribute (`BattPct`, `BattChg`, `BattTmp`) rather than through
any service of their own.

## Container image

Releases (tags `v*`) are published to `ghcr.io/woodhouseio/woodhouse-sonos:<version>` (linux/amd64 and linux/arm64, `FROM scratch`, non-root uid 65532). The client manifest (`woodhouse-client.json`) is embedded as the OCI label `io.woodhouse.client`.

- The store directory is `/data` (default `--store /data`); mount a volume there. `--addr` or `WOODHOUSE_CORE_ADDR` must be supplied.
- Host networking is required: SSDP discovery replies and UPnP event callbacks from the players do not survive NAT (`--network host`).
- Local build: `task image` builds on the Linux host named by `IMAGE_HOST` in `.env` (rsync, cross-compile, rootless podman via `nix shell`; no push).
