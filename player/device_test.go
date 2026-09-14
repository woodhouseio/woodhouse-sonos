package player

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-sonos/household"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

// testLog is a Context that discards everything, for tests that need one but
// do not care what it says.
func testLog() *log.Context {
	return log.NewContext(log.DefaultLogger, "test", log.FatalLevel+1)
}

func noCoordinator(string) (*sonos.Client, string, error) {
	return nil, "", errors.New("no coordinator resolver configured for this test")
}

func noRoom(string) (*sonos.Client, error) {
	return nil, errors.New("no room resolver configured for this test")
}

func newTestDevice(t *testing.T, k Known) *Device {
	t.Helper()
	d := NewDevice(k, noCoordinator, noRoom, nil)
	d.log = testLog()
	return d
}

func TestDeviceID(t *testing.T) {
	// woodhouse keys zone membership and favourites off this ID, so it has to
	// be stable and free of the RINCON_ prefix that reads awkwardly as a key.
	const want = "sonos000e58c3a8b801400"
	if got := DeviceID("RINCON_000E58C3A8B801400"); got != want {
		t.Errorf("DeviceID = %q, want %q", got, want)
	}
	// The RINCON prefix is always uppercase on the wire, but the hex digits
	// after it are not guaranteed to be - lowercasing them must not change
	// the answer, or a restart would orphan the device's zone and favourites.
	if got := DeviceID("RINCON_000e58c3a8b801400"); got != want {
		t.Errorf("DeviceID hex case: got %q, want %q", got, want)
	}
}

// A RINCON without the usual prefix still needs a stable key: the prefix is
// only ever stripped, never assumed.
func TestDeviceIDWithoutPrefix(t *testing.T) {
	got := DeviceID("000E58C3A8B801400")
	if got != "sonos000e58c3a8b801400" {
		t.Errorf("DeviceID = %q", got)
	}
}

var exampleKnownDevice = Known{
	ID:              "RINCON_000E58C3A8B801400",
	ZoneName:        "Kitchen",
	Address:         "192.0.2.10:1400",
	Location:        "http://192.0.2.10:1400/xml/device_description.xml",
	ModelName:       "One SL",
	SerialNumber:    "00-11-22-33-44-55:B",
	SoftwareVersion: "80.1-1",
}

// A restored device must start offline: it may well be switched off, and
// until it exists in woodhouse there is nothing to prove otherwise.
func TestNewDeviceStartsOffline(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	if d.dev.Online.Online.Get() {
		t.Error("a newly built device should not claim to be online")
	}
	if got := d.dev.Info.Name.Get(); got != "Kitchen" {
		t.Errorf("name = %q", got)
	}
	if got := d.dev.Info.Manufacturer.Get(); got != "Sonos" {
		t.Errorf("manufacturer = %q, want Sonos", got)
	}
	if got := d.dev.Info.Model.Get(); got != "One SL" {
		t.Errorf("model = %q", got)
	}
	if got := d.dev.Info.WebUrl.Get(); got != "http://192.0.2.10:1400/" {
		t.Errorf("web url = %q", got)
	}
	if d.battery != nil {
		t.Error("no battery service should exist when the known record has none")
	}
}

func TestNewDeviceWithBattery(t *testing.T) {
	k := exampleKnownDevice
	k.HasBattery = true
	d := newTestDevice(t, k)
	if d.battery == nil {
		t.Fatal("battery service should exist when HasBattery is set")
	}
}

// Apply is the mapping from a household reading onto the published
// attributes - the core of what a bridge does on every change.
func TestApplyMapsPlayerOntoAttributes(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)

	seen := time.Now()
	p := household.Player{
		ID:              exampleKnownDevice.ID,
		Name:            "Kitchen",
		Address:         "192.0.2.10:1400",
		SoftwareVersion: "81.2-2",
		Online:          true,
		LastSeen:        seen,
		Transport:       sonos.Transport{State: sonos.Playing},
		Track: &sonos.TrackMetadata{
			Title: "Test Track", Artist: "Test Artist", Album: "Test Album",
		},
		Media:  sonos.Media{URI: "x-rincon-queue:RINCON_000E58C3A8B801400#0"},
		Volume: 42,
		Muted:  true,
		Position: sonos.Position{
			Timed: true, Elapsed: 30 * time.Second, Duration: 3 * time.Minute,
		},
	}
	d.Apply(p)

	if !d.dev.Online.Online.Get() {
		t.Error("device should be online")
	}
	if got := d.dev.Online.LastSeen.Get(); !got.Equal(seen) {
		t.Errorf("last seen = %v, want %v", got, seen)
	}
	if got := d.state.Get(); got != statePlaying {
		t.Errorf("state = %q, want %q", got, statePlaying)
	}
	if got := d.nowPlaying.Get(); got != "Test Artist - Test Track" {
		t.Errorf("now_playing = %q", got)
	}
	if got := d.title.Get(); got != "Test Track" {
		t.Errorf("title = %q", got)
	}
	if got := d.artist.Get(); got != "Test Artist" {
		t.Errorf("artist = %q", got)
	}
	if got := d.album.Get(); got != "Test Album" {
		t.Errorf("album = %q", got)
	}
	if got := d.elapsed.Get(); got != 30*time.Second {
		t.Errorf("elapsed = %v", got)
	}
	if got := d.duration.Get(); got != 3*time.Minute {
		t.Errorf("duration = %v", got)
	}
	if got := d.volumeLevel.Get(); got != 42 {
		t.Errorf("volume level = %d", got)
	}
	if !d.volumeMuted.Get() {
		t.Error("muted should be true")
	}
	if got := d.source.Value.Get(); got != string(sonos.SourceQueue) {
		t.Errorf("source = %q, want %q", got, sonos.SourceQueue)
	}
	if got := d.dev.Info.FirmwareVersion.Get(); got != "81.2-2" {
		t.Errorf("firmware version = %q", got)
	}
}

// Position.Timed is false for a line-in or Spotify Connect. A player that
// has never had a timed position - permanently a line-in, e.g. - still
// publishes elapsed and duration as zero rather than the reading's own
// (meaningless) Elapsed/Duration values: applyPlayback always sets them, the
// same as it always sets title/artist/album, so there is exactly one rule
// for what "nothing to report" looks like.
func TestApplyPublishesZeroPositionWhenNeverTimed(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{
		ID:       exampleKnownDevice.ID,
		Position: sonos.Position{Timed: false, Elapsed: time.Minute, Duration: time.Hour},
	})
	if got := d.elapsed.Get(); got != 0 {
		t.Errorf("elapsed = %v, want 0 when Position.Timed is false", got)
	}
	if got := d.duration.Get(); got != 0 {
		t.Errorf("duration = %v, want 0 when Position.Timed is false", got)
	}
}

// Once a timed position has been published, moving to a source with none -
// a line-in, or Spotify Connect - must clear it rather than leave the
// previous track's position showing forever: an Optional attribute that has
// appeared once can never be hidden again, so zero is the only honest value
// left once Timed goes false.
func TestApplyClearsPositionWhenTimedGoesFalse(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{
		ID:       exampleKnownDevice.ID,
		Position: sonos.Position{Timed: true, Elapsed: time.Minute, Duration: time.Hour},
	})
	if d.elapsed.Get() != time.Minute || d.duration.Get() != time.Hour {
		t.Fatalf("setup: elapsed/duration not applied")
	}

	d.Apply(household.Player{ID: exampleKnownDevice.ID, Position: sonos.Position{Timed: false}})
	if got := d.elapsed.Get(); got != 0 {
		t.Errorf("elapsed = %v, want cleared to zero once Timed goes false", got)
	}
	if got := d.duration.Get(); got != 0 {
		t.Errorf("duration = %v, want cleared to zero once Timed goes false", got)
	}
}

// Moving to a line-in - or any source with no track metadata - must clear
// the previous track's title, artist, album and cached album art, not leave
// them showing. Otherwise the art fetch would happily keep serving the old
// image.
func TestApplyClearsStaleTrackMetadataOnChange(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{
		ID: exampleKnownDevice.ID,
		Track: &sonos.TrackMetadata{
			Title: "Old Title", Artist: "Old Artist", Album: "Old Album",
			AlbumArtURI: "http://192.0.2.10:1400/getaa?item=old",
		},
	})
	if d.title.Get() != "Old Title" || d.artist.Get() != "Old Artist" || d.album.Get() != "Old Album" {
		t.Fatalf("setup: track metadata not applied")
	}
	d.mu.Lock()
	gotArt := d.artURL
	d.mu.Unlock()
	if gotArt == "" {
		t.Fatalf("setup: art URL not applied")
	}

	// A line-in carries no track metadata at all.
	d.Apply(household.Player{ID: exampleKnownDevice.ID})
	if got := d.title.Get(); got != "" {
		t.Errorf("title = %q, want cleared", got)
	}
	if got := d.artist.Get(); got != "" {
		t.Errorf("artist = %q, want cleared", got)
	}
	if got := d.album.Get(); got != "" {
		t.Errorf("album = %q, want cleared", got)
	}
	d.mu.Lock()
	gotArt = d.artURL
	d.mu.Unlock()
	if gotArt != "" {
		t.Errorf("artURL = %q, want cleared so a stale image is never served", gotArt)
	}
}

// A queue track with no artist tag must clear the field, not keep showing
// whichever artist happened to play before it.
func TestApplyClearsFieldsMissingFromNewTrack(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{ID: exampleKnownDevice.ID, Track: &sonos.TrackMetadata{
		Title: "Old Title", Artist: "Old Artist", Album: "Old Album",
	}})

	d.Apply(household.Player{ID: exampleKnownDevice.ID, Track: &sonos.TrackMetadata{Title: "New Title"}})
	if got := d.title.Get(); got != "New Title" {
		t.Errorf("title = %q, want %q", got, "New Title")
	}
	if got := d.artist.Get(); got != "" {
		t.Errorf("artist = %q, want cleared - the new track carries none", got)
	}
	if got := d.album.Get(); got != "" {
		t.Errorf("album = %q, want cleared - the new track carries none", got)
	}
}

// setOffline is what PlayerRemoved falls back to, since household never
// emits PlayerOffline for a player that leaves the topology outright.
func TestSetOffline(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.dev.Online.Online.Set(true)

	seen := time.Now().Add(-time.Minute)
	d.setOffline(seen)

	if d.dev.Online.Online.Get() {
		t.Error("device should be offline after setOffline")
	}
	if got := d.dev.Online.LastSeen.Get(); !got.Equal(seen) {
		t.Errorf("last seen = %v, want %v", got, seen)
	}
}

// A zero lastSeen - a player removed before it was ever confirmed online -
// must not overwrite whatever the device already published.
func TestSetOfflineKeepsExistingLastSeenWhenZero(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	seen := time.Now().Add(-time.Hour)
	d.dev.Online.LastSeen.Set(seen)

	d.setOffline(time.Time{})

	if got := d.dev.Online.LastSeen.Get(); !got.Equal(seen) {
		t.Errorf("last seen = %v, want the previous value %v kept", got, seen)
	}
}

// Writing a coordinator's own name back is a no-op regroup, not a join
// request - it must be refused before anything reaches the network, with a
// message better than JoinGroupOf's "cannot join itself".
func TestSetGroupRefusesOwnName(t *testing.T) {
	own := newStubSOAP(t)
	d := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	d.log = testLog()
	d.address = own.address()

	err := d.setGroup(context.Background(), d.dev.Info.Name.Get())
	if err == nil {
		t.Fatal("want an error for writing this device's own name back")
	}
	if len(own.calls()) != 0 {
		t.Errorf("own calls = %v, want none - refused before any network call", own.calls())
	}
}

func TestNowPlayingPrecedence(t *testing.T) {
	cases := []struct {
		name string
		p    household.Player
		want string
	}{
		{
			name: "stream content wins for a station",
			p: household.Player{
				Track: &sonos.TrackMetadata{StreamContent: "Artist - Song", Title: "Ignored"},
			},
			want: "Artist - Song",
		},
		{
			name: "artist and title without a stream",
			p:    household.Player{Track: &sonos.TrackMetadata{Title: "Song", Artist: "Artist"}},
			want: "Artist - Song",
		},
		{
			name: "title only",
			p:    household.Player{Track: &sonos.TrackMetadata{Title: "Song"}},
			want: "Song",
		},
		{
			name: "falls back to media metadata for a line-in with no track",
			p:    household.Player{Media: sonos.Media{Metadata: &sonos.TrackMetadata{Title: "Line In"}}},
			want: "Line In",
		},
		{
			name: "nothing playing",
			p:    household.Player{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nowPlaying(tc.p); got != tc.want {
				t.Errorf("nowPlaying = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlaybackState(t *testing.T) {
	cases := []struct {
		in   sonos.TransportState
		want string
	}{
		{sonos.Playing, statePlaying},
		{sonos.Paused, statePaused},
		{sonos.Stopped, stateStopped},
		{sonos.Transitioning, stateTransitioning},
		{sonos.TransportState(""), stateStopped},
		{sonos.TransportState("SOMETHING_UNKNOWN"), stateStopped},
	}
	for _, tc := range cases {
		if got := playbackState(tc.in); got != tc.want {
			t.Errorf("playbackState(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// faultingServer answers every request with a UPnP fault of the given code,
// so a rename's fault path can be exercised - stubSOAP in action_test.go only
// ever answers success.
func faultingServer(t *testing.T, code int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>`+
			`<detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode></UPnPError>`+
			`</detail></s:Fault></s:Body></s:Envelope>`, code)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// Renaming is per-player, unlike transport: it must go to the player's own
// address even while grouped, never to the coordinator.
func TestRenameRoutesToOwnPlayer(t *testing.T) {
	own, coordinator := newStubSOAP(t), newStubSOAP(t)
	d := newRoutingTestDevice(t, own, coordinator)

	if err := d.rename("Snug"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if !own.called("SetZoneAttributes") {
		t.Errorf("own calls = %v, want SetZoneAttributes", own.calls())
	}
	if len(coordinator.calls()) != 0 {
		t.Errorf("coordinator calls = %v, want none - rename is per-player", coordinator.calls())
	}
	if got := d.dev.Info.Name.Get(); got != "Snug" {
		t.Errorf("name = %q, want %q", got, "Snug")
	}
}

// An action on an offline player must fail with a plain message, not time out
// against an address nothing is answering on - the same rule actionHandler
// applies to every other service, but EnableRename bypasses that wrapper.
func TestRenameRefusesWhenOffline(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice) // starts offline
	err := d.rename("Snug")
	if err == nil {
		t.Fatal("want an error for a rename while offline")
	}
	if !strings.Contains(err.Error(), "offline") {
		t.Errorf("error = %v, want it to say the player is offline", err)
	}
	if got := d.dev.Info.Name.Get(); got == "Snug" {
		t.Errorf("name = %q, must not change when the rename was refused", got)
	}
}

// A fault from the player must come back as an error, and must not be
// mistaken for success by updating the published name anyway.
func TestRenameReportsFaultAsUserReadableError(t *testing.T) {
	d := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	d.log = testLog()
	d.address = faultingServer(t, 501)
	d.dev.Online.Online.Set(true)

	err := d.rename("Snug")
	if err == nil {
		t.Fatal("want an error when the player faults")
	}
	if got := d.dev.Info.Name.Get(); got == "Snug" {
		t.Errorf("name = %q, must not change when the rename failed", got)
	}
}

func TestApplyBatteryOnlyWhenPresent(t *testing.T) {
	k := exampleKnownDevice
	k.HasBattery = true
	d := newTestDevice(t, k)

	d.Apply(household.Player{ID: k.ID})
	if d.battery.Level.IsSet() {
		t.Error("battery level should stay unset until a reading carries one")
	}

	d.Apply(household.Player{ID: k.ID, Battery: &sonos.Battery{Percent: 87, Charging: true}})
	if got := d.battery.Level.Get(); got != 87 {
		t.Errorf("battery level = %d, want 87", got)
	}
	if !d.charging.Get() {
		t.Error("charging should be true")
	}
}

// applyLibrary must publish both lists' titles as options, and drop a
// duplicate title rather than offer it twice - the same rule groupOptions
// applies to a room name two players happen to share.
func TestApplyLibrarySetsOptionsAndDedups(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)

	d.applyLibrary(
		[]sonos.Item{
			{ID: "FV:2/0", Title: "Kitchen Radio", URI: "x-sonosapi-stream:s1"},
			{ID: "FV:2/1", Title: "Kitchen Radio", URI: "x-sonosapi-stream:s2"},
			{ID: "FV:2/2", Title: "Rock & Roll", URI: "x-sonosapi-stream:s3"},
		},
		[]sonos.Item{
			{ID: "SQ:1", Title: "Dinner Party", URI: "file:///x#1"},
		},
	)

	gotFavourites := d.favouritesPlay.Pb().GetEnum().GetOptions()
	wantFavourites := []string{"Kitchen Radio", "Rock & Roll"}
	if !slices.Equal(gotFavourites, wantFavourites) {
		t.Errorf("favourites options = %v, want %v (duplicate title dropped)", gotFavourites, wantFavourites)
	}

	gotPlaylists := d.playlistsPlay.Pb().GetEnum().GetOptions()
	wantPlaylists := []string{"Dinner Party"}
	if !slices.Equal(gotPlaylists, wantPlaylists) {
		t.Errorf("playlists options = %v, want %v", gotPlaylists, wantPlaylists)
	}

	// The first of a duplicate title is kept, not the last - the same as
	// itemsByTitle's own rule.
	favourite, ok := d.favouritesByTitle["Kitchen Radio"]
	if !ok || favourite.ID != "FV:2/0" {
		t.Errorf("favouritesByTitle[Kitchen Radio] = %+v, ok=%v, want the first match FV:2/0", favourite, ok)
	}
}
