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

	"github.com/jimjibone/woodhouse-sonos/discovery"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

const usage = `usage: sonosctl [flags] [command [args]]

Commands:
  discover               find Sonos players on the network (default)
  describe <host>        describe the player at an address, without multicast
  topology               show the household's players and how they are grouped
  state                  what every group is playing, and how loud
  watch                  subscribe to every player and print changes as they happen

  play|pause|stop|next|prev       control the named player's group
  seek <target>                   "1:23", "0:01:23" or "track 4"
  playmode [mode]                 NORMAL, REPEAT_ALL, REPEAT_ONE, SHUFFLE_NOREPEAT,
                                   SHUFFLE, SHUFFLE_REPEAT_ONE, "shuffle on|off" or
                                   "repeat off|all|one"; no argument prints it
  volume [N|+N|-N]                the named room's own volume; no argument prints it
  groupvolume [N|+N|-N]           the same for the whole group
  mute [on|off|toggle]            the named room's own mute; no argument prints it
  groupmute [on|off|toggle]       the same for the whole group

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

// resolvedTarget is the player a control command settled on: the client to
// call, the member entry that named it, and the group it currently belongs
// to. The group is what "Kitchen + 1" style output comes from, and it costs
// nothing extra since finding the player already means reading the topology.
type resolvedTarget struct {
	client *sonos.Client
	member sonos.Member
	group  sonos.Group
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

	var matchAddress string
	if room == "" {
		if host == "" {
			return nil, fmt.Errorf("control commands need -room or -host; rooms: %s",
				strings.Join(roomNames(topology), ", "))
		}
		matchAddress = sonos.New(host).Address
	}
	for _, group := range topology.Groups {
		for _, member := range group.Members {
			switch {
			case room != "" && strings.EqualFold(member.ZoneName, room):
			case room == "" && member.Address == matchAddress:
			default:
				continue
			}
			return &resolvedTarget{client: sonos.New(member.Address), member: member, group: group}, nil
		}
	}
	if room != "" {
		return nil, fmt.Errorf("no room named %q; have: %s", room, strings.Join(roomNames(topology), ", "))
	}
	return nil, fmt.Errorf("%s answered but is not in its own household's topology", host)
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
