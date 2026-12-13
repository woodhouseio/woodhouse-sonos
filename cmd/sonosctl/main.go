// Command sonosctl drives Sonos players over their local UPnP API on port
// 1400 - no Sonos account, no cloud. It is the exploration step ahead of a
// woodhouse bridge.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/woodhouseio/woodhouse-sonos/discovery"
	"github.com/woodhouseio/woodhouse-sonos/household"
	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

const usage = `usage: sonosctl [flags] [command [args]]

Commands:
  discover               find Sonos players on the network (default)
  describe <host>        describe the player at an address, without multicast
  topology               show the household's players and how they are grouped
  state                  what every group is playing, and how loud
  watch                  subscribe to every player and print changes as they happen
  household              run the household model and print what it sees as it changes

  favourites                      list the household's Sonos favourites
  playlists                       list the household's playlists
  favourite <name>                play a favourite on the named player's group
  playlist <name>                 play a playlist on the named player's group

  play|pause|stop|next|prev       control the named player's group
  seek <target>                   "1:23", "0:01:23" or "track 4"
  playmode [mode]                 NORMAL, REPEAT_ALL, REPEAT_ONE, SHUFFLE_NOREPEAT,
                                   SHUFFLE, SHUFFLE_REPEAT_ONE, "shuffle on|off" or
                                   "repeat off|all|one"; no argument prints it
  volume [N|+N|-N]                the named room's own volume; no argument prints it
  groupvolume [N|+N|-N]           the same for the whole group
  mute [on|off|toggle]            the named room's own mute; no argument prints it
  groupmute [on|off|toggle]       the same for the whole group
  join <room>                     join the named player to <room>'s group
  leave                           make the named player a standalone group of one
  delegate <room>                 hand this group's coordinator role to <room>,
                                   which must already be in the group, without
                                   leaving it
  rename <name>                   rename the named player

Control commands need -room or -host to say which player.

Flags:
`

func main() {
	var (
		host     = flag.String("host", "", "player to ask, e.g. 192.0.2.10 (default: whichever answers a search first)")
		room     = flag.String("room", "", "room to control, by ZoneName, case-insensitively (control commands only)")
		timeout  = flag.Duration("timeout", discovery.DefaultSearchTimeout, "how long to listen for replies to a search")
		asJSON   = flag.Bool("json", false, "print as JSON")
		watchFor = flag.Duration("for", 0, "how long to watch for; zero waits for an interrupt")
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
		refuseArgs(command, args)
		err = showTopology(ctx, *host, *timeout, *asJSON)
	case "state":
		refuseArgs(command, args)
		err = showState(ctx, *host, *timeout, *asJSON)
	case "watch":
		refuseArgs(command, args)
		// Watching has no natural end, so it gets no deadline: it runs
		// until interrupted, or until -for elapses.
		err = watch(*host, *timeout, *watchFor)
	case "household":
		refuseArgs(command, args)
		// Same reasoning as watch: no deadline beyond -for or an interrupt.
		err = householdCommand(*host, *watchFor)
	case "favourites":
		refuseArgs(command, args)
		err = listLibrary(ctx, *host, *timeout, sonos.FavouritesObjectID, *asJSON)
	case "playlists":
		refuseArgs(command, args)
		err = listLibrary(ctx, *host, *timeout, sonos.PlaylistsObjectID, *asJSON)
	case "favourite":
		err = playLibraryCommand(ctx, args, *room, *host, *timeout, sonos.FavouritesObjectID, "favourite")
	case "playlist":
		err = playLibraryCommand(ctx, args, *room, *host, *timeout, sonos.PlaylistsObjectID, "playlist")
	case "play", "pause", "stop", "next", "prev":
		refuseArgs(command, args)
		err = transportCommand(ctx, command, *room, *host, *timeout)
	case "seek":
		err = seekCommand(ctx, args, *room, *host, *timeout)
	case "playmode":
		err = playModeCommand(ctx, args, *room, *host, *timeout)
	case "volume":
		err = volumeCommand(ctx, args, *room, *host, *timeout)
	case "groupvolume":
		err = groupVolumeCommand(ctx, args, *room, *host, *timeout)
	case "mute":
		err = muteCommand(ctx, args, *room, *host, *timeout)
	case "groupmute":
		err = groupMuteCommand(ctx, args, *room, *host, *timeout)
	case "join":
		err = joinCommand(ctx, args, *room, *host, *timeout)
	case "leave":
		refuseArgs(command, args)
		err = leaveCommand(ctx, *room, *host, *timeout)
	case "delegate":
		err = delegateCommand(ctx, args, *room, *host, *timeout)
	case "rename":
		err = renameCommand(ctx, args, *room, *host, *timeout)
	default:
		fmt.Fprintf(os.Stderr, "error: unknown command %q\n", command)
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		// 701 is what a stopped queue or a line-in answers to a command that
		// wants somewhere to move to. The raw UPnP code means nothing to
		// someone driving this by hand; what it means does.
		if errors.Is(err, sonos.ErrTransitionNotAvailable) {
			fmt.Fprintln(os.Stderr, "error: nothing to skip to")
		} else {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		os.Exit(1)
	}
}

// refuseArgs rejects anything trailing a command that takes none.
//
// The flag package stops parsing at the first non-flag word, so "watch -for
// 20s" leaves the flag unparsed and the command waiting forever on a default
// it was never given. Failing is better than obeying something else than what
// was typed.
func refuseArgs(command string, args []string) {
	if len(args) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "error: %s takes no arguments, got %q; flags go before the command\n",
		command, strings.Join(args, " "))
	os.Exit(2)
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

// listLibrary lists what objectID's Browse returns - favourites or playlists.
// Both are household-wide, so, like topology and state, this needs no -room:
// whichever player answers first has the same list as any other.
func listLibrary(ctx context.Context, host string, timeout time.Duration, objectID string, asJSON bool) error {
	if host == "" {
		var err error
		host, err = anyPlayer(ctx, timeout)
		if err != nil {
			return err
		}
	}
	items, err := sonos.New(host).Browse(ctx, objectID)
	if err != nil {
		return err
	}
	if asJSON {
		return encode(items)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TITLE\tCLASS\tURI")
	for _, item := range items {
		fmt.Fprintf(w, "%s\t%s\t%s\n", item.Title, item.Class, item.URI)
	}
	return w.Flush()
}

// watch subscribes to every player in the household and prints what they push.
//
// Each player is subscribed to for its own transport and volume, and one is
// subscribed to for the topology, which it reports for the whole household.
func watch(host string, timeout, watchFor time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if watchFor > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, watchFor)
		defer cancel()
	}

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

	// Events name the player by address, so the rooms have to be looked up
	// from the topology to print anything a person can read.
	rooms := make(map[string]string)
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			rooms[member.Address] = member.ZoneName
		}
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	var mu sync.Mutex
	listener := sonos.NewListener(func(event *sonos.Event) {
		// Events arrive from several players at once, and a tabwriter is
		// not safe to share.
		mu.Lock()
		defer mu.Unlock()
		room := rooms[event.Address]
		if room == "" {
			room = event.Address
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			time.Now().Format("15:04:05"), room, serviceName(event.Service), describeEvent(event))
		w.Flush()
	})
	if err := listener.Start(); err != nil {
		return err
	}
	defer listener.Close()

	subscribed := 0
	for _, player := range topology.Players() {
		for _, service := range []sonos.Service{sonos.AVTransport, sonos.RenderingControl} {
			if _, err := listener.Subscribe(ctx, player.Address, service); err != nil {
				return err
			}
			subscribed++
		}
	}
	// One topology subscription covers the household; every player would
	// report the same changes.
	if _, err := listener.Subscribe(ctx, host, sonos.ZoneGroupTopology); err != nil {
		return err
	}
	subscribed++

	fmt.Fprintf(os.Stderr, "watching %d subscriptions on port %d; interrupt to stop\n",
		subscribed, listener.Port())
	<-ctx.Done()
	return nil
}

// householdCommand runs the household model and prints what it sees: each
// change as it happens, then a snapshot of every player the model currently
// holds, so which ones exist and whether they are online is obvious without
// having to read the change log back.
func householdCommand(host string, watchFor time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if watchFor > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, watchFor)
		defer cancel()
	}

	opts := household.Options{
		Logf: func(format string, args ...any) { fmt.Fprintf(os.Stderr, "household: "+format+"\n", args...) },
	}
	if host != "" {
		opts.Seed = []string{host}
	}
	h := household.New(opts)

	var mu sync.Mutex
	h.OnChange(func(change household.Change) {
		// Changes can arrive for several players close together; a
		// tabwriter is not safe to share across them.
		mu.Lock()
		defer mu.Unlock()
		fmt.Printf("%s %s\n", time.Now().Format("15:04:05"), describeHouseholdChange(change))
		printHouseholdSnapshot(h)
	})

	fmt.Fprintln(os.Stderr, "running the household model; interrupt to stop")
	return h.Run(ctx)
}

// describeHouseholdChange is one line naming what happened, matched to
// describeEvent's shape for watch so the two read alike.
func describeHouseholdChange(change household.Change) string {
	player := change.Player
	switch change.Kind {
	case household.PlayerAdded:
		return fmt.Sprintf("added %s (%s)", player.Name, player.ID)
	case household.PlayerRemoved:
		return fmt.Sprintf("removed %s (%s)", player.Name, player.ID)
	case household.PlayerOnline:
		return fmt.Sprintf("online %s", player.Name)
	case household.PlayerOffline:
		// Only a player the household reported as vanished carries a reason.
		// One that simply stopped answering has none, and an empty pair of
		// brackets reads like the reason went missing rather than never
		// having existed.
		if player.Vanished == "" {
			return fmt.Sprintf("offline %s (stopped answering)", player.Name)
		}
		return fmt.Sprintf("offline %s (%s)", player.Name, player.Vanished)
	case household.PlayerUpdated:
		return fmt.Sprintf("updated %s", player.Name)
	case household.GroupingChanged:
		return "grouping changed"
	default:
		return string(change.Kind)
	}
}

// printHouseholdSnapshot prints every player the model currently holds, so
// which ones exist and whether they are online is obvious at a glance -
// this is what the live unplug test is driven from.
func printHouseholdSnapshot(h *household.Household) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PLAYER\tADDRESS\tONLINE\tSTATE\tVOLUME\tGROUP")
	for _, player := range h.Players() {
		online := "online"
		switch {
		case player.Online:
		case player.Vanished != "":
			online = "offline: " + player.Vanished
		default:
			// Went quiet rather than being reported gone, so there is no
			// reason to give beyond that it stopped answering.
			online = "offline"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			player.Name, player.Address, online, player.Transport.State,
			volumeText(player.Volume, player.Muted), householdGroup(h, player))
	}
	w.Flush()
}

// householdGroup names the group a player is in by its coordinator's room
// rather than by the group ID, which is a RINCON and a number and says
// nothing to a person watching the model move.
func householdGroup(h *household.Household, player household.Player) string {
	if player.ID == player.Coordinator {
		return player.Name + " (coordinator)"
	}
	if coordinator, ok := h.Player(player.Coordinator); ok {
		return "following " + coordinator.Name
	}
	return "following " + player.Coordinator
}

// resolvedTarget is the player a control command settled on: the client to
// call, the member entry that named it, and the group it currently belongs
// to. The group is what "Kitchen + 1" style output comes from, and it costs
// nothing extra since finding the player already means reading the topology.
// The topology itself is kept too - join and delegate need a second lookup by
// room name, and re-reading it would mean asking the household twice for
// something that does not change between the two calls.
type resolvedTarget struct {
	client   *sonos.Client
	member   sonos.Member
	group    sonos.Group
	topology *sonos.Topology
}

// target resolves the player a control command should act on.
//
// -room picks by ZoneName, case-insensitively, since that is how a person
// names a speaker; -room wins when both are given, since naming a room is
// the more specific instruction. -host picks by address. With neither, there
// is nothing to control and no reasonable default to guess, so it fails
// listing the rooms found rather than picking one.
func target(ctx context.Context, room, host string, timeout time.Duration) (*resolvedTarget, error) {
	askHost := host
	if askHost == "" {
		var err error
		askHost, err = anyPlayer(ctx, timeout)
		if err != nil {
			return nil, err
		}
	}
	topology, err := sonos.New(askHost).Topology(ctx)
	if err != nil {
		return nil, err
	}

	if room != "" {
		member, group, err := memberByRoom(topology, room)
		if err != nil {
			return nil, err
		}
		return &resolvedTarget{client: sonos.New(member.Address), member: member, group: group, topology: topology}, nil
	}
	if host == "" {
		return nil, fmt.Errorf("control commands need -room or -host; rooms: %s",
			strings.Join(roomNames(topology), ", "))
	}
	matchAddress := sonos.New(host).Address
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			if member.Address != matchAddress {
				continue
			}
			return &resolvedTarget{client: sonos.New(member.Address), member: member, group: group, topology: topology}, nil
		}
	}
	return nil, fmt.Errorf("%s answered but is not in its own household's topology", host)
}

// memberByRoom finds a player by ZoneName, case-insensitively, the way a
// person names a speaker - and the lookup target itself uses, factored out
// so join and delegate can resolve a second room name against a topology
// already read rather than asking for it again.
func memberByRoom(topology *sonos.Topology, room string) (sonos.Member, sonos.Group, error) {
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			if strings.EqualFold(member.ZoneName, room) {
				return member, group, nil
			}
		}
	}
	return sonos.Member{}, sonos.Group{}, fmt.Errorf("no room named %q; have: %s", room, strings.Join(roomNames(topology), ", "))
}

// roomNames lists every visible player's ZoneName, sorted, for an error
// message a person can act on.
func roomNames(topology *sonos.Topology) []string {
	names := make([]string, 0, len(topology.Players()))
	for _, player := range topology.Players() {
		names = append(names, player.ZoneName)
	}
	sort.Strings(names)
	return names
}

// transportCommand runs one of the argument-free AVTransport writes on the
// target's coordinator and prints the transport state it left behind.
func transportCommand(ctx context.Context, command, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	label := player.group.Name()

	var act func(context.Context) error
	switch command {
	case "play":
		act = coordinator.Play
	case "pause":
		act = coordinator.Pause
	case "stop":
		act = coordinator.Stop
	case "next":
		act = coordinator.Next
	case "prev":
		act = coordinator.Previous
	}
	if err := act(ctx); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}

	transport, err := coordinator.TransportInfo(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: %s\n", label, transport.State)
	return nil
}

// seekCommand parses the two shapes a target can take - a clock for
// REL_TIME, or "track N" for TRACK_NR - and seeks the target's coordinator.
func seekCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	if len(args) == 0 {
		return fmt.Errorf(`seek needs a target, e.g. "1:23" or "track 4"`)
	}

	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	label := player.group.Name()

	if args[0] == "track" {
		if len(args) != 2 {
			return fmt.Errorf(`seek track needs one number, e.g. "seek track 4"`)
		}
		n, err := strconv.Atoi(args[1])
		if err != nil {
			return fmt.Errorf("seek track: %q is not a number", args[1])
		}
		if err := coordinator.SeekTrack(ctx, n); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: seek track %d\n", label, n)
		return nil
	}

	d, err := parseClock(args[0])
	if err != nil {
		return fmt.Errorf("seek: %w", err)
	}
	if err := coordinator.SeekTime(ctx, d); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: seek %s\n", label, args[0])
	return nil
}

// parseClock parses "MM:SS" or "H:MM:SS" - the short form covers anything
// under an hour, which is most of what gets seeked to by hand.
func parseClock(value string) (time.Duration, error) {
	fields := strings.Split(value, ":")
	var parts []int
	for _, field := range fields {
		n, err := strconv.Atoi(field)
		if err != nil {
			return 0, fmt.Errorf("%q is not \"MM:SS\" or \"H:MM:SS\"", value)
		}
		parts = append(parts, n)
	}
	switch len(parts) {
	case 2:
		return time.Duration(parts[0])*time.Minute + time.Duration(parts[1])*time.Second, nil
	case 3:
		return time.Duration(parts[0])*time.Hour + time.Duration(parts[1])*time.Minute + time.Duration(parts[2])*time.Second, nil
	default:
		return 0, fmt.Errorf("%q is not \"MM:SS\" or \"H:MM:SS\"", value)
	}
}

// playModeCommand shows or sets the target's shuffle and repeat state.
func playModeCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	label := player.group.Name()

	if len(args) == 0 {
		settings, err := coordinator.TransportSettings(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: %s (shuffle %s, repeat %s)\n", label, settings.PlayMode,
			onOff(settings.PlayMode.Shuffle()), settings.PlayMode.Repeat())
		return nil
	}

	switch args[0] {
	case "shuffle":
		if len(args) != 2 {
			return fmt.Errorf(`playmode shuffle needs "on" or "off"`)
		}
		on, err := parseOnOff(args[1])
		if err != nil {
			return fmt.Errorf("playmode shuffle: %w", err)
		}
		if err := coordinator.SetShuffle(ctx, on); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: shuffle %s\n", label, onOff(on))
		return nil
	case "repeat":
		if len(args) != 2 {
			return fmt.Errorf(`playmode repeat needs "off", "all" or "one"`)
		}
		repeat, err := parseRepeat(args[1])
		if err != nil {
			return fmt.Errorf("playmode repeat: %w", err)
		}
		if err := coordinator.SetRepeat(ctx, repeat); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: repeat %s\n", label, args[1])
		return nil
	}

	if len(args) != 1 {
		return fmt.Errorf(`playmode takes at most one argument, e.g. "playmode SHUFFLE"`)
	}
	mode := sonos.PlayMode(strings.ToUpper(args[0]))
	if !validPlayMode(mode) {
		return fmt.Errorf("playmode: %q is not a play mode", args[0])
	}
	if err := coordinator.SetPlayMode(ctx, mode); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: %s\n", label, mode)
	return nil
}

// playModes is every value PlayMode can validly hold, checked against before
// a typo is sent to the player as a mode it has never heard of.
var playModes = []sonos.PlayMode{
	sonos.PlayModeNormal, sonos.PlayModeRepeatAll, sonos.PlayModeRepeatOne,
	sonos.PlayModeShuffleNoRepeat, sonos.PlayModeShuffle, sonos.PlayModeShuffleRepeatOne,
}

func validPlayMode(mode sonos.PlayMode) bool {
	return slices.Contains(playModes, mode)
}

func parseRepeat(value string) (sonos.RepeatMode, error) {
	switch value {
	case "off":
		return sonos.RepeatOff, nil
	case "all":
		return sonos.RepeatAll, nil
	case "one":
		return sonos.RepeatOne, nil
	default:
		return "", fmt.Errorf("%q is not off, all or one", value)
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func parseOnOff(value string) (bool, error) {
	switch value {
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("%q is not on or off", value)
	}
}

// parseDelta reports whether value is a signed adjustment ("+N" or "-N")
// rather than an absolute level, and by how much.
func parseDelta(value string) (int, bool) {
	if len(value) < 2 || (value[0] != '+' && value[0] != '-') {
		return 0, false
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	return n, true
}

// volumeCommand shows or sets the target's own volume - the room's, not its
// group's, since RenderingControl is a per-player service.
func volumeCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	client := player.client
	label := player.member.ZoneName

	if len(args) == 0 {
		volume, err := client.Volume(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: volume %d\n", label, volume)
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("volume takes at most one argument")
	}

	if delta, ok := parseDelta(args[0]); ok {
		before, err := client.Volume(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		after, err := client.SetRelativeVolume(ctx, delta)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: volume %d -> %d\n", label, before, after)
		return nil
	}

	volume, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("volume: %q is not a number", args[0])
	}
	before, err := client.Volume(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if err := client.SetVolume(ctx, volume); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	after, err := client.Volume(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: volume %d -> %d\n", label, before, after)
	return nil
}

// groupVolumeCommand is volumeCommand's counterpart for the whole group: it
// routes to the coordinator, since only the coordinator can move a group's
// volume at all.
func groupVolumeCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	label := player.group.Name()

	if len(args) == 0 {
		volume, err := coordinator.GroupVolume(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: group volume %d\n", label, volume)
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("groupvolume takes at most one argument")
	}

	if delta, ok := parseDelta(args[0]); ok {
		before, err := coordinator.GroupVolume(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		after, err := coordinator.SetRelativeGroupVolume(ctx, delta)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: group volume %d -> %d\n", label, before, after)
		return nil
	}

	volume, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("groupvolume: %q is not a number", args[0])
	}
	before, err := coordinator.GroupVolume(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if err := coordinator.SetGroupVolume(ctx, volume); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	after, err := coordinator.GroupVolume(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: group volume %d -> %d\n", label, before, after)
	return nil
}

// muteCommand shows or sets the target's own mute state.
func muteCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	client := player.client
	label := player.member.ZoneName

	if len(args) == 0 {
		muted, err := client.Muted(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: mute %s\n", label, onOff(muted))
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("mute takes at most one argument")
	}

	muted, err := resolveToggle(args[0], func() (bool, error) { return client.Muted(ctx) })
	if err != nil {
		return fmt.Errorf("mute: %w", err)
	}
	if err := client.SetMute(ctx, muted); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: mute %s\n", label, onOff(muted))
	return nil
}

// groupMuteCommand is muteCommand's counterpart for the whole group.
func groupMuteCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	label := player.group.Name()

	if len(args) == 0 {
		muted, err := coordinator.GroupMuted(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Printf("%s: group mute %s\n", label, onOff(muted))
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("groupmute takes at most one argument")
	}

	muted, err := resolveToggle(args[0], func() (bool, error) { return coordinator.GroupMuted(ctx) })
	if err != nil {
		return fmt.Errorf("groupmute: %w", err)
	}
	if err := coordinator.SetGroupMute(ctx, muted); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Printf("%s: group mute %s\n", label, onOff(muted))
	return nil
}

// resolveToggle turns "on", "off" or "toggle" into the mute state to set,
// asking current only when the caller said "toggle" - it is the one case
// that needs a read before the write.
func resolveToggle(value string, current func() (bool, error)) (bool, error) {
	switch value {
	case "on":
		return true, nil
	case "off":
		return false, nil
	case "toggle":
		now, err := current()
		if err != nil {
			return false, err
		}
		return !now, nil
	default:
		return false, fmt.Errorf("%q is not on, off or toggle", value)
	}
}

// joinCommand makes the target player join whatever group the named room is
// currently in. Resolving the room through JoinGroupOf rather than a bare
// RINCON is what lets a member's name still land the join on its coordinator.
func joinCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	if len(args) != 1 {
		return fmt.Errorf(`join needs one room, e.g. "join Kitchen"`)
	}
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	other, _, err := memberByRoom(player.topology, args[0])
	if err != nil {
		return err
	}
	if err := player.client.JoinGroupOf(ctx, sonos.New(other.Address)); err != nil {
		return fmt.Errorf("%s: %w", player.member.ZoneName, err)
	}
	fmt.Printf("%s: joined %s\n", player.member.ZoneName, other.ZoneName)
	return printGroupingFrom(ctx, player.client)
}

// leaveCommand makes the target player stand alone in a group of its own.
func leaveCommand(ctx context.Context, room, host string, timeout time.Duration) error {
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	standalone, err := player.client.Leave(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.member.ZoneName, err)
	}
	topology, err := player.client.Topology(ctx)
	if err != nil {
		return err
	}
	if standalone.DelegatedCoordinator != "" {
		fmt.Printf("%s: left, handed coordination to %s\n",
			player.member.ZoneName, roomFor(topology, standalone.DelegatedCoordinator))
	} else {
		fmt.Printf("%s: left\n", player.member.ZoneName)
	}
	printGrouping(topology)
	return nil
}

// delegateCommand hands the target's role as its group's coordinator to the
// named room, which must already be in the same group. RejoinGroup is always
// true here: handing over the role without leaving is what "delegate" means -
// a caller wanting the target out of the group too should use leave instead.
func delegateCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	if len(args) != 1 {
		return fmt.Errorf(`delegate needs one room already in the group, e.g. "delegate Lounge"`)
	}
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	other, _, err := memberByRoom(player.topology, args[0])
	if err != nil {
		return err
	}
	if err := player.client.DelegateCoordination(ctx, other.ID, true); err != nil {
		return fmt.Errorf("%s: %w", player.member.ZoneName, err)
	}
	fmt.Printf("%s: handed coordination to %s\n", player.member.ZoneName, other.ZoneName)
	return printGroupingFrom(ctx, player.client)
}

// playLibraryCommand plays the named favourite or playlist on the target's
// coordinator - the same player transportCommand and the rest of the control
// commands resolve to. objectID says which list (FavouritesObjectID or
// PlaylistsObjectID) to look the name up in; label is what error messages and
// the usage text call it.
func playLibraryCommand(ctx context.Context, args []string, room, host string, timeout time.Duration, objectID, label string) error {
	if len(args) != 1 {
		return fmt.Errorf("%s needs one name, e.g. %q", label, label+` "Dinner Party"`)
	}
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	items, err := player.client.Browse(ctx, objectID)
	if err != nil {
		return err
	}
	item, err := itemByTitle(items, args[0])
	if err != nil {
		return err
	}
	coordinator, err := player.client.Coordinator(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	if err := coordinator.PlayItem(ctx, item, player.group.Coordinator); err != nil {
		return fmt.Errorf("%s: %w", player.group.Name(), err)
	}
	fmt.Printf("%s: playing %s %q\n", player.group.Name(), label, item.Title)
	return nil
}

// itemByTitle finds an item by exact title, the way a person names a
// favourite or playlist rather than by its Sonos ObjectID.
func itemByTitle(items []sonos.Item, title string) (sonos.Item, error) {
	for _, item := range items {
		if item.Title == title {
			return item, nil
		}
	}
	return sonos.Item{}, fmt.Errorf("no %q in the list", title)
}

// renameCommand changes the target player's room name and prints what it was
// renamed from and to.
func renameCommand(ctx context.Context, args []string, room, host string, timeout time.Duration) error {
	if len(args) != 1 {
		return fmt.Errorf(`rename needs one name, e.g. "rename Snug"`)
	}
	player, err := target(ctx, room, host, timeout)
	if err != nil {
		return err
	}
	oldName := player.member.ZoneName
	if err := player.client.Rename(ctx, args[0]); err != nil {
		return fmt.Errorf("%s: %w", oldName, err)
	}
	fmt.Printf("%s: renamed to %s\n", oldName, args[0])
	return nil
}

// printGroupingFrom reads the topology back from client and prints it - the
// grouping a join, leave or delegate left behind, visible without a separate
// "topology" call.
func printGroupingFrom(ctx context.Context, client *sonos.Client) error {
	topology, err := client.Topology(ctx)
	if err != nil {
		return err
	}
	printGrouping(topology)
	return nil
}

// printGrouping prints one line per group: its name, and the rooms in it.
func printGrouping(topology *sonos.Topology) {
	groups := topology.Groups
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name() < groups[j].Name() })
	for _, group := range groups {
		members := group.VisibleMembers()
		names := make([]string, 0, len(members))
		for _, member := range members {
			names = append(names, member.ZoneName)
		}
		fmt.Printf("%s: %s\n", group.Name(), strings.Join(names, ", "))
	}
}

// roomFor is the room name for a RINCON, falling back to the RINCON itself
// if the topology just read no longer names it - which would only happen if
// a player vanished in the moment between the two calls.
func roomFor(topology *sonos.Topology, id string) string {
	for _, player := range topology.Players() {
		if player.ID == id {
			return player.ZoneName
		}
	}
	return id
}

// describeEvent picks out what changed. Players send only what moved, so an
// event usually holds one or two fields worth printing.
func describeEvent(event *sonos.Event) string {
	var parts []string
	if state, ok := event.TransportState(); ok {
		parts = append(parts, string(state))
	}
	if metadata, ok := event.TrackMetadata(); ok {
		switch {
		case metadata.StreamContent != "":
			parts = append(parts, metadata.StreamContent)
		case metadata.Artist != "":
			parts = append(parts, metadata.Artist+" - "+metadata.Title)
		case metadata.Title != "":
			parts = append(parts, metadata.Title)
		}
	}
	if volume, ok := event.Volume(); ok {
		parts = append(parts, "volume "+strconv.Itoa(volume))
	}
	if muted, ok := event.Muted(); ok && muted {
		parts = append(parts, "muted")
	}
	if topology, ok := event.Topology(); ok {
		names := make([]string, 0, len(topology.Groups))
		for _, group := range topology.Groups {
			names = append(names, group.Name())
		}
		sort.Strings(names)
		parts = append(parts, "groups: "+strings.Join(names, ", "))
	}
	if len(parts) == 0 {
		// Nothing recognised: name the fields that changed, which is how
		// anything still unhandled gets noticed.
		keys := make([]string, 0, len(event.Values))
		for key := range event.Values {
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			for key := range event.Properties {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		return strings.Join(keys, " ")
	}
	return strings.Join(parts, "  ")
}

// serviceName shortens a service type for display, e.g. "AVTransport".
func serviceName(service sonos.Service) string {
	fields := strings.Split(service.Type, ":")
	if len(fields) < 4 {
		return service.Type
	}
	return fields[3]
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
