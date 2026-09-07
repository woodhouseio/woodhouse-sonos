package sonos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// trackDIDL is the metadata a queued track carries, with the player's own
// relative art path.
const trackDIDL = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns:r="urn:schemas-rinconnetworks-com:metadata-1-0/" xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item id="-1" parentID="-1"><res protocolInfo="sonos.com-http:*:application/x-mpegURL:*">x-sonos-http:track.mp4</res><upnp:albumArtURI>/getaa?u=x-sonos-http%3atrack.mp4&amp;v=63</upnp:albumArtURI><dc:title>Blue Monday</dc:title><upnp:class>object.item.audioItem.musicTrack</upnp:class><dc:creator>New Order</dc:creator><upnp:album>Power, Corruption &amp; Lies</upnp:album></item></DIDL-Lite>`

// stationDIDL is what a station carries: a name, and the current track in
// streamContent rather than in any field of its own.
const stationDIDL = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns:r="urn:schemas-rinconnetworks-com:metadata-1-0/" xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item id="-1" parentID="-1"><dc:title>Example FM</dc:title><upnp:class>object.item.audioItem.audioBroadcast</upnp:class><r:streamContent>Talking Heads - Once in a Lifetime</r:streamContent></item></DIDL-Lite>`

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in    string
		want  time.Duration
		timed bool
	}{
		{"0:21:02", 21*time.Minute + 2*time.Second, true},
		{"1:02:03", time.Hour + 2*time.Minute + 3*time.Second, true},
		// An endless stream reports zero rather than nothing, and that is a
		// real answer.
		{"0:00:00", 0, true},
		// A line-in has no position at all, which must not read as zero.
		{"NOT_IMPLEMENTED", 0, false},
		{"", 0, false},
		{"nonsense", 0, false},
	}
	for _, c := range cases {
		got, timed := parseDuration(c.in)
		if got != c.want || timed != c.timed {
			t.Errorf("parseDuration(%q) = %v, %v; want %v, %v", c.in, got, timed, c.want, c.timed)
		}
	}
}

func TestParseMetadataTrack(t *testing.T) {
	client := New("192.0.2.10")
	metadata := client.parseMetadata(trackDIDL)
	if metadata == nil {
		t.Fatal("parseMetadata: nil")
	}
	if metadata.Title != "Blue Monday" || metadata.Artist != "New Order" {
		t.Errorf("track = %q by %q", metadata.Title, metadata.Artist)
	}
	if metadata.Album != "Power, Corruption & Lies" {
		t.Errorf("Album = %q", metadata.Album)
	}
	// The player's own art path is relative, and useless to anything that is
	// not the player until it is resolved.
	if !strings.HasPrefix(metadata.AlbumArtURI, "http://192.0.2.10:1400/getaa?") {
		t.Errorf("AlbumArtURI = %q", metadata.AlbumArtURI)
	}
}

func TestParseMetadataStation(t *testing.T) {
	metadata := New("192.0.2.10").parseMetadata(stationDIDL)
	if metadata == nil {
		t.Fatal("parseMetadata: nil")
	}
	if metadata.Title != "Example FM" {
		t.Errorf("Title = %q", metadata.Title)
	}
	if metadata.StreamContent != "Talking Heads - Once in a Lifetime" {
		t.Errorf("StreamContent = %q", metadata.StreamContent)
	}
}

func TestParseMetadataEmpty(t *testing.T) {
	client := New("192.0.2.10")
	if metadata := client.parseMetadata("NOT_IMPLEMENTED"); metadata != nil {
		t.Errorf("metadata = %+v, want nil", metadata)
	}
	if metadata := client.parseMetadata(""); metadata != nil {
		t.Errorf("metadata = %+v, want nil", metadata)
	}
}

// Streaming art is already absolute and must be left alone.
func TestResolveArtLeavesAbsoluteAlone(t *testing.T) {
	const art = "https://art.example/station.png?w=200"
	if got := New("192.0.2.10").resolveArt(art); got != art {
		t.Errorf("resolveArt = %q", got)
	}
}

func TestMediaSource(t *testing.T) {
	cases := []struct {
		uri  string
		want Source
	}{
		{"x-rincon-queue:RINCON_000ABBCCDDEE01400#0", SourceQueue},
		{"x-sonosapi-radio:sonos%3a153171?sid=303", SourceRadio},
		{"x-sonosapi-stream:s12345?sid=254", SourceRadio},
		// A player following another reports the coordinator, and its own
		// transport says nothing useful.
		{"x-rincon:RINCON_000ABBCCDDEE01400", SourceGrouped},
		// Spotify Connect arrives as a virtual line-in, metadata and all.
		{"x-sonos-vli:RINCON_000ABBCCDDEE01400:2,spotify", SourceLineIn},
		{"x-rincon-stream:RINCON_000ABBCCDDEE01400", SourceLineIn},
		{"x-sonos-htastream:RINCON_000ABBCCDDEE01400:spdif", SourceTV},
		{"", SourceEmpty},
		{"something-new:1", SourceUnknown},
	}
	for _, c := range cases {
		if got := (Media{URI: c.uri}).Source(); got != c.want {
			t.Errorf("Source(%q) = %q, want %q", c.uri, got, c.want)
		}
	}
}

// stateServer answers the five reads State makes, with whatever bodies the
// test hands it.
func stateServer(t *testing.T, bodies map[string]string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("SOAPACTION")
		_, action, _ = strings.Cut(strings.Trim(action, `"`), "#")
		body, ok := bodies[action]
		if !ok {
			t.Errorf("unexpected action %q", action)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
			`<s:Body><u:` + action + `Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">` +
			body + `</u:` + action + `Response></s:Body></s:Envelope>`))
	}))
	t.Cleanup(server.Close)
	return New(strings.TrimPrefix(server.URL, "http://"))
}

func escapeDIDL(didl string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(didl)
}

func TestStatePlayingATrack(t *testing.T) {
	client := stateServer(t, map[string]string{
		"GetTransportInfo": "<CurrentTransportState>PLAYING</CurrentTransportState>" +
			"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>",
		"GetPositionInfo": "<Track>3</Track><TrackDuration>0:07:29</TrackDuration>" +
			"<TrackMetaData>" + escapeDIDL(trackDIDL) + "</TrackMetaData>" +
			"<TrackURI>x-sonos-http:track.mp4</TrackURI><RelTime>0:01:15</RelTime>" +
			"<AbsTime>NOT_IMPLEMENTED</AbsTime>",
		"GetMediaInfo": "<NrTracks>12</NrTracks><MediaDuration>NOT_IMPLEMENTED</MediaDuration>" +
			"<CurrentURI>x-rincon-queue:RINCON_000ABBCCDDEE01400#0</CurrentURI>" +
			"<CurrentURIMetaData></CurrentURIMetaData><PlayMedium>NETWORK</PlayMedium>",
		"GetVolume": "<CurrentVolume>36</CurrentVolume>",
		"GetMute":   "<CurrentMute>0</CurrentMute>",
	})

	state, err := client.State(context.Background())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.Transport.State != Playing {
		t.Errorf("transport = %q", state.Transport.State)
	}
	if state.Position.Track != 3 || state.Position.Elapsed != 75*time.Second {
		t.Errorf("position = %+v", state.Position)
	}
	if !state.Position.Timed {
		t.Error("a queued track has a position")
	}
	if state.Position.Duration != 7*time.Minute+29*time.Second {
		t.Errorf("duration = %v", state.Position.Duration)
	}
	if state.Volume != 36 || state.Muted {
		t.Errorf("volume = %d, muted = %v", state.Volume, state.Muted)
	}
	if state.Media.Source() != SourceQueue || state.Media.Tracks != 12 {
		t.Errorf("media = %+v", state.Media)
	}
	if got := state.NowPlaying(); got != "New Order - Blue Monday" {
		t.Errorf("NowPlaying() = %q", got)
	}
	if !state.Audible() {
		t.Error("a playing, unmuted player at volume 36 is audible")
	}
}

// A station names itself in the media metadata and its current track in
// streamContent, so both have to be read to say what is playing.
func TestStatePlayingAStation(t *testing.T) {
	client := stateServer(t, map[string]string{
		"GetTransportInfo": "<CurrentTransportState>PLAYING</CurrentTransportState>" +
			"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>",
		"GetPositionInfo": "<Track>1</Track><TrackDuration>0:00:00</TrackDuration>" +
			"<TrackMetaData>" + escapeDIDL(stationDIDL) + "</TrackMetaData>" +
			"<TrackURI>x-sonosapi-stream:s12345?sid=254</TrackURI><RelTime>0:12:00</RelTime>" +
			"<AbsTime>NOT_IMPLEMENTED</AbsTime>",
		"GetMediaInfo": "<NrTracks>1</NrTracks><CurrentURI>x-sonosapi-stream:s12345?sid=254</CurrentURI>" +
			"<CurrentURIMetaData>" + escapeDIDL(stationDIDL) + "</CurrentURIMetaData>" +
			"<PlayMedium>NETWORK</PlayMedium>",
		"GetVolume": "<CurrentVolume>20</CurrentVolume>",
		"GetMute":   "<CurrentMute>0</CurrentMute>",
	})

	state, err := client.State(context.Background())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	// An endless stream has no length, and that is not a missing position.
	if state.Position.Duration != 0 || !state.Position.Timed {
		t.Errorf("position = %+v", state.Position)
	}
	if state.Media.Source() != SourceRadio {
		t.Errorf("source = %q", state.Media.Source())
	}
	if got := state.NowPlaying(); got != "Talking Heads - Once in a Lifetime" {
		t.Errorf("NowPlaying() = %q", got)
	}
}

// Spotify Connect reports no metadata and no position at all, which must not
// read as a track of length zero at position zero.
func TestStateLineInHasNothingToSay(t *testing.T) {
	client := stateServer(t, map[string]string{
		"GetTransportInfo": "<CurrentTransportState>PLAYING</CurrentTransportState>" +
			"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>",
		"GetPositionInfo": "<Track>1</Track><TrackDuration>NOT_IMPLEMENTED</TrackDuration>" +
			"<TrackMetaData>NOT_IMPLEMENTED</TrackMetaData>" +
			"<TrackURI>x-sonos-vli:RINCON_000ABBCCDDEE01400:2,spotify</TrackURI>" +
			"<RelTime>NOT_IMPLEMENTED</RelTime><AbsTime>NOT_IMPLEMENTED</AbsTime>",
		"GetMediaInfo": "<NrTracks>1</NrTracks>" +
			"<CurrentURI>x-sonos-vli:RINCON_000ABBCCDDEE01400:2,spotify</CurrentURI>" +
			"<CurrentURIMetaData></CurrentURIMetaData><PlayMedium>NETWORK</PlayMedium>",
		"GetVolume": "<CurrentVolume>12</CurrentVolume>",
		"GetMute":   "<CurrentMute>1</CurrentMute>",
	})

	state, err := client.State(context.Background())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.Position.Timed {
		t.Error("a virtual line-in reports no position")
	}
	if state.Position.Metadata != nil {
		t.Errorf("metadata = %+v, want nil", state.Position.Metadata)
	}
	if got := state.NowPlaying(); got != "" {
		t.Errorf("NowPlaying() = %q, want empty", got)
	}
	if state.Media.Source() != SourceLineIn {
		t.Errorf("source = %q", state.Media.Source())
	}
	// Muted, so nothing is coming out, whatever the transport says.
	if state.Audible() {
		t.Error("a muted player is not audible")
	}
}
