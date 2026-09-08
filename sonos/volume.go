package sonos

import (
	"context"
	"strconv"
)

// masterChannel is the channel every volume and mute read applies to. Players
// also expose LF and RF, which only mean anything on a stereo pair and are not
// what a room's volume is.
const masterChannel = "Master"

// Volume is the player's own volume, 0 to 100.
func (c *Client) Volume(ctx context.Context) (int, error) {
	var resp struct {
		Volume string `xml:"CurrentVolume"`
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Channel", Value: masterChannel},
	}
	if err := c.Call(ctx, RenderingControl, "GetVolume", args, &resp); err != nil {
		return 0, err
	}
	return strconv.Atoi(resp.Volume)
}

// Muted reports whether the player is muted.
func (c *Client) Muted(ctx context.Context) (bool, error) {
	var resp struct {
		Mute string `xml:"CurrentMute"`
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Channel", Value: masterChannel},
	}
	if err := c.Call(ctx, RenderingControl, "GetMute", args, &resp); err != nil {
		return false, err
	}
	return resp.Mute == "1", nil
}

// GroupVolume is the volume of the whole group the player coordinates: the
// average its members are held around, rather than any one player's level.
//
// Ask the coordinator. A member answers with its group's volume too, but only
// the coordinator can change it.
func (c *Client) GroupVolume(ctx context.Context) (int, error) {
	var resp struct {
		Volume string `xml:"CurrentVolume"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, GroupRenderingControl, "GetGroupVolume", args, &resp); err != nil {
		return 0, err
	}
	return strconv.Atoi(resp.Volume)
}

// GroupMuted reports whether the whole group is muted.
func (c *Client) GroupMuted(ctx context.Context) (bool, error) {
	var resp struct {
		Mute string `xml:"CurrentMute"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, GroupRenderingControl, "GetGroupMute", args, &resp); err != nil {
		return false, err
	}
	return resp.Mute == "1", nil
}

// clampVolume keeps a volume within what a player accepts. A value outside
// 0..100 earns a 402 (invalid args) that says nothing about what was wrong
// with it, so it is worth catching here instead.
func clampVolume(volume int) int {
	switch {
	case volume < 0:
		return 0
	case volume > 100:
		return 100
	default:
		return volume
	}
}

// boolArg is how UPnP spells a boolean argument.
func boolArg(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// SetVolume sets the player's own volume, clamped to 0..100.
func (c *Client) SetVolume(ctx context.Context, volume int) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Channel", Value: masterChannel},
		{Name: "DesiredVolume", Value: strconv.Itoa(clampVolume(volume))},
	}
	return c.Call(ctx, RenderingControl, "SetVolume", args, nil)
}

// SetRelativeVolume adjusts the player's own volume by delta and returns the
// level it ended up at, which the player works out for itself - it is the
// one that knows where clamping left it.
func (c *Client) SetRelativeVolume(ctx context.Context, delta int) (int, error) {
	var resp struct {
		NewVolume string `xml:"NewVolume"`
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Channel", Value: masterChannel},
		{Name: "Adjustment", Value: strconv.Itoa(delta)},
	}
	if err := c.Call(ctx, RenderingControl, "SetRelativeVolume", args, &resp); err != nil {
		return 0, err
	}
	return strconv.Atoi(resp.NewVolume)
}

// SetMute mutes or unmutes the player.
func (c *Client) SetMute(ctx context.Context, muted bool) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Channel", Value: masterChannel},
		{Name: "DesiredMute", Value: boolArg(muted)},
	}
	return c.Call(ctx, RenderingControl, "SetMute", args, nil)
}

// SetGroupVolume sets the volume of the whole group this player coordinates,
// clamped to 0..100, keeping members' relative levels.
//
// This only works on the coordinator - a member answers 800 - and it is not
// auto-routed here: the caller is expected to have gone through Coordinator()
// already, the same as every other group call.
func (c *Client) SetGroupVolume(ctx context.Context, volume int) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "DesiredVolume", Value: strconv.Itoa(clampVolume(volume))},
	}
	return c.Call(ctx, GroupRenderingControl, "SetGroupVolume", args, nil)
}

// SetRelativeGroupVolume adjusts the group's volume by delta and returns the
// level it ended up at. Coordinator only, as with SetGroupVolume.
func (c *Client) SetRelativeGroupVolume(ctx context.Context, delta int) (int, error) {
	var resp struct {
		NewVolume string `xml:"NewVolume"`
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "Adjustment", Value: strconv.Itoa(delta)},
	}
	if err := c.Call(ctx, GroupRenderingControl, "SetRelativeGroupVolume", args, &resp); err != nil {
		return 0, err
	}
	return strconv.Atoi(resp.NewVolume)
}

// SetGroupMute mutes or unmutes the whole group. Coordinator only, as with
// SetGroupVolume.
func (c *Client) SetGroupMute(ctx context.Context, muted bool) error {
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "DesiredMute", Value: boolArg(muted)},
	}
	return c.Call(ctx, GroupRenderingControl, "SetGroupMute", args, nil)
}
