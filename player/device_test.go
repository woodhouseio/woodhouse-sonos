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
	"github.com/jimjibone/wh/v2/bridges/services"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/woodhouseio/woodhouse-sonos/household"
	"github.com/woodhouseio/woodhouse-sonos/sonos"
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
	const want = "sonos000000000abc01400"
	if got := DeviceID("RINCON_000000000ABC01400"); got != want {
		t.Errorf("DeviceID = %q, want %q", got, want)
	}
	// It must match what the bridge produced before bridges.DeviceID was
	// used, or every device would be orphaned on upgrade.
	for _, rincon := range []string{"RINCON_000000000000001400", "RINCON_0000000000ABCDEF01400"} {
		old := "sonos" + strings.ToLower(strings.TrimPrefix(rincon, "RINCON_"))
		if got := DeviceID(rincon); got != old {
			t.Errorf("DeviceID(%q) = %q, v1 gave %q", rincon, got, old)
		}
	}
	if got := DeviceID(""); got != "" {
		t.Errorf("DeviceID(\"\") = %q, want empty", got)
	}
	// The RINCON prefix is always uppercase on the wire, but the hex digits
	// after it are not guaranteed to be - lowercasing them must not change
	// the answer, or a restart would orphan the device's zone and favourites.
	if got := DeviceID("RINCON_000000000abc01400"); got != want {
		t.Errorf("DeviceID hex case: got %q, want %q", got, want)
	}
}

// A RINCON without the usual prefix still needs a stable key: the prefix is
// only ever stripped, never assumed.
func TestDeviceIDWithoutPrefix(t *testing.T) {
	got := DeviceID("000000000ABC01400")
	if got != "sonos000000000abc01400" {
		t.Errorf("DeviceID = %q", got)
	}
}

var exampleKnownDevice = Known{
	ID:              "RINCON_000000000000001400",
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
	if got := d.dev.Info.WebURL.Get(); got != "http://192.0.2.10:1400/" {
		t.Errorf("web url = %q", got)
	}
	if d.battery != nil {
		t.Error("no battery service should exist when the known record has none")
	}
	if d.dev.Root().Service("battery") != nil {
		t.Error("no battery service should be on the root endpoint")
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
		Media:  sonos.Media{URI: "x-rincon-queue:RINCON_000000000000001400#0"},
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
	if got := d.playback.State.Get(); got != statePlaying {
		t.Errorf("state = %q, want %q", got, statePlaying)
	}
	if got := d.playback.NowPlaying.Get(); got != "Test Artist - Test Track" {
		t.Errorf("now_playing = %q", got)
	}
	if got := d.playback.Title.Get(); got != "Test Track" {
		t.Errorf("title = %q", got)
	}
	if got := d.playback.Artist.Get(); got != "Test Artist" {
		t.Errorf("artist = %q", got)
	}
	if got := d.playback.Album.Get(); got != "Test Album" {
		t.Errorf("album = %q", got)
	}
	if got := d.playback.Elapsed.Get(); got != 30*time.Second {
		t.Errorf("elapsed = %v", got)
	}
	if got := d.playback.Duration.Get(); got != 3*time.Minute {
		t.Errorf("duration = %v", got)
	}
	if got := d.volume.Level.Get(); got != 42 {
		t.Errorf("volume level = %d", got)
	}
	if !d.volume.Muted.Get() {
		t.Error("muted should be true")
	}
	if got := d.sourceValue.Get(); got != string(sonos.SourceQueue) {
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
	if got := d.playback.Elapsed.Get(); got != 0 {
		t.Errorf("elapsed = %v, want 0 when Position.Timed is false", got)
	}
	if got := d.playback.Duration.Get(); got != 0 {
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
	if d.playback.Elapsed.Get() != time.Minute || d.playback.Duration.Get() != time.Hour {
		t.Fatalf("setup: elapsed/duration not applied")
	}

	d.Apply(household.Player{ID: exampleKnownDevice.ID, Position: sonos.Position{Timed: false}})
	if got := d.playback.Elapsed.Get(); got != 0 {
		t.Errorf("elapsed = %v, want cleared to zero once Timed goes false", got)
	}
	if got := d.playback.Duration.Get(); got != 0 {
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
	if d.playback.Title.Get() != "Old Title" || d.playback.Artist.Get() != "Old Artist" || d.playback.Album.Get() != "Old Album" {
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
	if got := d.playback.Title.Get(); got != "" {
		t.Errorf("title = %q, want cleared", got)
	}
	if got := d.playback.Artist.Get(); got != "" {
		t.Errorf("artist = %q, want cleared", got)
	}
	if got := d.playback.Album.Get(); got != "" {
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
	if got := d.playback.Title.Get(); got != "New Title" {
		t.Errorf("title = %q, want %q", got, "New Title")
	}
	if got := d.playback.Artist.Get(); got != "" {
		t.Errorf("artist = %q, want cleared - the new track carries none", got)
	}
	if got := d.playback.Album.Get(); got != "" {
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
	if !d.battery.Charging.Get() {
		t.Error("charging should be true")
	}
}

// sourceNames is the names in the device's media_sources list, in order.
func sourceNames(d *Device) []string {
	var names []string
	for _, s := range d.sources.SourcesItems() {
		names = append(names, s.Name)
	}
	return names
}

// applyLibrary must publish favourites then playlists as one list keyed by
// the ContentDirectory object ID. Two favourites sharing a title are both
// kept now, since the id tells them apart; only a repeated id is dropped.
func TestApplyLibraryPublishesSources(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)

	d.applyLibrary(
		[]sonos.Item{
			{ID: "FV:2/0", Title: "Kitchen Radio", URI: "x-sonosapi-stream:s1"},
			{ID: "FV:2/1", Title: "Kitchen Radio", URI: "x-sonosapi-stream:s2"},
			{ID: "FV:2/1", Title: "Repeated Id", URI: "x-sonosapi-stream:s2"},
			{ID: "FV:2/2", Title: "Rock & Roll", URI: "x-sonosapi-stream:s3"},
		},
		[]sonos.Item{
			{ID: "SQ:1", Title: "Dinner Party", URI: "file:///x#1"},
		},
	)

	var ids []string
	for _, s := range d.sources.SourcesItems() {
		ids = append(ids, s.ID)
	}
	if want := []string{"FV:2/0", "FV:2/1", "FV:2/2", "SQ:1"}; !slices.Equal(ids, want) {
		t.Errorf("source ids = %v, want %v", ids, want)
	}
	want := []string{"Kitchen Radio", "Kitchen Radio", "Rock & Roll", "Dinner Party"}
	if got := sourceNames(d); !slices.Equal(got, want) {
		t.Errorf("source names = %v, want %v", got, want)
	}
}

// The device is one endpoint "1" of player services plus the root's
// device-wide ones, with the schema's service types and features.
func TestDeviceShape(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)

	eps := d.dev.Endpoints()
	var ids []string
	for _, ep := range eps {
		ids = append(ids, ep.ID())
	}
	if !slices.Equal(ids, []string{"0", "1"}) {
		t.Fatalf("endpoints = %v, want [0 1]", ids)
	}

	type svc struct {
		id  string
		typ clientsapi.Service_ServiceType
	}
	wantSvcs := map[string][]svc{
		"0": {{"info", clientsapi.Service_INFO}, {"online", clientsapi.Service_ONLINE}},
		"1": {
			{"media_playback", clientsapi.Service_MEDIA_PLAYBACK},
			{"volume", clientsapi.Service_VOLUME},
			{"media_sources", clientsapi.Service_MEDIA_SOURCES},
			{"source", clientsapi.Service_GENERIC},
			{"group", clientsapi.Service_MODE},
		},
	}
	for _, ep := range eps {
		for _, want := range wantSvcs[ep.ID()] {
			s := ep.Service(want.id)
			if s == nil {
				t.Errorf("endpoint %s: no service %q", ep.ID(), want.id)
				continue
			}
			if s.Typ() != want.typ {
				t.Errorf("endpoint %s service %q: type %v, want %v", ep.ID(), want.id, s.Typ(), want.typ)
			}
		}
	}

	if !d.volume.HasFeature(services.VolumeFeatureGroup) {
		t.Error("volume should carry the group feature")
	}
	if d.volume.GroupLevel == nil || d.volume.GroupMuted == nil {
		t.Error("group_level and group_muted should exist")
	}

	// Commands the schema defines must all be declared.
	for _, tc := range []struct {
		srv      services.Service
		commands []string
	}{
		{d.playback, []string{"play", "pause", "stop", "next", "previous"}},
		{d.volume, []string{"step"}},
		{d.sources, []string{"play"}},
	} {
		g := tc.srv.(interface {
			CommandSpec(string) *clientsapi.CommandSpec
		})
		for _, c := range tc.commands {
			if g.CommandSpec(c) == nil {
				t.Errorf("service %s: command %q missing", tc.srv.ID(), c)
			}
		}
	}

	// Perms: level, muted, group_* and name are writable, the rest is not.
	if got := d.volume.Level.Perms(); got != clientsapi.Permissions_PERM_READWRITE {
		t.Errorf("level perms = %v", got)
	}
	if got := d.volume.GroupLevel.Perms(); got != clientsapi.Permissions_PERM_READWRITE {
		t.Errorf("group_level perms = %v", got)
	}
	if got := d.playback.State.Perms(); got != clientsapi.Permissions_PERM_READONLY {
		t.Errorf("state perms = %v, want read-only", got)
	}
	if got := d.sourceValue.Perms(); got != clientsapi.Permissions_PERM_READONLY {
		t.Errorf("source perms = %v, want read-only", got)
	}
	if got := d.dev.Info.Name.Perms(); got != clientsapi.Permissions_PERM_READWRITE {
		t.Errorf("name perms = %v, want rename enabled", got)
	}
	if got := d.playback.State.Options(); !slices.Equal(got, []string{statePlaying, statePaused, stateStopped, stateTransitioning}) {
		t.Errorf("state options = %v", got)
	}
}

func TestDeviceShapeBatteryOnRoot(t *testing.T) {
	k := exampleKnownDevice
	k.HasBattery = true
	d := newTestDevice(t, k)

	s := d.dev.Root().Service("battery")
	if s == nil || s.Typ() != clientsapi.Service_BATTERY {
		t.Fatalf("root battery service = %v", s)
	}
	if d.dev.Endpoint(playerEndpointID).Service("battery") != nil {
		t.Error("battery should not be on the player endpoint")
	}
	if d.battery.Charging == nil {
		t.Error("battery should carry charging")
	}
}

// Old v1 ids must be gone, not merely shadowed.
func TestDeviceHasNoV1Services(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	for _, ep := range d.dev.Endpoints() {
		for _, id := range []string{"playback", "favourites", "playlists"} {
			if ep.Service(id) != nil {
				t.Errorf("endpoint %s still has v1 service %q", ep.ID(), id)
			}
		}
	}
}

// The art attribute is served through the image request path, from the URL
// of whatever is playing now.
func TestArtServedOnImageRequest(t *testing.T) {
	art := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("fake-image-bytes"))
	}))
	t.Cleanup(art.Close)

	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{
		ID:    exampleKnownDevice.ID,
		Track: &sonos.TrackMetadata{Title: "Test Track", AlbumArtURI: art.URL + "/getaa"},
	})

	req := &clientsapi.ImageRequest{EndpointId: playerEndpointID, ServiceId: "media_playback", AttributeId: "art"}
	got, err := d.dev.HandleImage(req, nil)
	if err != nil {
		t.Fatalf("HandleImage: %v", err)
	}
	if string(got) != "fake-image-bytes" {
		t.Errorf("image = %q", got)
	}

	// No track: nothing to serve.
	d.Apply(household.Player{ID: exampleKnownDevice.ID})
	if _, err := d.dev.HandleImage(req, nil); err == nil {
		t.Error("want an error once there is no art URL")
	}
}

// A player in a group of one mirrors its own level and mute as the group's.
func TestGroupVolumeMirrorsOwnWhenStandalone(t *testing.T) {
	d := newTestDevice(t, exampleKnownDevice)
	d.Apply(household.Player{ID: exampleKnownDevice.ID, Volume: 35, Muted: true})

	if got := d.volume.GroupLevel.Get(); got != 35 {
		t.Errorf("group_level = %d, want own level 35", got)
	}
	if !d.volume.GroupMuted.Get() {
		t.Error("group_muted should mirror own mute")
	}

	d.applyGrouping(context.Background(), []string{standalone}, standalone, false)
	d.Apply(household.Player{ID: exampleKnownDevice.ID, Volume: 36})
	if got := d.volume.GroupLevel.Get(); got != 36 {
		t.Errorf("group_level = %d, want it to follow own level 36", got)
	}
}

// A member of a group reads the group's volume from its coordinator, not
// from itself, and own level stays its own.
func TestGroupVolumeReadFromCoordinatorWhenGrouped(t *testing.T) {
	coordinator := newGroupVolumeStub(t, 60, true)
	d := NewDevice(exampleKnownDevice, func(string) (*sonos.Client, string, error) {
		return sonos.New(coordinator.address()), testCoordinatorRINCON, nil
	}, noRoom, nil)
	d.log = testLog()
	t.Cleanup(d.Bridged().Close)

	d.Apply(household.Player{ID: exampleKnownDevice.ID, Volume: 20})
	d.applyGrouping(context.Background(), []string{standalone, "Study"}, "Study", true)

	if got := d.volume.GroupLevel.Get(); got != 60 {
		t.Errorf("group_level = %d, want the coordinator's 60", got)
	}
	if !d.volume.GroupMuted.Get() {
		t.Error("group_muted should be the coordinator's true")
	}
	if got := d.volume.Level.Get(); got != 20 {
		t.Errorf("level = %d, want own 20", got)
	}
	if got := d.group.Value.Get(); got != "Study" {
		t.Errorf("group = %q", got)
	}

	// Own level changes no longer touch the group attributes.
	d.Apply(household.Player{ID: exampleKnownDevice.ID, Volume: 25})
	if got := d.volume.GroupLevel.Get(); got != 60 {
		t.Errorf("group_level = %d after own change, want 60", got)
	}

	// Leaving the group goes back to mirroring.
	d.applyGrouping(context.Background(), []string{standalone}, standalone, false)
	if got := d.volume.GroupLevel.Get(); got != 25 {
		t.Errorf("group_level = %d after ungroup, want own 25", got)
	}
}

// newGroupVolumeStub answers GetGroupVolume and GetGroupMute like a
// coordinator would.
func newGroupVolumeStub(t *testing.T, level int, muted bool) *stubSOAP {
	t.Helper()
	s := &stubSOAP{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
		body := ""
		switch action {
		case "GetGroupVolume":
			body = fmt.Sprintf("<CurrentVolume>%d</CurrentVolume>", level)
		case "GetGroupMute":
			m := 0
			if muted {
				m = 1
			}
			body = fmt.Sprintf("<CurrentMute>%d</CurrentMute>", m)
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<s:Body><u:%sResponse xmlns:u="urn:schemas-upnp-org:service:GroupRenderingControl:1">%s</u:%sResponse></s:Body></s:Envelope>`,
			action, body, action)
	}))
	t.Cleanup(s.srv.Close)
	return s
}
