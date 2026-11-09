// Command woodhouse-sonos is a woodhouse bridge for Sonos players.
//
// It finds players on the local network over SSDP and multicast zone group
// topology, and publishes each visible one as a woodhouse device. Grouping is
// exposed as an attribute on each player rather than as a device of its own -
// see PLAN.md's Phase 4 notes and player/device.go's package comment.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/jimjibone/wh/v2/shared/stores"
	"github.com/jimjibone/woodhouse-sonos/player"
	"github.com/urfave/cli/v2"
)

const version = "0.1.0"

func main() {
	app := &cli.App{
		Name:  "woodhouse-sonos",
		Usage: "Bridge Sonos players into woodhouse",
		Flags: []cli.Flag{
			&cli.PathFlag{
				Name:     "store",
				Usage:    "path to the config storage location",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "addr",
				Usage:    "woodhouse-core server address (host:port)",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "id",
				Usage: "bridge ID",
				Value: "sonos",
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
		},
		Action: run,
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatalln(err)
	}
}

func run(args *cli.Context) error {
	if args.Bool("debug") {
		log.SetOptions(log.WithMinLevel(log.DebugLevel))
	} else {
		log.SetOptions(log.WithMinLevel(log.InfoLevel))
	}

	store := stores.NewFSStore(args.Path("store"))
	bridge := bridges.NewBridge(bridges.BridgeConfig{
		ClientConfig: clients.ClientConfig{
			Store:             store,
			ServerAddr:        args.String("addr"),
			ClientID:          args.String("id"),
			ClientName:        "Sonos Bridge",
			ClientDescription: "Bridge for integrating Sonos players with Woodhouse",
			ClientVersion:     version,
		},
	})

	// The household outlives any one connection to the core, so it runs
	// against a context cancelled by the signal rather than by the bridge's
	// own loop.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	manager := player.NewManager(bridge, store, args.StringSlice("seed"))
	go manager.Run(ctx)

	go func() {
		<-ctx.Done()
		bridge.Stop()
	}()

	log.Infof("woodhouse-sonos %s starting", version)
	return bridge.Run()
}
