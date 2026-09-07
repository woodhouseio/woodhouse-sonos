package sonos

import (
	"context"
	"encoding/xml"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// notImplemented is what a player puts in a field that does not apply to
// whatever it is playing. A line-in or a Spotify Connect session reports it for
// the whole of the position and the metadata.
const notImplemented = "NOT_IMPLEMENTED"

// TransportState is what the player is doing with its transport.
type TransportState string

const (
	Playing       TransportState = "PLAYING"
	Paused        TransportState = "PAUSED_PLAYBACK"
	Stopped       TransportState = "STOPPED"
	Transitioning TransportState = "TRANSITIONING"
)

// Transport is the player's playback state.
type Transport struct {
	State TransportState `json:"state"`
	// Status is "OK" unless something went wrong with the stream, e.g.
	// "ERROR_OCCURRED".
	Status string `json:"status,omitempty"`
	// Speed is the playback rate, "1" in normal use.
	Speed string `json:"speed,omitempty"`
}

// TrackMetadata is what the player knows about what it is playing. Every field
// is optional: how much arrives depends entirely on the source.
type TrackMetadata struct {
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
	// AlbumArtURI is absolute. Players hand out relative art paths of their
	// own ("/getaa?..."), which are resolved against the player's address so
	// the URL works anywhere.
	AlbumArtURI string `json:"albumArtUri,omitempty"`
	// Class is the DIDL class, e.g. "object.item.audioItem.musicTrack" for
	// a track or "object.item.audioItem.audioBroadcast" for a stream.
	Class string `json:"class,omitempty"`
	// StreamContent is what radio stations put the current track in, usually
	// as "Artist - Title". It is the only track information a stream gives.
	StreamContent string `json:"streamContent,omitempty"`
}

// Position is where the player has got to in the current track.
type Position struct {
	// Track is the position in the queue, from 1.
	Track int `json:"track"`
	// Duration is the track length. Zero for a stream that has none: an
	// endless one reports 0:00:00.
	Duration time.Duration `json:"duration"`
	// Elapsed is how far into the track the player is. Meaningful only when
	// Timed is true.
	Elapsed time.Duration `json:"elapsed"`
	// Timed says whether the player reports a position at all. A queue does;
	// a line-in, and Spotify playing through Spotify Connect, do not.
	Timed bool `json:"timed"`
	// URI is what is playing, e.g. "x-sonos-http:...".
	URI      string         `json:"uri,omitempty"`
	Metadata *TrackMetadata `json:"metadata,omitempty"`
}

// Source is where a player's audio is coming from. It is worked out from the
// URI scheme, which is the only thing that says so.
type Source string

const (
	SourceQueue   Source = "queue"
	SourceRadio   Source = "radio"
	SourceLineIn  Source = "line-in"
	SourceTV      Source = "tv"
	SourceGrouped Source = "grouped"
	SourceAirPlay Source = "airplay"
	SourceEmpty   Source = "none"
	SourceUnknown Source = "unknown"
)

// Media is what the player has been handed to play, as opposed to the
// individual track it has reached.
type Media struct {
	// Tracks is the number of tracks in the queue, or in whatever else is
	// loaded.
	Tracks int `json:"tracks"`
	// URI is the source, e.g. "x-rincon-queue:RINCON_...#0" for the queue or
	// "x-sonosapi-radio:..." for a station.
	URI      string         `json:"uri,omitempty"`
	Metadata *TrackMetadata `json:"metadata,omitempty"`
	// PlayMedium is "NETWORK" for anything streamed, "NONE" when idle.
	PlayMedium string `json:"playMedium,omitempty"`
}

// Source classifies what the player is playing.
//
// It matters for more than display: a player showing "x-rincon:" is following
// another player, so its own transport says nothing, and the coordinator has
// to be asked instead.
func (m Media) Source() Source {
	scheme, _, found := strings.Cut(m.URI, ":")
	if !found {
		if m.URI == "" {
			return SourceEmpty
		}
		return SourceUnknown
	}
	switch scheme {
	case "x-rincon-queue":
		return SourceQueue
	case "x-rincon":
		return SourceGrouped
	case "x-sonosapi-radio", "x-sonosapi-stream", "x-sonosapi-hls", "x-rincon-mp3radio", "aac", "hls-radio":
		return SourceRadio
	case "x-rincon-stream", "x-sonos-vli":
		// Both the analogue input and a Spotify Connect session arrive as
		// a virtual line-in, and neither reports any metadata.
		return SourceLineIn
	case "x-sonos-htastream":
		return SourceTV
	case "x-sonos-vli-airplay", "x-rincon-airplay":
		return SourceAirPlay
	default:
		return SourceUnknown
	}
}

// TransportInfo asks what the player is doing.
func (c *Client) TransportInfo(ctx context.Context) (*Transport, error) {
	var resp struct {
		State  string `xml:"CurrentTransportState"`
		Status string `xml:"CurrentTransportStatus"`
		Speed  string `xml:"CurrentSpeed"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, AVTransport, "GetTransportInfo", args, &resp); err != nil {
		return nil, err
	}
	return &Transport{
		State:  TransportState(resp.State),
		Status: resp.Status,
		Speed:  resp.Speed,
	}, nil
}

// PositionInfo asks what is playing and how far in the player has got.
func (c *Client) PositionInfo(ctx context.Context) (*Position, error) {
	var resp struct {
		Track    string `xml:"Track"`
		Duration string `xml:"TrackDuration"`
		Metadata string `xml:"TrackMetaData"`
		URI      string `xml:"TrackURI"`
		RelTime  string `xml:"RelTime"`
		AbsTime  string `xml:"AbsTime"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, AVTransport, "GetPositionInfo", args, &resp); err != nil {
		return nil, err
	}

	position := &Position{URI: resp.URI}
	position.Track, _ = strconv.Atoi(resp.Track)
	position.Duration, _ = parseDuration(resp.Duration)
	position.Elapsed, position.Timed = parseDuration(resp.RelTime)
	position.Metadata = c.parseMetadata(resp.Metadata)
	return position, nil
}

// MediaInfo asks what the player has loaded. For a station this is where the
// station's own name lives, rather than in the track metadata.
func (c *Client) MediaInfo(ctx context.Context) (*Media, error) {
	var resp struct {
		NrTracks   string `xml:"NrTracks"`
		URI        string `xml:"CurrentURI"`
		Metadata   string `xml:"CurrentURIMetaData"`
		PlayMedium string `xml:"PlayMedium"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, AVTransport, "GetMediaInfo", args, &resp); err != nil {
		return nil, err
	}

	media := &Media{URI: resp.URI, PlayMedium: resp.PlayMedium}
	media.Tracks, _ = strconv.Atoi(resp.NrTracks)
	media.Metadata = c.parseMetadata(resp.Metadata)
	return media, nil
}

// didl is the metadata document players wrap track information in.
type didl struct {
	Items []struct {
		Title         string `xml:"title"`
		Creator       string `xml:"creator"`
		Album         string `xml:"album"`
		AlbumArtURI   string `xml:"albumArtURI"`
		Class         string `xml:"class"`
		StreamContent string `xml:"streamContent"`
	} `xml:"item"`
}

// parseMetadata reads a DIDL-Lite document, returning nil when there is
// nothing in it worth having.
func (c *Client) parseMetadata(raw string) *TrackMetadata {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == notImplemented {
		return nil
	}
	var doc didl
	if err := xml.Unmarshal([]byte(raw), &doc); err != nil || len(doc.Items) == 0 {
		return nil
	}
	item := doc.Items[0]
	metadata := &TrackMetadata{
		Title:         strings.TrimSpace(item.Title),
		Artist:        strings.TrimSpace(item.Creator),
		Album:         strings.TrimSpace(item.Album),
		Class:         strings.TrimSpace(item.Class),
		StreamContent: strings.TrimSpace(item.StreamContent),
		AlbumArtURI:   c.resolveArt(strings.TrimSpace(item.AlbumArtURI)),
	}
	if *metadata == (TrackMetadata{}) {
		return nil
	}
	return metadata
}

// resolveArt turns a player's own relative art path into a URL that works from
// anywhere. Art from a streaming service is already absolute and is left be.
func (c *Client) resolveArt(art string) string {
	if art == "" || strings.Contains(art, "://") {
		return art
	}
	base, err := url.Parse(c.BaseURL())
	if err != nil {
		return art
	}
	ref, err := url.Parse(art)
	if err != nil {
		return art
	}
	return base.ResolveReference(ref).String()
}

// parseDuration reads a "H:MM:SS" time. The bool reports whether there was a
// time there at all: players answer NOT_IMPLEMENTED for sources that have no
// position, which is not the same as being at the start.
func parseDuration(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" || value == notImplemented {
		return 0, false
	}
	fields := strings.Split(value, ":")
	if len(fields) != 3 {
		return 0, false
	}
	hours, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, false
	}
	minutes, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	seconds, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, false
	}
	return time.Duration(hours)*time.Hour +
		time.Duration(minutes)*time.Minute +
		time.Duration(seconds)*time.Second, true
}
