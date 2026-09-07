package sonos

import (
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Topology is the whole household: every player in it, and how they are
// currently grouped.
//
// Any player answers for the whole household, so one reachable player is
// enough to see all of them - including players that discovery missed because
// a multicast reply went astray.
type Topology struct {
	Groups []Group `json:"groups"`
	// Vanished are players the household remembers but cannot currently
	// reach, e.g. one that has been unplugged. They are worth keeping: a
	// bridge that forgets them drops the device from woodhouse the moment
	// someone switches a speaker off at the wall.
	Vanished []Vanished `json:"vanished,omitempty"`
}

// Group is a set of players playing in sync, driven by one coordinator.
//
// Every player is in a group even when it is playing alone, in which case it
// coordinates a group of one. Control goes to the coordinator: asking a member
// to play or to change track does nothing useful.
type Group struct {
	// ID is the group's identity, e.g.
	// "RINCON_000ABBCCDDEE01400:2843129358". It changes whenever grouping
	// changes, so it is not something to key a device on.
	ID string `json:"id"`
	// Coordinator is the ID of the player driving the group.
	Coordinator string   `json:"coordinator"`
	Members     []Member `json:"members"`
}

// Member is one player in a group.
type Member struct {
	// ID is the player's stable identity, e.g.
	// "RINCON_000ABBCCDDEE01400".
	ID string `json:"id"`
	// ZoneName is the room name. This is the authority on what a player is
	// called: it follows a rename immediately, while the name in the
	// device description can lag behind.
	ZoneName string `json:"zoneName"`
	// Address is the player's host:port, from the topology's Location.
	Address  string `json:"address,omitempty"`
	Location string `json:"location,omitempty"`
	// Icon is the room icon chosen in the app, e.g.
	// "x-rincon-roomicon:kitchen".
	Icon            string `json:"icon,omitempty"`
	SoftwareVersion string `json:"softwareVersion,omitempty"`
	BootSeq         int    `json:"bootSeq,omitempty"`
	// Invisible marks a player that is part of another player's setup
	// rather than a room of its own: the second half of a stereo pair, a
	// sub, a surround, or a BOOST. Publishing one to woodhouse would put a
	// speaker in the list that nobody can address on its own.
	Invisible bool `json:"invisible,omitempty"`
	// ChannelMapSet describes a stereo pair, e.g.
	// "RINCON_A01400:LF,LF;RINCON_B01400:RF,RF". Present on the visible
	// player of the pair.
	ChannelMapSet string `json:"channelMapSet,omitempty"`
	// HTSatChanMapSet describes a home theatre's satellites in the same
	// shape, e.g. "RINCON_A01400:LF,RF;RINCON_B01400:SW".
	HTSatChanMapSet string `json:"htSatChanMapSet,omitempty"`
	// Satellites are the players bonded to this one. They are listed here
	// as well as being invisible members in their own right.
	Satellites []Member `json:"satellites,omitempty"`
	// Battery is present on portable players only.
	Battery *Battery `json:"battery,omitempty"`
}

// Battery is a portable player's power state, which arrives as a string of
// key:value pairs on the topology rather than through any service of its own.
type Battery struct {
	// Percent is the charge level shown in the app.
	Percent int `json:"percent"`
	// Charging is true while the player is on power.
	Charging bool `json:"charging"`
	// State is the raw charge state, e.g. "CHARGING", "NOT_CHARGING".
	State string `json:"state,omitempty"`
	// Temperature is the battery temperature in degrees celsius.
	Temperature int `json:"temperature,omitempty"`
}

// Vanished is a player the household knows about but cannot reach.
type Vanished struct {
	ID       string `json:"id"`
	ZoneName string `json:"zoneName,omitempty"`
	// Reason is why it went, e.g. "powered off".
	Reason string `json:"reason,omitempty"`
}

// Name is what to call the group: the coordinator's room, plus a count when
// other rooms have joined it, which is how the Sonos app labels them too.
func (g Group) Name() string {
	name := g.CoordinatorMember().ZoneName
	if joined := len(g.VisibleMembers()) - 1; joined > 0 {
		return fmt.Sprintf("%s + %d", name, joined)
	}
	return name
}

// CoordinatorMember is the member driving the group. It returns the zero
// Member if the group somehow lists no coordinator.
func (g Group) CoordinatorMember() Member {
	for _, member := range g.Members {
		if member.ID == g.Coordinator {
			return member
		}
	}
	return Member{}
}

// VisibleMembers are the group's members that stand as rooms of their own,
// which is what a bridge should publish and a user expects to see.
func (g Group) VisibleMembers() []Member {
	visible := make([]Member, 0, len(g.Members))
	for _, member := range g.Members {
		if !member.Invisible {
			visible = append(visible, member)
		}
	}
	return visible
}

// Players are every visible player in the household, whatever its grouping.
func (t *Topology) Players() []Member {
	var players []Member
	for _, group := range t.Groups {
		players = append(players, group.VisibleMembers()...)
	}
	return players
}

// GroupOf returns the group a player belongs to, and whether it was found.
func (t *Topology) GroupOf(playerID string) (Group, bool) {
	for _, group := range t.Groups {
		for _, member := range group.Members {
			if member.ID == playerID {
				return group, true
			}
		}
	}
	return Group{}, false
}

// Topology asks the player for the household's zone group state.
func (c *Client) Topology(ctx context.Context) (*Topology, error) {
	var resp struct {
		// The state arrives as an escaped XML document inside the
		// response, so it is taken as a string and parsed separately.
		State string `xml:"ZoneGroupState"`
	}
	if err := c.Call(ctx, ZoneGroupTopology, "GetZoneGroupState", nil, &resp); err != nil {
		return nil, err
	}
	return parseTopology([]byte(resp.State))
}

// zoneGroupState is the escaped document the topology arrives in.
type zoneGroupState struct {
	Groups   []zoneGroup      `xml:"ZoneGroups>ZoneGroup"`
	Vanished []vanishedDevice `xml:"VanishedDevices>Device"`
}

type zoneGroup struct {
	ID          string            `xml:"ID,attr"`
	Coordinator string            `xml:"Coordinator,attr"`
	Members     []zoneGroupMember `xml:"ZoneGroupMember"`
}

type zoneGroupMember struct {
	UUID            string            `xml:"UUID,attr"`
	Location        string            `xml:"Location,attr"`
	ZoneName        string            `xml:"ZoneName,attr"`
	Icon            string            `xml:"Icon,attr"`
	SoftwareVersion string            `xml:"SoftwareVersion,attr"`
	BootSeq         string            `xml:"BootSeq,attr"`
	Invisible       string            `xml:"Invisible,attr"`
	ChannelMapSet   string            `xml:"ChannelMapSet,attr"`
	HTSatChanMapSet string            `xml:"HTSatChanMapSet,attr"`
	MoreInfo        string            `xml:"MoreInfo,attr"`
	Satellites      []zoneGroupMember `xml:"Satellite"`
}

type vanishedDevice struct {
	UUID     string `xml:"UUID,attr"`
	ZoneName string `xml:"ZoneName,attr"`
	Reason   string `xml:"Reason,attr"`
}

func parseTopology(raw []byte) (*Topology, error) {
	var state zoneGroupState
	if err := xml.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("parse zone group state: %w", err)
	}

	topology := &Topology{Groups: make([]Group, 0, len(state.Groups))}
	for _, group := range state.Groups {
		members := make([]Member, 0, len(group.Members))
		for _, member := range group.Members {
			members = append(members, convertMember(member))
		}
		topology.Groups = append(topology.Groups, Group{
			ID:          group.ID,
			Coordinator: group.Coordinator,
			Members:     members,
		})
	}
	for _, device := range state.Vanished {
		topology.Vanished = append(topology.Vanished, Vanished{
			ID:       device.UUID,
			ZoneName: device.ZoneName,
			Reason:   device.Reason,
		})
	}
	return topology, nil
}

func convertMember(raw zoneGroupMember) Member {
	bootSeq, _ := strconv.Atoi(raw.BootSeq)
	member := Member{
		ID:              raw.UUID,
		ZoneName:        raw.ZoneName,
		Location:        raw.Location,
		Icon:            raw.Icon,
		SoftwareVersion: raw.SoftwareVersion,
		BootSeq:         bootSeq,
		Invisible:       raw.Invisible == "1",
		ChannelMapSet:   raw.ChannelMapSet,
		HTSatChanMapSet: raw.HTSatChanMapSet,
		Battery:         parseBattery(raw.MoreInfo),
	}
	if address, err := addressFromLocation(raw.Location); err == nil {
		member.Address = address
	}
	for _, satellite := range raw.Satellites {
		member.Satellites = append(member.Satellites, convertMember(satellite))
	}
	return member
}

// parseBattery reads a portable player's MoreInfo attribute, e.g.
// "RawBattPct:94,BattPct:100,BattChg:CHARGING,BattTmp:35". Players on mains
// power carry no such fields, and get no battery.
func parseBattery(moreInfo string) *Battery {
	if moreInfo == "" {
		return nil
	}
	fields := make(map[string]string)
	for pair := range strings.SplitSeq(moreInfo, ",") {
		key, value, found := strings.Cut(pair, ":")
		if !found {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	percent, ok := fields["BattPct"]
	if !ok {
		return nil
	}
	battery := &Battery{State: fields["BattChg"]}
	battery.Percent, _ = strconv.Atoi(percent)
	battery.Charging = fields["BattChg"] == "CHARGING"
	battery.Temperature, _ = strconv.Atoi(fields["BattTmp"])
	return battery
}

// addressFromLocation reduces a description URL to the host:port to talk to.
func addressFromLocation(location string) (string, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("parse location %q: %w", location, err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("location %q has no host", location)
	}
	if parsed.Port() == "" {
		return net.JoinHostPort(parsed.Host, strconv.Itoa(ControlPort)), nil
	}
	return parsed.Host, nil
}
