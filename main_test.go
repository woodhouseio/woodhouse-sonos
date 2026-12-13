package main

import (
	"reflect"
	"testing"

	"github.com/urfave/cli/v2"
)

// runApp runs the real flag set in-process and calls fn from the action.
func runApp(t *testing.T, args []string, fn func(c *cli.Context) error) {
	t.Helper()
	app := &cli.App{Flags: flags(), Action: fn}
	if err := app.Run(append([]string{"woodhouse-sonos", "--store", "/tmp/unused"}, args...)); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsPrecedence(t *testing.T) {
	const env = `{"seed":["192.0.2.10","192.0.2.11"],"debug":true}`
	tests := []struct {
		name string
		env  string
		args []string
		want Settings
	}{
		{"defaults", "", nil, Settings{}},
		{"env", env, nil, Settings{Seed: []string{"192.0.2.10", "192.0.2.11"}, Debug: true}},
		{"flag over env", env, []string{"--seed", "192.0.2.20", "--debug=false"},
			Settings{Seed: []string{"192.0.2.20"}, Debug: false}},
		{"flag only", "", []string{"--seed", "192.0.2.20", "-v"},
			Settings{Seed: []string{"192.0.2.20"}, Debug: true}},
		{"partial flag keeps env for the rest", env, []string{"--debug=false"},
			Settings{Seed: []string{"192.0.2.10", "192.0.2.11"}, Debug: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WOODHOUSE_CLIENT_CONFIG", tt.env)
			runApp(t, tt.args, func(c *cli.Context) error {
				got, err := settings(c)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("got %+v, want %+v", got, tt.want)
				}
				return nil
			})
		})
	}
}

func TestSettingsBadEnv(t *testing.T) {
	t.Setenv("WOODHOUSE_CLIENT_CONFIG", `{"debug":"yes"}`)
	runApp(t, nil, func(c *cli.Context) error {
		if _, err := settings(c); err == nil {
			t.Error("want error for wrong type")
		}
		return nil
	})
}

func TestClientConfig(t *testing.T) {
	clear := func(t *testing.T) {
		t.Setenv("WOODHOUSE_CORE_ADDR", "")
		t.Setenv("WOODHOUSE_CLIENT_ID", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN", "")
	}

	t.Run("addr required", func(t *testing.T) {
		clear(t)
		runApp(t, nil, func(c *cli.Context) error {
			if _, err := clientConfig(c); err == nil {
				t.Error("want error without addr")
			}
			return nil
		})
	})
	t.Run("defaults", func(t *testing.T) {
		clear(t)
		runApp(t, []string{"--addr", "192.0.2.1:4000"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "sonos" || cfg.ClientVersion != version {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "sonos-env")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "/run/woodhouse/token")
		runApp(t, nil, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "unix:///run/woodhouse/core.sock" || cfg.ClientID != "sonos-env" || cfg.PairTokenFile != "/run/woodhouse/token" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("flag over env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "sonos-env")
		runApp(t, []string{"--addr", "192.0.2.1:4000", "--id", "flag-id"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "flag-id" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
}
