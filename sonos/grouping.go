package sonos

import (
	"context"
	"fmt"
	"strings"
)

// Join makes c leave whatever it is currently doing and play in sync with
// coordinatorID's group.
//
// coordinatorID must be the RINCON of a group's coordinator, not any member.
// A player accepts an x-rincon: URI pointed at a member too, but nothing
// useful comes of it - it does not relay through to the coordinator, it just
// leaves the caller playing alongside a player that is not driving anything.
// JoinGroupOf exists so a caller does not have to get this right by hand.
func (c *Client) Join(ctx context.Context, coordinatorID string) error {
	if coordinatorID == "" {
		return fmt.Errorf("sonos: join needs a coordinator ID")
	}
	if strings.HasPrefix(coordinatorID, "x-rincon:") {
		return fmt.Errorf("sonos: coordinator ID %q already carries the x-rincon: prefix", coordinatorID)
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "CurrentURI", Value: "x-rincon:" + coordinatorID},
		{Name: "CurrentURIMetaData", Value: ""},
	}
	return c.Call(ctx, AVTransport, "SetAVTransportURI", args, nil)
}

// JoinGroupOf makes c join the group other is currently in, whether other
// happens to be its coordinator or just a member of it.
//
// This is the form worth calling by hand: it reads the topology once from c,
// finds other's group, and joins that group's coordinator - which is what
// stops a caller passing a member's RINCON to Join by accident. Joining a
// player to the group it is already in is a no-op that succeeds, not an
// error worth guarding against; the player answers the repeat instruction the
// same way it answered the first one.
func (c *Client) JoinGroupOf(ctx context.Context, other *Client) error {
	// Joining a player to itself would point its transport at its own
	// x-rincon: URI, which is not a group of one, just a player following
	// nothing. Nobody means this, so it is a mistake rather than a no-op.
	if other.Address == c.Address {
		return fmt.Errorf("sonos: %s cannot join itself", c.Address)
	}
	topology, err := c.Topology(ctx)
	if err != nil {
		return err
	}
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			if member.Address != other.Address {
				continue
			}
			coordinator := group.CoordinatorMember()
			if coordinator.ID == "" {
				return fmt.Errorf("sonos: group %q has no coordinator", group.Name())
			}
			return c.Join(ctx, coordinator.ID)
		}
	}
	return fmt.Errorf("sonos: %s is not in the topology %s just read", other.Address, c.Address)
}

// Standalone is what BecomeCoordinatorOfStandaloneGroup reports back.
type Standalone struct {
	// DelegatedCoordinator is the player that took over the group this one
	// just left, empty when nothing needed taking over.
	DelegatedCoordinator string
	// GroupID is the new group of one this player now coordinates.
	GroupID string
}

// Leave takes c out of whatever group it is in and makes it coordinate a
// group of its own, playing nothing.
//
// The interesting case is a coordinator of a multi-member group leaving: the
// rest of the group still needs someone driving it, and DelegatedCoordinator
// is how the player that just left says who it handed that job to. What the
// remaining members actually do about it is confirmed against real players,
// not assumed here.
func (c *Client) Leave(ctx context.Context) (*Standalone, error) {
	var resp struct {
		DelegatedCoordinator string `xml:"DelegatedGroupCoordinatorID"`
		GroupID              string `xml:"NewGroupID"`
	}
	args := []Arg{{Name: "InstanceID", Value: "0"}}
	if err := c.Call(ctx, AVTransport, "BecomeCoordinatorOfStandaloneGroup", args, &resp); err != nil {
		return nil, err
	}
	return &Standalone{DelegatedCoordinator: resp.DelegatedCoordinator, GroupID: resp.GroupID}, nil
}

// DelegateCoordination hands c's role as its group's coordinator to
// newCoordinatorID, another member of the same group. With rejoin true, c
// stays in the group under its new coordinator; with rejoin false, c drops
// out of the group entirely, the way Leave would.
//
// The service description says sending this to a player that is not a
// coordinator "has no results" - it fails silently, answering success while
// changing nothing. That is worse than an error, so c's own position is
// checked first with Locate: c must be the coordinator, and newCoordinatorID
// must already be in the group it coordinates, or the call is refused before
// it is made.
func (c *Client) DelegateCoordination(ctx context.Context, newCoordinatorID string, rejoin bool) error {
	member, group, err := c.Locate(ctx)
	if err != nil {
		return err
	}
	if member.ID != group.Coordinator {
		return fmt.Errorf("sonos: %s is not %s's coordinator", c.Address, group.Name())
	}
	// Handing the role to the player that already holds it changes nothing,
	// and the member check below would wave it through.
	if newCoordinatorID == member.ID {
		return fmt.Errorf("sonos: %s already coordinates %s", c.Address, group.Name())
	}
	found := false
	for _, m := range group.Members {
		if m.ID == newCoordinatorID {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("sonos: %s is not a member of %s", newCoordinatorID, group.Name())
	}
	args := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "NewCoordinator", Value: newCoordinatorID},
		{Name: "RejoinGroup", Value: boolArg(rejoin)},
	}
	return c.Call(ctx, AVTransport, "DelegateGroupCoordinationTo", args, nil)
}
