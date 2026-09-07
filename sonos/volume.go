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
