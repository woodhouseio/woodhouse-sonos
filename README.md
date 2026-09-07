# woodhouse-sonos

A woodhouse bridge for Sonos speakers, driven entirely over the local network.

Sonos publishes a cloud Control API and no supported LAN one, so this uses the
UPnP/SOAP interface every player has served on port 1400 since the beginning:
SSDP to find them, SOAP to control them, GENA subscriptions for state that
arrives as it changes. No account, no OAuth, no traffic leaving the house. It
is undocumented and unsupported, which is the price of local, and it is the
same interface Home Assistant and SoCo have run on for years.

Two binaries will share one library:

- **`woodhouse-sonos`** - the bridge. Not written yet.
- **`sonosctl`** - a command-line tool for probing players directly. This is
  where the protocol gets worked out, and it stays the quickest way to see what
  a player actually does.

```sh
task tool -- discover
task test
```

## Where it has got to

Finding players, reading the household's grouping and playback state, and
subscribing to changes so they arrive on their own. Everything that changes
anything - transport, volume, grouping - is still to come.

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
  an ephemeral port on every interface, and the callback host is the address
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
