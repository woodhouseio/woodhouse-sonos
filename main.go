// Command woodhouse-sonos is a woodhouse bridge for Sonos players.
//
// It finds players on the local network over SSDP and multicast zone group
// topology, and publishes each visible one as a woodhouse device. Grouping is
// exposed as an attribute on each player rather than as a device of its own -
// see PLAN.md's Phase 4 notes and player/device.go's package comment.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/jimjibone/wh/v2/shared/stores"
	"github.com/urfave/cli/v2"
	"github.com/woodhouseio/woodhouse-sonos/player"
)

// version is set at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

// defaultClientID is the bridge ID used when neither --id nor
// WOODHOUSE_CLIENT_ID is set.
const defaultClientID = "sonos"

// Fixed ports, so a host firewall that only opens declared ports lets the
// players' traffic back in. These must match permissions.ports in
// woodhouse-client.json.
const (
	// eventCallbackPort is the TCP port players send UPnP event NOTIFYs to.
	eventCallbackPort = 3500
	// ssdpSearchPort is the UDP port SSDP searches are sent from, which is
	// where players unicast their replies.
	ssdpSearchPort = 1901
)

// Settings are the user-configurable options, matching config_schema in
// woodhouse-client.json. An installed bridge gets them as JSON in
// WOODHOUSE_CLIENT_CONFIG; a command-line flag that is set wins over it.
type Settings struct {
	Seed  []string `json:"seed"`
	Debug bool     `json:"debug"`
}

// settings resolves the settings: built-in defaults, then
// WOODHOUSE_CLIENT_CONFIG, then flags that were set explicitly.
func settings(c *cli.Context) (Settings, error) {
	var s Settings
	if _, err := clients.DecodeEnvConfig(&s); err != nil {
		return Settings{}, err
	}
	if c.IsSet("seed") {
		s.Seed = c.StringSlice("seed")
	}
	if c.IsSet("debug") {
		s.Debug = c.Bool("debug")
	}
	return s, nil
}

// clientConfig builds the client config from flags, then the installer's
// environment variables. Store is left for the caller.
func clientConfig(c *cli.Context) (clients.ClientConfig, error) {
	cfg := clients.ClientConfig{
		ServerAddr:        c.String("addr"),
		ClientID:          c.String("id"),
		ClientName:        "Sonos Bridge",
		ClientDescription: "Bridge for integrating Sonos players with Woodhouse",
		ClientVersion:     version,
	}
	clients.FromEnv(&cfg)
	if cfg.ServerAddr == "" {
		return cfg, errors.New("--addr or WOODHOUSE_CORE_ADDR is required")
	}
	if cfg.ClientID == "" {
		cfg.ClientID = defaultClientID
	}
	return cfg, nil
}

func main() {
	app := &cli.App{
		Name:   "woodhouse-sonos",
		Usage:  "Bridge Sonos players into woodhouse",
		Flags:  flags(),
		Action: run,
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatalln(err)
	}
}

// flags returns the command-line flags. Defaults for --addr and --id are
// applied in clientConfig so that they cannot override the environment.
func flags() []cli.Flag {
	return []cli.Flag{
		&cli.PathFlag{
			Name:     "store",
			Usage:    "path to the config storage location",
			Required: true,
		},
		&cli.StringFlag{
			Name:  "addr",
			Usage: "woodhouse-core server address (host:port or unix:///path); default $WOODHOUSE_CORE_ADDR",
		},
		&cli.StringFlag{
			Name:  "id",
			Usage: "bridge ID; default $WOODHOUSE_CLIENT_ID, else \"sonos\"",
		},
		&cli.BoolFlag{
			Name:    "debug",
			Aliases: []string{"v"},
			Usage:   "enable debug logging",
		},
		&cli.StringSliceFlag{
			Name:  "seed",
			Usage: "player address to start from, when multicast discovery is unreliable (repeatable)",
		},
	}
}

func run(args *cli.Context) error {
	set, err := settings(args)
	if err != nil {
		return err
	}
	cfg, err := clientConfig(args)
	if err != nil {
		return err
	}

	if set.Debug {
		log.SetOptions(log.WithMinLevel(log.DebugLevel))
	} else {
		log.SetOptions(log.WithMinLevel(log.InfoLevel))
	}

	store := stores.NewFSStore(args.Path("store"))
	cfg.Store = store
	bridge := bridges.NewBridge(bridges.BridgeConfig{ClientConfig: cfg})

	// The household outlives any one connection to the core, so it runs
	// against a context cancelled by the signal rather than by the bridge's
	// own loop.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	manager := player.NewManager(bridge, store, set.Seed, eventCallbackPort, ssdpSearchPort)
	go manager.Run(ctx)

	go func() {
		<-ctx.Done()
		bridge.Stop()
	}()

	log.Infof("woodhouse-sonos %s starting", version)
	return bridge.Run()
}
