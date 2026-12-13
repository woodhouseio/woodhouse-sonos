// Package player models a Sonos player as a woodhouse device.
//
// Grouping is a mode service on each player device, not a device of its
// own - see PLAN.md's Phase 4 notes. A woodhouse device can never be removed
// once added (see woodhouse-bravia's tv/manager.go), so minting a device for
// every live group would leave a trail of dead devices behind every regroup.
// Device layout is 1:1 with visible players instead.
//
// Schema v2 shape of one device:
//
//	endpoint "0" (root)  info (rename enabled), online, battery (portables only)
//	endpoint "1"         media_playback, volume (feature group), media_sources,
//	                     mode "group", generic "source"
//
// A player is one logical unit - one transport, one volume, one queue - so
// everything it plays and controls lives on the single endpoint "1".
// Nothing here has a reason for a second endpoint: a stereo pair or a bonded
// surround set is already presented by Sonos as one visible player.
package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/bridges/attributes"
	"github.com/jimjibone/wh/v2/bridges/services"
	"github.com/jimjibone/wh/v2/types"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/woodhouseio/woodhouse-sonos/household"
	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

const (
	// albumArtTimeout bounds the on-demand fetch behind the art attribute.
	// It is pulled lazily, on request, rather than pushed on every track
	// change - the whole point of an image attribute over a URL one.
	albumArtTimeout = 5 * time.Second
	// maxAlbumArt bounds the fetch. Sonos serves art scaled well under this;
	// anything bigger is not art this bridge should be relaying.
	maxAlbumArt = 4 << 20

	// playerEndpointID holds the player's own services. The root endpoint
	// "0" keeps the device-wide ones.
	playerEndpointID = "1"
)

// Playback states published on media_playback's "state" attribute. They are
// the schema's own vocabulary, not sonos.TransportState's UPnP spellings.
const (
	statePlaying       = "playing"
	statePaused        = "paused"
	stateStopped       = "stopped"
	stateTransitioning = "transitioning"
	// standalone is the "group" value and option for a player playing on its
	// own, and the coordinator RINCON reads back to itself for the same case.
	standalone = "standalone"
)

// coordinatorResolver returns a client for the coordinator of the group
// rincon currently belongs to, and the coordinator's own RINCON. Every
// transport-related call goes to the coordinator - a member accepts it and
// does nothing useful - and the household already knows the grouping, so
// this is a lookup rather than a sonos.Client.Coordinator round trip per
// action.
//
// The RINCON travels alongside the client because PlayItem's queue path
// needs it to build an x-rincon-queue: URI - Manager.coordinatorFor already
// has it for free from household.Player.Coordinator, so it is threaded
// through here rather than asked for again with a Locate round trip.
type coordinatorResolver func(rincon string) (*sonos.Client, string, error)

// roomResolver returns a client for a visible player named zoneName, for
// joining a group by room name. It does not have to be the room's
// coordinator - sonos.Client.JoinGroupOf resolves that itself, which is what
// lets naming a member still join the right group.
type roomResolver func(zoneName string) (*sonos.Client, error)

// Device is one Sonos player as a woodhouse device.
type Device struct {
	id     string // woodhouse device ID
	rincon string // stable identity: survives a rename and an address change

	coordinatorFor coordinatorResolver
	roomClient     roomResolver
	httpClient     *http.Client

	dev *bridges.Device
	log *log.Context

	mu      sync.Mutex
	address string // this player's own control address
	artURL  string // last known absolute album art URL, fetched on request
	grouped bool   // in a group of more than one visible player
	// sourcesByID maps a media_sources id back to the Item it came from,
	// guarded by mu since Manager.refreshLibrary replaces it from its own
	// goroutine. Nil until the first applyLibrary.
	sourcesByID map[string]sonos.Item

	playback *services.MediaPlayback
	volume   *services.Volume
	sources  *services.MediaSources

	// source is what the player is playing from (queue, radio, line-in...).
	// There is no v2 service for it, so it stays a generic with one
	// read-only enum attribute.
	source      *services.Generic
	sourceValue *attributes.Enum

	group *services.Mode

	battery *services.Battery // portables only; nil otherwise
}

// DeviceID derives a stable woodhouse ID from a player's RINCON, e.g.
// "RINCON_000000000000001400" becomes "sonos000000000000001400".
//
// The RINCON is the identity to key on: it survives a rename in the app and
// an address change from DHCP, which is exactly what woodhouse needs a
// device ID to do. The "RINCON_" prefix is dropped first - passing it to
// bridges.DeviceID as is would keep the word "rincon" in the result and
// change every existing ID. An unusable RINCON gives "".
func DeviceID(rincon string) string {
	id, err := bridges.DeviceID("sonos", strings.TrimPrefix(rincon, "RINCON_"))
	if err != nil {
		return ""
	}
	return id
}

// NewDevice builds the woodhouse device for a player.
//
// Every service is declared here: the SDK cannot add a service or make an
// attribute writable later, so the full shape has to exist from the start,
// including for a player restored from the known store that has not been
// seen yet this run. Attributes with nothing to say until a live read
// happens are Optional and simply appear when they first have a value.
func NewDevice(k Known, coordinatorFor coordinatorResolver, roomClient roomResolver, httpClient *http.Client) *Device {
	id := DeviceID(k.ID)
	d := &Device{
		id:             id,
		rincon:         k.ID,
		coordinatorFor: coordinatorFor,
		roomClient:     roomClient,
		httpClient:     httpClient,
		address:        k.Address,
		dev:            bridges.NewDevice(id, clientsapi.Device_DEVICE),
		log:            log.NewContext(log.DefaultLogger, id, log.DebugLevel),
	}

	d.describe(k)
	d.addPlayback()
	d.addVolume()
	d.addSources()
	d.addSource()
	d.addGroup()
	if k.HasBattery {
		d.addBattery()
	}

	// A restored player, or one just met for the first time, may well be
	// switched off - claim nothing until Apply hears otherwise from the
	// household. Mirrors woodhouse-bravia's tv.NewDevice.
	d.dev.Online.Online.Set(false)

	return d
}

// ID returns the woodhouse device ID.
func (d *Device) ID() string { return d.id }

// Bridged returns the underlying woodhouse device, for registration.
func (d *Device) Bridged() *bridges.Device { return d.dev }

func (d *Device) describe(k Known) {
	// The zone name is the authority - the description document a fresh
	// discovery.Describe would read goes stale immediately after a rename in
	// the app, while the topology's ZoneName follows it at once.
	d.dev.Info.Name.Set(k.ZoneName)
	if k.ModelName != "" {
		d.dev.Info.Model.Set(k.ModelName)
	}
	d.dev.Info.Manufacturer.Set("Sonos")
	if k.SerialNumber != "" {
		d.dev.Info.SerialNumber.Set(k.SerialNumber)
	}
	if k.SoftwareVersion != "" {
		d.dev.Info.FirmwareVersion.Set(k.SoftwareVersion)
	}
	if k.Address != "" {
		d.dev.Info.WebURL.Set("http://" + k.Address + "/")
	}
	d.dev.Info.EnableRename(d.rename)
}

// run is the common wrapper for every user-initiated action on this device:
// an offline player refuses up front rather than timing out against an
// address nothing answers on, and everything else gets sonos's fault
// translated into something a user can act on.
func (d *Device) run(what string, fn func(ctx context.Context) error) error {
	if !d.dev.Online.Online.Get() {
		return fmt.Errorf("%s is offline", d.dev.Info.Name.Get())
	}
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
	defer cancel()

	err := fn(ctx)
	if err != nil {
		d.log.Warnf("%s failed: %s", what, err)
	}
	return describeActionError(err)
}

// coordinatorClient is the coordinator of this player's group - never the
// player itself unless it coordinates, since a member would accept a
// transport call and do nothing.
func (d *Device) coordinatorClient() (*sonos.Client, error) {
	client, _, err := d.coordinatorFor(d.rincon)
	return client, err
}

func (d *Device) addPlayback() {
	d.playback = services.NewMediaPlayback("")
	d.playback.SetAlias("Playback")

	d.playback.OnPlay(func() error { return d.transport("play", (*sonos.Client).Play) })
	d.playback.OnPause(func() error { return d.transport("pause", (*sonos.Client).Pause) })
	d.playback.OnStop(func() error { return d.transport("stop", (*sonos.Client).Stop) })
	d.playback.OnNext(func() error { return d.transport("next", (*sonos.Client).Next) })
	d.playback.OnPrevious(func() error { return d.transport("previous", (*sonos.Client).Previous) })
	d.playback.Art.OnImageRequest(d.fetchAlbumArt)

	d.dev.Endpoint(playerEndpointID).AddService(d.playback)
}

// transport sends one transport call to the coordinator - never the player
// itself, which would accept the call and do nothing.
func (d *Device) transport(what string, call func(*sonos.Client, context.Context) error) error {
	return d.run(what, func(ctx context.Context) error {
		client, err := d.coordinatorClient()
		if err != nil {
			return err
		}
		return call(client, ctx)
	})
}

// fetchAlbumArt pulls the art for whatever is currently playing, the moment
// someone asks for it. Nothing is pushed on every track change - that is
// what makes an image attribute here cheap.
func (d *Device) fetchAlbumArt() ([]byte, error) {
	d.mu.Lock()
	url := d.artURL
	d.mu.Unlock()
	if url == "" {
		return nil, errors.New("no album art for what is currently playing")
	}

	ctx, cancel := context.WithTimeout(context.Background(), albumArtTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build album art request: %w", err)
	}
	client := d.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch album art: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch album art: HTTP %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxAlbumArt))
}

// addVolume declares the volume service with the group feature on every
// player, since a player can be grouped at any time and a feature cannot be
// added later.
//
// Group volume design:
//   - level and muted are always this player's own, and go to its own
//     address, grouped or not.
//   - group_level and group_muted are the whole group's, and every member of
//     a multi-member group shows the same values: they are read from, and
//     written to, the group's coordinator (GroupRenderingControl answers
//     only there), whichever member the user is looking at.
//   - A player in a group of one has no group other than itself, so
//     group_level and group_muted mirror its own level and muted. This also
//     means they never go stale when a group dissolves, which matters since
//     an Optional attribute that has appeared can never be hidden again.
//   - step(delta) moves this player's own level, not the group's.
func (d *Device) addVolume() {
	d.volume = services.NewVolume("", services.VolumeFeatureGroup)
	d.volume.SetAlias("Volume")

	d.volume.Level.OnWrite(func(v int64) error {
		return d.run("set volume", func(ctx context.Context) error {
			return d.ownClient().SetVolume(ctx, int(v))
		})
	})
	d.volume.Muted.OnWrite(func(v bool) error {
		return d.run("set mute", func(ctx context.Context) error {
			return d.ownClient().SetMute(ctx, v)
		})
	})
	d.volume.OnStep(func(p types.VolumeStepParams) error {
		return d.run("step volume", func(ctx context.Context) error {
			level, err := d.ownClient().SetRelativeVolume(ctx, int(p.Delta))
			if err != nil {
				return err
			}
			d.volume.Level.Set(int64(level))
			return nil
		})
	})
	d.volume.GroupLevel.OnWrite(func(v int64) error {
		return d.run("set group volume", func(ctx context.Context) error {
			client, err := d.coordinatorClient()
			if err != nil {
				return err
			}
			return client.SetGroupVolume(ctx, int(v))
		})
	})
	d.volume.GroupMuted.OnWrite(func(v bool) error {
		return d.run("set group mute", func(ctx context.Context) error {
			client, err := d.coordinatorClient()
			if err != nil {
				return err
			}
			return client.SetGroupMute(ctx, v)
		})
	})

	d.dev.Endpoint(playerEndpointID).AddService(d.volume)
}

// ownClient is this player's own address - level and mute are per-player and
// go there, never to the coordinator.
func (d *Device) ownClient() *sonos.Client {
	d.mu.Lock()
	address := d.address
	d.mu.Unlock()
	return sonos.New(address)
}

// rename asks the player itself to change its room name. It is what
// services.Info.EnableRename calls when a user renames the device from
// woodhouse; EnableRename has already trimmed the name and refused an empty
// one before this is reached, but sonos.Client.Rename still checks for
// itself, since it is a library entry point a caller can reach without going
// through the SDK at all.
//
// The topology stays the authority on the name: the ZoneGroupTopology event
// that follows a rename carries the new ZoneName, and Apply will set the same
// value again, harmlessly, or correct it if the player disagreed. Setting it
// here too just means the UI does not have to wait for that event to arrive.
func (d *Device) rename(name string) error {
	if !d.dev.Online.Online.Get() {
		return fmt.Errorf("%s is offline", d.dev.Info.Name.Get())
	}
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
	defer cancel()
	if err := d.ownClient().Rename(ctx, name); err != nil {
		d.log.Warnf("rename failed: %s", err)
		return describeActionError(err)
	}
	d.dev.Info.Name.Set(name)
	return nil
}

// addSource declares what the player is playing from. media_playback has no
// attribute for it and nothing else in the catalogue fits, so it is a
// generic service holding one read-only enum.
func (d *Device) addSource() {
	d.source = services.NewGeneric("source")
	d.source.SetAlias("Source")
	d.sourceValue = attributes.NewEnum("value", clientsapi.Permissions_PERM_READONLY, attributes.Required,
		string(sonos.SourceQueue), string(sonos.SourceRadio), string(sonos.SourceLineIn),
		string(sonos.SourceTV), string(sonos.SourceGrouped), string(sonos.SourceAirPlay),
		string(sonos.SourceEmpty), string(sonos.SourceUnknown),
	)
	d.source.AddAttribute(d.sourceValue)
	d.dev.Endpoint(playerEndpointID).AddService(d.source)
}

// addGroup declares the group picker: a mode service whose options are
// "standalone" plus every other room.
func (d *Device) addGroup() {
	d.group = services.NewMode("group")
	d.group.SetAlias("Group")
	d.group.Value.SetOptions([]string{standalone})
	d.group.Value.Set(standalone)
	d.group.Value.OnWrite(func(target string) error {
		return d.run("set group", func(ctx context.Context) error {
			return d.setGroup(ctx, target)
		})
	})
	d.dev.Endpoint(playerEndpointID).AddService(d.group)
}

// setGroup joins or leaves a group. Naming a member rather than a
// coordinator still works: JoinGroupOf resolves the group's coordinator for
// itself from the target's own topology read.
//
// Writing this device's own name back is refused before anything is sent:
// once the coordinator of a multi-member group reads as its own name (see
// applyGrouping), that name is one of its own options, and picking it is a
// no-op regroup - not a request to join. Left alone it would reach
// JoinGroupOf's own "cannot join itself" refusal, once own.Address happened
// to equal other.Address, which says nothing a caller can act on.
func (d *Device) setGroup(ctx context.Context, target string) error {
	if target == standalone {
		_, err := d.ownClient().Leave(ctx)
		return err
	}
	if target == d.dev.Info.Name.Get() {
		return fmt.Errorf("%s already coordinates its own group - nothing to join", target)
	}
	other, err := d.roomClient(target)
	if err != nil {
		return err
	}
	return d.ownClient().JoinGroupOf(ctx, other)
}

// applyGrouping refreshes the "group" mode - the rooms this player could
// join, and who it is currently grouped with - and the volume service's
// group attributes. Called by Manager on every GroupingChanged and whenever a
// player is added or removed, since either can change who else is available
// to join.
//
// grouped says whether this player is in a group with more than one visible
// member, coordinator or not; see addVolume for what that does to
// group_level and group_muted.
func (d *Device) applyGrouping(ctx context.Context, options []string, value string, grouped bool) {
	d.group.Value.SetOptions(options)
	d.group.Value.Set(value)

	d.mu.Lock()
	d.grouped = grouped
	d.mu.Unlock()

	if !grouped {
		d.mirrorGroupVolume()
		return
	}
	client, err := d.coordinatorClient()
	if err != nil {
		d.log.Debugf("resolve coordinator for group volume: %s", err)
		return
	}
	if level, err := client.GroupVolume(ctx); err == nil {
		d.volume.GroupLevel.Set(int64(level))
	} else {
		d.log.Debugf("read group volume: %s", err)
	}
	if muted, err := client.GroupMuted(ctx); err == nil {
		d.volume.GroupMuted.Set(muted)
	} else {
		d.log.Debugf("read group mute: %s", err)
	}
}

// mirrorGroupVolume publishes this player's own level and mute as its group
// ones, for a player that is not grouped. Nothing is published for an
// attribute the player has not reported yet.
func (d *Device) mirrorGroupVolume() {
	if d.volume.Level.IsSet() {
		d.volume.GroupLevel.Set(d.volume.Level.Get())
	}
	if d.volume.Muted.IsSet() {
		d.volume.GroupMuted.Set(d.volume.Muted.Get())
	}
}

func (d *Device) addSources() {
	d.sources = services.NewMediaSources("")
	d.sources.SetAlias("Favourites and playlists")
	d.sources.OnPlay(func(p types.MediaSourcesPlayParams) error {
		return d.run("play source", func(ctx context.Context) error {
			return d.playSource(ctx, p.ID)
		})
	})
	d.dev.Endpoint(playerEndpointID).AddService(d.sources)
}

// applyLibrary refreshes the media_sources list with what the household
// currently has: favourites first, then playlists.
//
// Both lists are household-wide - FV:2 and SQ: answer the same for every
// player - so Manager owns them and pushes the result to every device here,
// rather than each device browsing ContentDirectory for itself. The id of a
// source is the item's ContentDirectory object ID ("FV:2/N" for a
// favourite, "SQ:N" for a playlist), so the two kinds cannot collide and
// duplicate titles are no longer a problem. Those are positions in the
// player's own lists: a source id is only as stable as the list, and play
// against an id that has since gone is refused.
func (d *Device) applyLibrary(favourites, playlists []sonos.Item) {
	items := make([]types.MediaSourcesSourcesItem, 0, len(favourites)+len(playlists))
	byID := make(map[string]sonos.Item, len(favourites)+len(playlists))
	for _, list := range [][]sonos.Item{favourites, playlists} {
		for _, item := range list {
			if _, exists := byID[item.ID]; exists || item.ID == "" {
				continue
			}
			byID[item.ID] = item
			items = append(items, types.MediaSourcesSourcesItem{ID: item.ID, Name: item.Title})
		}
	}

	d.mu.Lock()
	d.sourcesByID = byID
	d.mu.Unlock()

	d.sources.SetSources(items)
}

// playSource resolves id against the last list applyLibrary published and
// plays it. An id no longer in the list is refused with a message that says
// so.
func (d *Device) playSource(ctx context.Context, id string) error {
	d.mu.Lock()
	item, ok := d.sourcesByID[id]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%q is not a favourite or playlist woodhouse currently knows about", id)
	}
	// Sent to the coordinator - never this player itself, the same rule every
	// other transport action follows - with the coordinator's own RINCON for
	// PlayItem's queue path to build an x-rincon-queue: URI from.
	client, coordinatorID, err := d.coordinatorFor(d.rincon)
	if err != nil {
		return err
	}
	return client.PlayItem(ctx, item, coordinatorID)
}

// addBattery puts the battery service on the root endpoint: charge is a
// property of the whole device, not of the player endpoint. Charging is part
// of services.Battery.
func (d *Device) addBattery() {
	d.battery = services.NewBattery("")
	d.dev.AddService(d.battery)
}

// Apply publishes one household reading onto the device's services.
//
// Info fields (name, address, software version) are only set when the
// reading actually carries a value, since those never regress to empty - a
// player that has not been described yet simply has nothing new to say.
// Track and position fields are different: they are always set, including to
// empty or zero, because they describe what is playing *now*, and once an
// Optional attribute has appeared it can never be hidden again - leaving it
// at a stale non-empty value after a track or source change would be a lie
// (see applyPlayback).
func (d *Device) Apply(p household.Player) {
	if p.Address != "" {
		d.mu.Lock()
		d.address = p.Address
		d.mu.Unlock()
		d.dev.Info.WebURL.Set("http://" + p.Address + "/")
	}
	if p.Name != "" {
		// ZoneName is the authority - it follows a rename in the app
		// immediately, while the description document that named this
		// device at construction can lag behind.
		d.dev.Info.Name.Set(p.Name)
	}
	if p.SoftwareVersion != "" {
		d.dev.Info.FirmwareVersion.Set(p.SoftwareVersion)
	}

	d.dev.Online.Online.Set(p.Online)
	if !p.LastSeen.IsZero() {
		d.dev.Online.LastSeen.Set(p.LastSeen)
	}

	d.applyPlayback(p)
	d.applyVolume(p)
	d.applySource(p)
	d.applyBattery(p)
}

// setOffline marks the device as no longer tracked at all, keeping the last
// known lastSeen rather than resetting it to now - lastSeen means "last time
// this player was confirmed online", and this is not that.
//
// Called for household.PlayerRemoved: unlike a vanish, household drops the
// player entirely rather than keeping it Present-but-unreachable, so nothing
// else ever tells this device to stop claiming it is online. A woodhouse
// device can never be deleted, so it has to say so itself.
func (d *Device) setOffline(lastSeen time.Time) {
	d.dev.Online.Online.Set(false)
	if !lastSeen.IsZero() {
		d.dev.Online.LastSeen.Set(lastSeen)
	}
}

// applyPlayback always sets title, artist, album, the cached album art URL,
// and elapsed/duration - including clearing them to empty or zero - rather
// than only when the incoming reading has something. A line-in, or a track
// with no artist tag, must not go on showing the previous track's details:
// once an Optional attribute has a value it cannot be hidden again, so empty
// is the only honest way to say "not this time". Clearing artURL also stops
// art serving a stale image on the next fetch.
func (d *Device) applyPlayback(p household.Player) {
	d.playback.State.Set(playbackState(p.Transport.State))
	d.playback.NowPlaying.Set(nowPlaying(p))

	var title, artist, album, artURL string
	if p.Track != nil {
		title, artist, album, artURL = p.Track.Title, p.Track.Artist, p.Track.Album, p.Track.AlbumArtURI
	}
	d.playback.Title.Set(title)
	d.playback.Artist.Set(artist)
	d.playback.Album.Set(album)
	d.mu.Lock()
	d.artURL = artURL
	d.mu.Unlock()

	// Position.Timed is false for a line-in or Spotify Connect, and even when
	// true the position does not tick between reads - it is only as fresh as
	// the last one.
	var elapsed, duration time.Duration
	if p.Position.Timed {
		elapsed, duration = p.Position.Elapsed, p.Position.Duration
	}
	d.playback.Elapsed.Set(elapsed)
	d.playback.Duration.Set(duration)
}

// playbackState maps sonos's UPnP transport state onto the schema's
// vocabulary. An unrecognised or not-yet-read state reads as stopped - the
// safest default, since nothing here should claim to be playing something it
// is not.
func playbackState(state sonos.TransportState) string {
	switch state {
	case sonos.Playing:
		return statePlaying
	case sonos.Paused:
		return statePaused
	case sonos.Transitioning:
		return stateTransitioning
	default:
		return stateStopped
	}
}

// nowPlaying is a one-line description of what is playing, reusing
// sonos.State.NowPlaying's precedence: a station puts the current track in
// StreamContent, a queue track carries a title and artist, and a line-in
// carries nothing at all - Media's own metadata is the last resort, since
// that is where a station's name (rather than what it is currently playing)
// lives.
func nowPlaying(p household.Player) string {
	if track := p.Track; track != nil {
		if stream := strings.TrimSpace(track.StreamContent); stream != "" {
			return stream
		}
		if track.Title != "" {
			if track.Artist != "" {
				return track.Artist + " - " + track.Title
			}
			return track.Title
		}
	}
	if media := p.Media.Metadata; media != nil && media.Title != "" {
		return media.Title
	}
	return ""
}

func (d *Device) applyVolume(p household.Player) {
	d.volume.Level.Set(int64(p.Volume))
	d.volume.Muted.Set(p.Muted)

	d.mu.Lock()
	grouped := d.grouped
	d.mu.Unlock()
	if !grouped {
		d.mirrorGroupVolume()
	}
}

func (d *Device) applySource(p household.Player) {
	d.sourceValue.Set(string(p.Media.Source()))
}

func (d *Device) applyBattery(p household.Player) {
	if d.battery == nil || p.Battery == nil {
		return
	}
	d.battery.Level.Set(int64(p.Battery.Percent))
	d.battery.Charging.Set(p.Battery.Charging)
}
