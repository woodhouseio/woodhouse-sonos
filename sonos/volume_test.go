package sonos

import (
	"context"
	"testing"
)

func TestSetVolumeSendsAction(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{"SetVolume": ""}, nil)
	if err := client.SetVolume(context.Background(), 30); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"DesiredVolume", "30"})
}

// A value out of range is clamped rather than sent as-is and left for the
// player to reject with 402.
func TestSetVolumeClampsHigh(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{"SetVolume": ""}, nil)
	if err := client.SetVolume(context.Background(), 500); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"DesiredVolume", "100"})
}

func TestSetVolumeClampsLow(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{"SetVolume": ""}, nil)
	if err := client.SetVolume(context.Background(), -20); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"DesiredVolume", "0"})
}

func TestSetRelativeVolumeReturnsNewVolume(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{
		"SetRelativeVolume": "<NewVolume>42</NewVolume>",
	}, nil)
	got, err := client.SetRelativeVolume(context.Background(), 12)
	if err != nil {
		t.Fatalf("SetRelativeVolume: %v", err)
	}
	if got != 42 {
		t.Errorf("SetRelativeVolume = %d, want 42", got)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"Adjustment", "12"})
}

func TestSetMuteSendsAction(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{"SetMute": ""}, nil)
	if err := client.SetMute(context.Background(), true); err != nil {
		t.Fatalf("SetMute: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"DesiredMute", "1"})
}

func TestSetMuteOffSendsZero(t *testing.T) {
	client, calls := actionServer(t, RenderingControl, map[string]string{"SetMute": ""}, nil)
	if err := client.SetMute(context.Background(), false); err != nil {
		t.Fatalf("SetMute: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Channel", "Master"}, Arg{"DesiredMute", "0"})
}

// Group volume takes no Channel argument - there is no per-channel concept
// at the group level - and must be clamped the same as SetVolume.
func TestSetGroupVolumeSendsAction(t *testing.T) {
	client, calls := actionServer(t, GroupRenderingControl, map[string]string{"SetGroupVolume": ""}, nil)
	if err := client.SetGroupVolume(context.Background(), 500); err != nil {
		t.Fatalf("SetGroupVolume: %v", err)
	}
	call := (*calls)[0]
	if call.path != GroupRenderingControl.ControlPath {
		t.Errorf("path = %q, want %q (not RenderingControl)", call.path, GroupRenderingControl.ControlPath)
	}
	wantArgs(t, call.args, Arg{"InstanceID", "0"}, Arg{"DesiredVolume", "100"})
}

func TestSetRelativeGroupVolumeReturnsNewVolume(t *testing.T) {
	client, calls := actionServer(t, GroupRenderingControl, map[string]string{
		"SetRelativeGroupVolume": "<NewVolume>55</NewVolume>",
	}, nil)
	got, err := client.SetRelativeGroupVolume(context.Background(), -5)
	if err != nil {
		t.Fatalf("SetRelativeGroupVolume: %v", err)
	}
	if got != 55 {
		t.Errorf("SetRelativeGroupVolume = %d, want 55", got)
	}
	call := (*calls)[0]
	if call.path != GroupRenderingControl.ControlPath {
		t.Errorf("path = %q, want %q (not RenderingControl)", call.path, GroupRenderingControl.ControlPath)
	}
	wantArgs(t, call.args, Arg{"InstanceID", "0"}, Arg{"Adjustment", "-5"})
}

func TestSetGroupMuteSendsAction(t *testing.T) {
	client, calls := actionServer(t, GroupRenderingControl, map[string]string{"SetGroupMute": ""}, nil)
	if err := client.SetGroupMute(context.Background(), true); err != nil {
		t.Fatalf("SetGroupMute: %v", err)
	}
	call := (*calls)[0]
	if call.path != GroupRenderingControl.ControlPath {
		t.Errorf("path = %q, want %q (not RenderingControl)", call.path, GroupRenderingControl.ControlPath)
	}
	wantArgs(t, call.args, Arg{"InstanceID", "0"}, Arg{"DesiredMute", "1"})
}
