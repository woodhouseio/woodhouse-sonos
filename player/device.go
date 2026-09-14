// Package player models a Sonos player as a woodhouse device.
//
// Grouping is an enum attribute on each player device, not a device of its
// own - see PLAN.md's Phase 4 notes. A woodhouse device can never be removed
// once added (see woodhouse-bravia's tv/manager.go), so minting a device for
// every live group would leave a trail of dead devices behind every regroup.
// Device layout is 1:1 with visible players instead.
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
	"github.com/jimjibone/wh/v1/bridges"
	"github.com/jimjibone/wh/v1/bridges/attributes"
	"github.com/jimjibone/wh/v1/bridges/services"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v1/clients"
	"github.com/jimjibone/woodhouse-sonos/household"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

const (
	// albumArtTimeout bounds the on-demand fetch behind the album_art
	// attribute. It is pulled lazily, on request, rather than pushed on every
	// track change - the whole point of an image attribute over a URL one.
	albumArtTimeout = 5 * time.Second
	// maxAlbumArt bounds the fetch. Sonos serves art scaled well under this;
	// anything bigger is not art this bridge should be relaying.
	maxAlbumArt = 4 << 20
)

// Playback states published on the "state" attribute. These are woodhouse's
// own vocabulary, not sonos.TransportState's UPnP spellings - PAUSED_PLAYBACK
// reads oddly next to "play" and "stop" in a picker.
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

	playback   *services.Generic
	state      *attributes.Enum
	nowPlaying *attributes.Text
	title      *attributes.Text
	artist     *attributes.Text
	album      *attributes.Text
	elapsed    *attributes.Duration
	duration   *attributes.Duration
	albumArt   *attributes.Image

	volume      *services.Generic
	volumeLevel *attributes.Int
	volumeMuted *attributes.Bool
	groupLevel  *attributes.Int
	groupMuted  *attributes.Bool

	source *services.Enum
	group  *services.Enum

	favourites     *services.Generic
	favouritesPlay *attributes.Enum
	playlists      *services.Generic
	playlistsPlay  *attributes.Enum
	// byTitle map title back to the Item it came from, guarded by mu since
	// Manager.refreshLibrary replaces them from its own goroutine. Nil until
	// the first applyLibrary, the same as any Optional attribute that has
	// nothing to say yet.
	favouritesByTitle map[string]sonos.Item
	playlistsByTitle  map[string]sonos.Item

	battery  *services.Battery
	charging *attributes.Bool
}

// DeviceID derives a stable woodhouse ID from a player's RINCON, e.g.
// "RINCON_000E58C3A8B801400" becomes "sonos000e58c3a8b801400".
//
// The RINCON is the identity to key on: it survives a rename in the app and
// an address change from DHCP, which is exactly what woodhouse needs a
// device ID to do.
func DeviceID(rincon string) string {
	return "sonos" + strings.ToLower(strings.TrimPrefix(rincon, "RINCON_"))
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
	d.addSource()
	d.addGroup()
	d.addFavourites()
	d.addPlaylists()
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
		d.dev.Info.WebUrl.Set("http://" + k.Address + "/")
	}
	d.dev.Info.EnableRename(d.rename)
}

func (d *Device) addPlayback() {
	d.playback = services.NewGeneric("playback")
	d.playback.SetAlias("Playback")

	d.state = attributes.NewEnum("state", clientsapi.Permissions_PERM_READWRITE, attributes.Required)
	d.nowPlaying = attributes.NewText("now_playing", clientsapi.Permissions_PERM_READONLY, attributes.Required)
	d.title = attributes.NewText("title", clientsapi.Permissions_PERM_READONLY, attributes.Optional)
	d.artist = attributes.NewText("artist", clientsapi.Permissions_PERM_READONLY, attributes.Optional)
	d.album = attributes.NewText("album", clientsapi.Permissions_PERM_READONLY, attributes.Optional)
	d.elapsed = attributes.NewDuration("elapsed", clientsapi.Permissions_PERM_READONLY, attributes.Optional, 0, 0, 0)
	d.duration = attributes.NewDuration("duration", clientsapi.Permissions_PERM_READONLY, attributes.Optional, 0, 0, 0)
	next := attributes.NewBool("next", clientsapi.Permissions_PERM_WRITEONLY, attributes.Required)
	previous := attributes.NewBool("previous", clientsapi.Permissions_PERM_WRITEONLY, attributes.Required)
	d.albumArt = attributes.NewImage("album_art")

	d.playback.AddAttribute(d.state, d.nowPlaying, d.title, d.artist, d.album,
		d.elapsed, d.duration, next, previous, d.albumArt)
	d.playback.OnAction(d.actionHandler(actionRouter{
		"state": func(ctx context.Context, val *clientsapi.Value) error {
			return d.setState(ctx, val.GetEnum().GetValue())
		},
		"next": func(ctx context.Context, _ *clientsapi.Value) error {
			return d.skip(ctx, true)
		},
		"previous": func(ctx context.Context, _ *clientsapi.Value) error {
			return d.skip(ctx, false)
		},
	}))
	d.dev.AddService(d.playback)

	// Fixed options, set only now that AddService has wired the attribute's
	// pusher - calling SetOptions any earlier panics against a nil push func,
	// the same ordering woodhouse-bravia's addChannel relies on.
	d.state.SetOptions([]string{statePlaying, statePaused, stateStopped, stateTransitioning})
	d.albumArt.OnImageRequest(d.fetchAlbumArt)
}

// setState maps a "state" write onto the coordinator's transport. Writing
// "transitioning" is refused: it is something a player answers with, not
// something a caller can ask it to become.
func (d *Device) setState(ctx context.Context, value string) error {
	client, _, err := d.coordinatorFor(d.rincon)
	if err != nil {
		return err
	}
	switch value {
	case statePlaying:
		return client.Play(ctx)
	case statePaused:
		return client.Pause(ctx)
	case stateStopped:
		return client.Stop(ctx)
	case stateTransitioning:
		return fmt.Errorf("%q cannot be set directly - it is reported, not requested", stateTransitioning)
	default:
		return fmt.Errorf("unknown playback state %q", value)
	}
}

// skip sends Next or Previous to the coordinator - never the player itself,
// which would accept the call and do nothing.
func (d *Device) skip(ctx context.Context, forward bool) error {
	client, _, err := d.coordinatorFor(d.rincon)
	if err != nil {
		return err
	}
	if forward {
		return client.Next(ctx)
	}
	return client.Previous(ctx)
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

func (d *Device) addVolume() {
	d.volume = services.NewGeneric("volume")
	d.volume.SetAlias("Volume")

	d.volumeLevel = attributes.NewInt("level", clientsapi.Permissions_PERM_READWRITE,
		attributes.Required, 0, 100, 1, clientsapi.Unit_UNIT_UNDEFINED)
	d.volumeMuted = attributes.NewBool("muted", clientsapi.Permissions_PERM_READWRITE, attributes.Required)
	// group_level and group_muted only ever get a value on the coordinator of
	// a group with more than one visible member - see applyGrouping - so they
	// are Optional and simply never appear on a standalone player or a member.
	d.groupLevel = attributes.NewInt("group_level", clientsapi.Permissions_PERM_READWRITE,
		attributes.Optional, 0, 100, 1, clientsapi.Unit_UNIT_UNDEFINED)
	d.groupMuted = attributes.NewBool("group_muted", clientsapi.Permissions_PERM_READWRITE, attributes.Optional)

	d.volume.AddAttribute(d.volumeLevel, d.volumeMuted, d.groupLevel, d.groupMuted)
	d.volume.OnAction(d.actionHandler(actionRouter{
		"level": func(ctx context.Context, val *clientsapi.Value) error {
			return d.ownClient().SetVolume(ctx, int(val.GetInt().GetValue()))
		},
		"muted": func(ctx context.Context, val *clientsapi.Value) error {
			return d.ownClient().SetMute(ctx, val.GetBool().GetValue())
		},
		"group_level": func(ctx context.Context, val *clientsapi.Value) error {
			client, _, err := d.coordinatorFor(d.rincon)
			if err != nil {
				return err
			}
			return client.SetGroupVolume(ctx, int(val.GetInt().GetValue()))
		},
		"group_muted": func(ctx context.Context, val *clientsapi.Value) error {
			client, _, err := d.coordinatorFor(d.rincon)
			if err != nil {
				return err
			}
			return client.SetGroupMute(ctx, val.GetBool().GetValue())
		},
	}))
	d.dev.AddService(d.volume)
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

func (d *Device) addSource() {
	d.source = services.NewEnum("source")
	d.source.SetAlias("Source")
	// attributes.Enum has no SetPerms, unlike attributes.Text (which
	// services.Info.EnableRename uses for exactly this purpose), so read-only
	// is enforced here in the action handler rather than in the published
	// schema - selecting a source is not implementable over this API.
	d.source.OnAction(func(*clientsapi.ActionRequest, func(*clientsapi.ActionResponse)) error {
		return errors.New("source cannot be changed from woodhouse")
	})
	d.dev.AddService(d.source)

	d.source.Value.SetOptions([]string{
		string(sonos.SourceQueue), string(sonos.SourceRadio), string(sonos.SourceLineIn),
		string(sonos.SourceTV), string(sonos.SourceGrouped), string(sonos.SourceAirPlay),
		string(sonos.SourceEmpty), string(sonos.SourceUnknown),
	})
}

func (d *Device) addGroup() {
	d.group = services.NewEnum("group")
	d.group.SetAlias("Group")
	d.group.OnAction(d.actionHandler(actionRouter{
		"value": func(ctx context.Context, val *clientsapi.Value) error {
			return d.setGroup(ctx, val.GetEnum().GetValue())
		},
	}))
	d.dev.AddService(d.group)

	d.group.Value.SetOptions([]string{standalone})
	d.group.Value.Set(standalone)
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

// applyGrouping refreshes the "group" service: the rooms this player could
// join, and who it is currently grouped with. Called by Manager on every
// GroupingChanged and whenever a player is added or removed, since either can
// change who else is available to join.
//
// coordinates says whether this player is currently the coordinator of a
// group with more than one visible member - the only case group_level and
// group_muted are ever populated, since GroupRenderingControl answers for the
// whole group and only the coordinator can act on it.
func (d *Device) applyGrouping(ctx context.Context, options []string, value string, coordinates bool) {
	d.group.Value.SetOptions(options)
	d.group.Value.Set(value)

	if !coordinates {
		return
	}
	client := d.ownClient()
	if level, err := client.GroupVolume(ctx); err == nil {
		d.groupLevel.Set(int64(level))
	} else {
		d.log.Debugf("read group volume: %s", err)
	}
	if muted, err := client.GroupMuted(ctx); err == nil {
		d.groupMuted.Set(muted)
	} else {
		d.log.Debugf("read group mute: %s", err)
	}
}

func (d *Device) addFavourites() {
	d.favourites = services.NewGeneric("favourites")
	d.favourites.SetAlias("Favourites")
	// Write-only: picking a favourite has no lasting value to read back - the
	// web UI renders an enum as a searchable list, the same pattern
	// woodhouse-bravia's "remote" service uses for a handset's key table.
	d.favouritesPlay = attributes.NewEnum("play", clientsapi.Permissions_PERM_WRITEONLY, attributes.Required)
	d.favourites.AddAttribute(d.favouritesPlay)
	d.favourites.OnAction(d.actionHandler(actionRouter{
		"play": func(ctx context.Context, val *clientsapi.Value) error {
			return d.playFavourite(ctx, val.GetEnum().GetValue())
		},
	}))
	d.dev.AddService(d.favourites)
}

func (d *Device) addPlaylists() {
	d.playlists = services.NewGeneric("playlists")
	d.playlists.SetAlias("Playlists")
	d.playlistsPlay = attributes.NewEnum("play", clientsapi.Permissions_PERM_WRITEONLY, attributes.Required)
	d.playlists.AddAttribute(d.playlistsPlay)
	d.playlists.OnAction(d.actionHandler(actionRouter{
		"play": func(ctx context.Context, val *clientsapi.Value) error {
			return d.playPlaylist(ctx, val.GetEnum().GetValue())
		},
	}))
	d.dev.AddService(d.playlists)
}

// applyLibrary refreshes the favourites and playlists pickers with what the
// household currently has.
//
// Both lists are household-wide - FV:2 and SQ: answer the same for every
// player - so Manager owns them and pushes the result to every device here,
// rather than each device browsing ContentDirectory for itself. Duplicate
// titles keep the first and drop the rest, the same rule groupOptions applies
// to room names that collide.
func (d *Device) applyLibrary(favourites, playlists []sonos.Item) {
	d.mu.Lock()
	d.favouritesByTitle = itemsByTitle(favourites)
	d.playlistsByTitle = itemsByTitle(playlists)
	d.mu.Unlock()

	d.favouritesPlay.SetOptions(itemTitles(favourites))
	d.playlistsPlay.SetOptions(itemTitles(playlists))
}

// itemsByTitle indexes a list for playFavourite/playPlaylist to resolve a
// picked title against, keeping the first of any duplicate.
func itemsByTitle(items []sonos.Item) map[string]sonos.Item {
	byTitle := make(map[string]sonos.Item, len(items))
	for _, item := range items {
		if _, exists := byTitle[item.Title]; exists {
			continue
		}
		byTitle[item.Title] = item
	}
	return byTitle
}

// itemTitles is the option list for an enum built from items, in order, with
// a duplicate title dropped rather than offered twice.
func itemTitles(items []sonos.Item) []string {
	seen := make(map[string]bool, len(items))
	titles := make([]string, 0, len(items))
	for _, item := range items {
		if seen[item.Title] {
			continue
		}
		seen[item.Title] = true
		titles = append(titles, item.Title)
	}
	return titles
}

// playFavourite resolves title against the last favourites list applyLibrary
// published and plays it. A title no longer in the list is refused with a
// message that says so, rather than the generic "no attribute" a stale enum
// value would otherwise produce.
func (d *Device) playFavourite(ctx context.Context, title string) error {
	d.mu.Lock()
	item, ok := d.favouritesByTitle[title]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%q is not a favourite woodhouse currently knows about", title)
	}
	return d.playLibraryItem(ctx, item)
}

// playPlaylist is playFavourite's counterpart for the playlists list.
func (d *Device) playPlaylist(ctx context.Context, title string) error {
	d.mu.Lock()
	item, ok := d.playlistsByTitle[title]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%q is not a playlist woodhouse currently knows about", title)
	}
	return d.playLibraryItem(ctx, item)
}

// playLibraryItem sends item to the coordinator - never this player itself,
// the same rule every other transport action follows (see setState) - with
// the coordinator's own RINCON for PlayItem's queue path to build an
// x-rincon-queue: URI from.
func (d *Device) playLibraryItem(ctx context.Context, item sonos.Item) error {
	client, coordinatorID, err := d.coordinatorFor(d.rincon)
	if err != nil {
		return err
	}
	return client.PlayItem(ctx, item, coordinatorID)
}

func (d *Device) addBattery() {
	d.battery = services.NewBattery("battery")
	// Charging is not part of services.Battery, so it is added alongside
	// Level on the same service - a device declares every attribute it will
	// ever need up front, the same rule that governs services.
	d.charging = attributes.NewBool("charging", clientsapi.Permissions_PERM_READONLY, attributes.Optional)
	d.battery.AddAttribute(d.charging)
	d.dev.AddService(d.battery)
}

// actionHandler wraps a router so every service on this device reports
// failures the same way: an offline player refuses up front rather than
// timing out against an address nothing answers on, and everything else
// gets sonos's fault translated into something a user can act on.
func (d *Device) actionHandler(router actionRouter) services.ActionHandler {
	return func(req *clientsapi.ActionRequest, _ func(*clientsapi.ActionResponse)) error {
		if !d.dev.Online.Online.Get() {
			return fmt.Errorf("%s is offline", d.dev.Info.Name.Get())
		}
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()

		err := router.handle(ctx, req)
		if err != nil {
			d.log.Warnf("action on %s failed: %s", req.GetServiceId(), err)
		}
		return describeActionError(err)
	}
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
		d.dev.Info.WebUrl.Set("http://" + p.Address + "/")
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
// album_art serving a stale image on the next fetch.
func (d *Device) applyPlayback(p household.Player) {
	d.state.Set(playbackState(p.Transport.State))
	d.nowPlaying.Set(nowPlaying(p))

	var title, artist, album, artURL string
	if p.Track != nil {
		title, artist, album, artURL = p.Track.Title, p.Track.Artist, p.Track.Album, p.Track.AlbumArtURI
	}
	d.title.Set(title)
	d.artist.Set(artist)
	d.album.Set(album)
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
	d.elapsed.Set(elapsed)
	d.duration.Set(duration)
}

// playbackState maps sonos's UPnP transport state onto woodhouse's own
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
	d.volumeLevel.Set(int64(p.Volume))
	d.volumeMuted.Set(p.Muted)
}

func (d *Device) applySource(p household.Player) {
	d.source.Value.Set(string(p.Media.Source()))
}

func (d *Device) applyBattery(p household.Player) {
	if d.battery == nil || p.Battery == nil {
		return
	}
	d.battery.Level.Set(int64(p.Battery.Percent))
	d.charging.Set(p.Battery.Charging)
}
