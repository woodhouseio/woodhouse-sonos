package sonos

import (
	"context"
	"strings"
)

// State is everything a player will say about itself without being told to do
// anything: what it is playing, where it has got to, and how loud.
type State struct {
	Transport Transport `json:"transport"`
	Position  Position  `json:"position"`
	Media     Media     `json:"media"`
	Volume    int       `json:"volume"`
	Muted     bool      `json:"muted"`
}

// State reads the player's whole playback state.
//
// The five reads are made in turn rather than at once: a player answers one
// request at a time, and firing them together only trades a little latency for
// a worse chance of a timeout on wifi.
func (c *Client) State(ctx context.Context) (*State, error) {
	transport, err := c.TransportInfo(ctx)
	if err != nil {
		return nil, err
	}
	position, err := c.PositionInfo(ctx)
	if err != nil {
		return nil, err
	}
	media, err := c.MediaInfo(ctx)
	if err != nil {
		return nil, err
	}
	volume, err := c.Volume(ctx)
	if err != nil {
		return nil, err
	}
	muted, err := c.Muted(ctx)
	if err != nil {
		return nil, err
	}
	return &State{
		Transport: *transport,
		Position:  *position,
		Media:     *media,
		Volume:    volume,
		Muted:     muted,
	}, nil
}

// NowPlaying is a one-line description of what is playing, or "" when the
// player has nothing to say.
//
// Which field holds the answer depends on the source: a track carries a title
// and an artist, a station carries its name in the media metadata and the
// current track in StreamContent, and a line-in carries nothing at all.
func (s *State) NowPlaying() string {
	track := s.Position.Metadata
	if track != nil {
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
	if media := s.Media.Metadata; media != nil && media.Title != "" {
		return media.Title
	}
	return ""
}

// Audible reports whether sound is actually coming out of this player. A muted
// player still reports PLAYING, so the transport state alone does not answer
// the question a bridge is really asked.
func (s *State) Audible() bool {
	return s.Transport.State == Playing && !s.Muted && s.Volume > 0
}
