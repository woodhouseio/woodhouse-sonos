// Command sonosctl drives Sonos players over their local UPnP API on port
// 1400 - no Sonos account, no cloud. It is the exploration step ahead of a
// woodhouse bridge.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jimjibone/woodhouse-sonos/discovery"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

const usage = `usage: sonosctl [flags] [command [args]]

Commands:
  discover               find Sonos players on the network (default)
  describe <host>        describe the player at an address, without multicast
  topology               show the household's players and how they are grouped
  state                  what every group is playing, and how loud

Flags:
`

func main() {
	var (
		host    = flag.String("host", "", "player to ask, e.g. 192.0.2.10 (default: whichever answers a search first)")
		timeout = flag.Duration("timeout", discovery.DefaultSearchTimeout, "how long to listen for replies to a search")
		asJSON  = flag.Bool("json", false, "print as JSON")
	)
	flag.Usage = func() {
		fmt.Fprint(flag.CommandLine.Output(), usage)
		flag.PrintDefaults()
	}
	flag.Parse()

	command, args := "discover", flag.Args()
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var err error
	switch command {
	case "discover":
		err = discover(ctx, *timeout, *asJSON)
	case "describe":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "error: describe needs one address, e.g. 192.0.2.10")
			flag.Usage()
			os.Exit(2)
		}
		err = describe(ctx, args[0], *asJSON)
	case "topology":
		err = showTopology(ctx, *host, *timeout, *asJSON)
	case "state":
		err = showState(ctx, *host, *timeout, *asJSON)
	default:
		fmt.Fprintf(os.Stderr, "error: unknown command %q\n", command)
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func discover(ctx context.Context, timeout time.Duration, asJSON bool) error {
	players, err := discovery.Search(ctx, timeout)
	if err != nil {
		return err
	}
	if len(players) == 0 {
		return fmt.Errorf("no Sonos players answered in %s", timeout)
	}
	return showPlayers(players, asJSON)
}

func describe(ctx context.Context, host string, asJSON bool) error {
	player, err := discovery.Lookup(ctx, nil, host)
	if err != nil {
		return err
	}
	return showPlayers([]discovery.Player{*player}, asJSON)
}

// showTopology asks one player for the whole household. Any player answers for
// all of them, so the one that is asked only has to be reachable.
func showTopology(ctx context.Context, host string, timeout time.Duration, asJSON bool) error {
	if host == "" {
		var err error
		host, err = anyPlayer(ctx, timeout)
		if err != nil {
			return err
		}
	}

	topology, err := sonos.New(host).Topology(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return encode(topology)
	}

	// Players answer in whatever order they please, so sort for output that
	// can be compared between runs.
	groups := topology.Groups
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name() < groups[j].Name() })

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, group := range groups {
		fmt.Fprintf(w, "%s\t\t\n", group.Name())
		for _, member := range group.Members {
			role := ""
			switch {
			case member.ID == group.Coordinator:
				role = "coordinator"
			case member.Invisible:
				role = "bonded"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n",
				member.ZoneName, member.Address, role, extras(member))
		}
	}
	for _, vanished := range topology.Vanished {
		fmt.Fprintf(w, "%s\t\t(vanished)\t%s\n", vanished.ZoneName, vanished.Reason)
	}
	return w.Flush()
}

// groupState is one group's playback, plus the volume each of its rooms is
// set to.
type groupState struct {
	Group   string        `json:"group"`
	Address string        `json:"address"`
	State   *sonos.State  `json:"state"`
	Volume  int           `json:"groupVolume"`
	Members []memberState `json:"members,omitempty"`
}

type memberState struct {
	Room    string `json:"room"`
	Address string `json:"address"`
	Volume  int    `json:"volume"`
	Muted   bool   `json:"muted"`
}

// showState reads what each group is playing. With no -host it covers the
// whole household, asking each group's coordinator, since a member's own
// transport only mirrors whatever the coordinator is doing.
func showState(ctx context.Context, host string, timeout time.Duration, asJSON bool) error {
	if host == "" {
		var err error
		host, err = anyPlayer(ctx, timeout)
		if err != nil {
			return err
		}
	}

	topology, err := sonos.New(host).Topology(ctx)
	if err != nil {
		return err
	}
	groups := topology.Groups
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name() < groups[j].Name() })

	states := make([]groupState, 0, len(groups))
	for _, group := range groups {
		coordinator := group.CoordinatorMember()
		if coordinator.Address == "" {
			continue
		}
		client := sonos.New(coordinator.Address)
		state, err := client.State(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", group.Name(), err)
		}
		groupVolume, err := client.GroupVolume(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", group.Name(), err)
		}

		current := groupState{
			Group:   group.Name(),
			Address: coordinator.Address,
			State:   state,
			Volume:  groupVolume,
		}
		// Per-room volumes only say anything extra once a group has more
		// than one room in it.
		if members := group.VisibleMembers(); len(members) > 1 {
			for _, member := range members {
				memberClient := sonos.New(member.Address)
				volume, err := memberClient.Volume(ctx)
				if err != nil {
					return fmt.Errorf("%s: %w", member.ZoneName, err)
				}
				muted, err := memberClient.Muted(ctx)
				if err != nil {
					return fmt.Errorf("%s: %w", member.ZoneName, err)
				}
				current.Members = append(current.Members, memberState{
					Room:    member.ZoneName,
					Address: member.Address,
					Volume:  volume,
					Muted:   muted,
				})
			}
		}
		states = append(states, current)
	}

	if asJSON {
		return encode(states)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "GROUP\tSTATE\tSOURCE\tVOLUME\tPOSITION\tNOW PLAYING")
	for _, group := range states {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			group.Group, group.State.Transport.State, group.State.Media.Source(),
			volumeText(group.Volume, group.State.Muted),
			positionText(group.State.Position), group.State.NowPlaying())
		for _, member := range group.Members {
			fmt.Fprintf(w, "  %s\t\t\t%s\t\t\n",
				member.Room, volumeText(member.Volume, member.Muted))
		}
	}
	return w.Flush()
}

func volumeText(volume int, muted bool) string {
	if muted {
		return fmt.Sprintf("%d muted", volume)
	}
	return strconv.Itoa(volume)
}

// positionText shows how far in the player is, and how long the track runs
// when it has a length. Sources that report no position at all get nothing,
// rather than a misleading 0:00.
func positionText(position sonos.Position) string {
	if !position.Timed {
		return ""
	}
	if position.Duration == 0 {
		return clock(position.Elapsed)
	}
	return clock(position.Elapsed) + "/" + clock(position.Duration)
}

func clock(d time.Duration) string {
	d = d.Round(time.Second)
	if hours := int(d.Hours()); hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// extras is the per-player detail worth seeing while working the protocol out:
// battery on a portable, and how a bonded set is wired up.
func extras(member sonos.Member) string {
	var parts []string
	if battery := member.Battery; battery != nil {
		state := "on battery"
		if battery.Charging {
			state = "charging"
		}
		parts = append(parts, fmt.Sprintf("battery %d%% %s", battery.Percent, state))
	}
	if member.ChannelMapSet != "" {
		parts = append(parts, "stereo pair")
	}
	if len(member.Satellites) > 0 {
		parts = append(parts, fmt.Sprintf("%d satellites", len(member.Satellites)))
	}
	return strings.Join(parts, ", ")
}

// anyPlayer finds one reachable player to ask about the household.
func anyPlayer(ctx context.Context, timeout time.Duration) (string, error) {
	players, err := discovery.Search(ctx, timeout)
	if err != nil {
		return "", err
	}
	if len(players) == 0 {
		return "", fmt.Errorf("no Sonos players answered in %s; give -host instead", timeout)
	}
	return players[0].Address, nil
}

func showPlayers(players []discovery.Player, asJSON bool) error {
	if asJSON {
		return encode(players)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROOM\tADDRESS\tMODEL\tVERSION\tID")
	for _, player := range players {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			player.Name(), player.Address, model(player),
			player.SoftwareVersion, player.ID)
	}
	if err := w.Flush(); err != nil {
		return err
	}

	// Two systems on one network is rare enough to be worth saying out loud:
	// players in different households share nothing, and treating them as one
	// system would look like the bridge inventing devices.
	households := make(map[string]bool)
	for _, player := range players {
		if player.Household != "" {
			households[player.Household] = true
		}
	}
	if len(households) > 1 {
		fmt.Fprintf(os.Stderr, "\nwarning: %d Sonos households on this network\n", len(households))
	}
	return nil
}

func model(player discovery.Player) string {
	if player.ModelNumber == "" {
		return player.ModelName
	}
	return fmt.Sprintf("%s (%s)", player.ModelName, player.ModelNumber)
}

func encode(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
