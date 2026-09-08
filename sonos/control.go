package sonos

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// Locate reads the topology from c and returns the member and group c itself
// is in.
//
// It is exported because that is the only way a caller gets hold of a
// player's own RINCON: a Client is nothing but an address, and grouping calls
// like Join and DelegateCoordination need the stable ID rather than the
// address that happens to route to it today.
func (c *Client) Locate(ctx context.Context) (Member, Group, error) {
	topology, err := c.Topology(ctx)
	if err != nil {
		return Member{}, Group{}, err
	}
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			if member.Address == c.Address {
				return member, group, nil
			}
		}
	}
	return Member{}, Group{}, fmt.Errorf("sonos: %s is not in the topology it just read", c.Address)
}

// Coordinator returns a Client for the player driving this one's group.
//
// Everything transport-related - Play, Pause, Seek, SetPlayMode and the rest
// of AVTransport - only works on the coordinator; a member accepts the call
// and does nothing useful with it. Any player answers for the whole
// household's topology, so this works from wherever c happens to point, and
// it reads that topology itself rather than trusting a caller to have passed
// one already.
//
// When c already coordinates its group, Coordinator returns c itself - the
// same pointer, not a copy - so a caller's custom *http.Client and its
// timeout survive the call. Otherwise the returned Client inherits c.HTTP for
// the same reason.
func (c *Client) Coordinator(ctx context.Context) (*Client, error) {
	member, group, err := c.Locate(ctx)
	if err != nil {
		return nil, err
	}
	if member.ID == group.Coordinator {
		return c, nil
	}
	coordinator := group.CoordinatorMember()
	if coordinator.Address == "" {
		return nil, fmt.Errorf("sonos: group %q has no reachable coordinator", group.Name())
	}
	return &Client{Address: coordinator.Address, HTTP: c.HTTP}, nil
}

// Play starts or resumes playback at normal speed.
func (c *Client) Play(ctx context.Context) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Speed", Value: "1"},
	}
	return c.Call(ctx, AVTransport, "Play", args, nil)
}

// Pause pauses playback. Not every source can be paused - a line-in cannot -
// and answers 701 when asked.
func (c *Client) Pause(ctx context.Context) error {
	return c.Call(ctx, AVTransport, "Pause", []Arg{{Name: "InstanceID", Value: "0"}}, nil)
}

// Stop stops playback.
func (c *Client) Stop(ctx context.Context) error {
	return c.Call(ctx, AVTransport, "Stop", []Arg{{Name: "InstanceID", Value: "0"}}, nil)
}

// Next skips to the next track in the queue.
//
// A stopped queue, a line-in or anything else with nowhere to skip to answers
// 701 rather than doing nothing quietly, which is what lets a caller tell
// "there is nothing to skip to" (errors.Is(err, ErrTransitionNotAvailable))
// apart from the player being unreachable.
func (c *Client) Next(ctx context.Context) error {
	return c.Call(ctx, AVTransport, "Next", []Arg{{Name: "InstanceID", Value: "0"}}, nil)
}

// Previous skips to the previous track in the queue, or restarts the current
// one, depending on position - the same behaviour as the app's back button.
// Answers 701 for the same reasons as Next.
func (c *Client) Previous(ctx context.Context) error {
	return c.Call(ctx, AVTransport, "Previous", []Arg{{Name: "InstanceID", Value: "0"}}, nil)
}

// SeekUnit is what Seek's target is measured in.
type SeekUnit string

const (
	// SeekRelTime seeks within the current track, target as "H:MM:SS".
	SeekRelTime SeekUnit = "REL_TIME"
	// SeekTrackNr seeks to a track number in the queue, 1-based.
	SeekTrackNr SeekUnit = "TRACK_NR"
	// SeekTimeDelta seeks forward or back from the current position, target
	// as a signed "H:MM:SS".
	SeekTimeDelta SeekUnit = "TIME_DELTA"
)

// Seek moves within the current track or queue. SeekTime and SeekTrack cover
// the two units most callers want and format target correctly for them.
func (c *Client) Seek(ctx context.Context, unit SeekUnit, target string) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Unit", Value: string(unit)},
		{Name: "Target", Value: target},
	}
	return c.Call(ctx, AVTransport, "Seek", args, nil)
}

// SeekTime seeks to a position in the current track. A source with no
// position of its own - a line-in, or a stream - answers 701 or 711 rather
// than moving anywhere.
func (c *Client) SeekTime(ctx context.Context, d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("sonos: seek time %s is negative", d)
	}
	return c.Seek(ctx, SeekRelTime, formatClock(d))
}

// SeekTrack seeks to a track in the queue. Tracks are numbered from 1, the
// same as Position.Track, so 0 is never a valid target.
func (c *Client) SeekTrack(ctx context.Context, n int) error {
	if n < 1 {
		return fmt.Errorf("sonos: track number %d is less than 1", n)
	}
	return c.Seek(ctx, SeekTrackNr, strconv.Itoa(n))
}

// formatClock renders d as "H:MM:SS", which is the shape REL_TIME and
// TIME_DELTA targets are sent in - always three fields, hours included even
// when they are zero.
func formatClock(d time.Duration) string {
	d = d.Round(time.Second)
	hours := int(d / time.Hour)
	minutes := int(d/time.Minute) % 60
	seconds := int(d/time.Second) % 60
	return fmt.Sprintf("%d:%02d:%02d", hours, minutes, seconds)
}

// PlayMode is the queue's shuffle and repeat state, combined into one string
// because that is how the player takes and reports it.
//
// The combination is not the obvious 2x3 grid it looks like: SHUFFLE on its
// own means shuffle *and* repeat all, not shuffle with repeat off - that is
// SHUFFLE_NOREPEAT instead. PlayModeFor and the Shuffle/Repeat methods exist
// so nothing has to remember that.
type PlayMode string

const (
	PlayModeNormal          PlayMode = "NORMAL"
	PlayModeRepeatAll       PlayMode = "REPEAT_ALL"
	PlayModeRepeatOne       PlayMode = "REPEAT_ONE"
	PlayModeShuffleNoRepeat PlayMode = "SHUFFLE_NOREPEAT"
	// PlayModeShuffle is shuffle with repeat all, not repeat off - the trap
	// in this enum.
	PlayModeShuffle          PlayMode = "SHUFFLE"
	PlayModeShuffleRepeatOne PlayMode = "SHUFFLE_REPEAT_ONE"
)

// RepeatMode is the repeat setting on its own, one of the two settings
// PlayMode conflates into a single string.
type RepeatMode string

const (
	RepeatOff RepeatMode = "off"
	RepeatAll RepeatMode = "all"
	RepeatOne RepeatMode = "one"
)

// PlayModeFor builds the play mode for a shuffle and repeat combination, so
// either setting can be changed without working out which of the six strings
// that leaves the queue in. The six values of PlayMode are exactly the 2x3
// combinations of shuffle on/off and RepeatOff/RepeatAll/RepeatOne, so every
// combination has a home.
func PlayModeFor(shuffle bool, repeat RepeatMode) PlayMode {
	if shuffle {
		switch repeat {
		case RepeatOne:
			return PlayModeShuffleRepeatOne
		case RepeatAll:
			return PlayModeShuffle
		default:
			return PlayModeShuffleNoRepeat
		}
	}
	switch repeat {
	case RepeatOne:
		return PlayModeRepeatOne
	case RepeatAll:
		return PlayModeRepeatAll
	default:
		return PlayModeNormal
	}
}

// Shuffle reports whether m has shuffle on. An unrecognised mode reads as
// off, the same state a player that has never had its play mode touched is
// in.
func (m PlayMode) Shuffle() bool {
	switch m {
	case PlayModeShuffleNoRepeat, PlayModeShuffle, PlayModeShuffleRepeatOne:
		return true
	default:
		return false
	}
}

// Repeat reports m's repeat setting. An unrecognised mode reads as RepeatOff.
func (m PlayMode) Repeat() RepeatMode {
	switch m {
	case PlayModeRepeatOne, PlayModeShuffleRepeatOne:
		return RepeatOne
	case PlayModeRepeatAll, PlayModeShuffle:
		return RepeatAll
	default:
		return RepeatOff
	}
}

// SetPlayMode sets the queue's shuffle and repeat state at once. SetShuffle
// and SetRepeat are usually the better fit for a caller changing one setting,
// since they read the current mode first rather than clobbering the other.
func (c *Client) SetPlayMode(ctx context.Context, mode PlayMode) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "NewPlayMode", Value: string(mode)},
	}
	return c.Call(ctx, AVTransport, "SetPlayMode", args, nil)
}

// TransportSettings is what GetTransportSettings reports: the queue's play
// mode, plus a recording quality field this package has no use for beyond
// passing it through.
type TransportSettings struct {
	PlayMode       PlayMode
	RecQualityMode string
}

// TransportSettings reads the queue's current play mode. Named to avoid
// colliding with the PlayMode type - a getter called PlayMode would shadow
// it - and useful on its own for a caller that wants to show shuffle and
// repeat state without changing either.
func (c *Client) TransportSettings(ctx context.Context) (*TransportSettings, error) {
	var resp struct {
		PlayMode       string `xml:"PlayMode"`
		RecQualityMode string `xml:"RecQualityMode"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, AVTransport, "GetTransportSettings", args, &resp); err != nil {
		return nil, err
	}
	return &TransportSettings{
		PlayMode:       PlayMode(resp.PlayMode),
		RecQualityMode: resp.RecQualityMode,
	}, nil
}

// SetShuffle turns shuffle on or off, preserving whatever repeat is currently
// set to. It reads the current mode first since SetPlayMode's single
// argument covers both settings at once.
func (c *Client) SetShuffle(ctx context.Context, shuffle bool) error {
	settings, err := c.TransportSettings(ctx)
	if err != nil {
		return err
	}
	return c.SetPlayMode(ctx, PlayModeFor(shuffle, settings.PlayMode.Repeat()))
}

// SetRepeat sets repeat mode, preserving whatever shuffle is currently set
// to.
func (c *Client) SetRepeat(ctx context.Context, repeat RepeatMode) error {
	settings, err := c.TransportSettings(ctx)
	if err != nil {
		return err
	}
	return c.SetPlayMode(ctx, PlayModeFor(settings.PlayMode.Shuffle(), repeat))
}
