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
