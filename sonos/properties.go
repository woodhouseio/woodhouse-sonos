package sonos

import (
	"context"
	"errors"
	"strings"
)

// DeviceProperties is a player's own name, icon and other per-player
// settings. Unlike transport or grouping, none of this is shared across a
// group, so every call here goes to the player itself, never a coordinator.
var DeviceProperties = Service{
	Type:        "urn:schemas-upnp-org:service:DeviceProperties:1",
	ControlPath: "/DeviceProperties/Control",
	EventPath:   "/DeviceProperties/Event",
}

// ZoneAttributes is what GetZoneAttributes reports and SetZoneAttributes
// writes: the player's room name, its icon, and a configuration string this
// package has no use for beyond carrying it through unchanged.
type ZoneAttributes struct {
	Name          string
	Icon          string
	Configuration string
}

// ErrEmptyName is what Rename answers when asked to set a name that is empty
// once trimmed - there is nothing a player could be renamed to.
var ErrEmptyName = errors.New("sonos: name cannot be empty")

// ZoneAttributes reads a player's own name, icon and configuration.
//
// Newer firmware also answers with CurrentTargetRoomName, which is ignored
// here: nothing downstream has a use for it, and reading only the three
// fields SoCo has always read is what keeps this working the same way on old
// and new firmware alike.
func (c *Client) ZoneAttributes(ctx context.Context) (*ZoneAttributes, error) {
	var resp struct {
		Name          string `xml:"CurrentZoneName"`
		Icon          string `xml:"CurrentIcon"`
		Configuration string `xml:"CurrentConfiguration"`
	}
	if err := c.Call(ctx, DeviceProperties, "GetZoneAttributes", nil, &resp); err != nil {
		return nil, err
	}
	return &ZoneAttributes{Name: resp.Name, Icon: resp.Icon, Configuration: resp.Configuration}, nil
}

// SetZoneAttributes writes a player's name, icon and configuration in one
// call, in the order the service declares them - the raw write, all three
// fields. Rename is what a caller wants for changing the name on its own: it
// reads the current icon and configuration first, since nothing documents
// whether writing them as empty strings would clear a choice made in the app.
func (c *Client) SetZoneAttributes(ctx context.Context, attrs ZoneAttributes) error {
	args := []Arg{
		{Name: "DesiredZoneName", Value: attrs.Name},
		{Name: "DesiredIcon", Value: attrs.Icon},
		{Name: "DesiredConfiguration", Value: attrs.Configuration},
	}
	return c.Call(ctx, DeviceProperties, "SetZoneAttributes", args, nil)
}

// Rename changes a player's room name, leaving its icon and configuration
// exactly as they were.
//
// SoCo has sent DesiredIcon and DesiredConfiguration as empty strings for a
// rename for years, but whether an empty icon clears the one chosen in the
// app is undocumented. That is not worth gambling on for an action nobody
// performs twice a year, so the current attributes are read back first and
// only the name is replaced.
//
// Renaming to the name the player already has is a no-op that returns nil
// without writing anything.
func (c *Client) Rename(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrEmptyName
	}
	current, err := c.ZoneAttributes(ctx)
	if err != nil {
		return err
	}
	if current.Name == name {
		return nil
	}
	return c.SetZoneAttributes(ctx, ZoneAttributes{
		Name:          name,
		Icon:          current.Icon,
		Configuration: current.Configuration,
	})
}
