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

Discovery only. Everything below it - transport control, volume, groups,
events - is still to come.

```
$ sonosctl discover
ROOM        ADDRESS            MODEL               VERSION     ID
Kitchen     192.0.2.10:1400    Sonos One SL (S18)  84.1-60110  RINCON_000ABBCCDDEE01400
```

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
  become their own woodhouse devices. Telling them apart needs the zone group
  topology, which is the next step.
