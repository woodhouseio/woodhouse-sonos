package sonos

import (
	"context"
	"errors"
	"testing"
)

func TestZoneAttributesReadsFields(t *testing.T) {
	client, _ := actionServer(t, DeviceProperties, map[string]string{
		"GetZoneAttributes": "<CurrentZoneName>Kitchen</CurrentZoneName>" +
			"<CurrentIcon>x-rincon-roomicon:kitchen</CurrentIcon>" +
			"<CurrentConfiguration>1</CurrentConfiguration>",
	}, nil)
	attrs, err := client.ZoneAttributes(context.Background())
	if err != nil {
		t.Fatalf("ZoneAttributes: %v", err)
	}
	if attrs.Name != "Kitchen" || attrs.Icon != "x-rincon-roomicon:kitchen" || attrs.Configuration != "1" {
		t.Errorf("attrs = %+v", attrs)
	}
}

func TestSetZoneAttributesSendsAction(t *testing.T) {
	client, calls := actionServer(t, DeviceProperties, map[string]string{"SetZoneAttributes": ""}, nil)
	attrs := ZoneAttributes{Name: "Snug", Icon: "x-rincon-roomicon:living", Configuration: "1"}
	if err := client.SetZoneAttributes(context.Background(), attrs); err != nil {
		t.Fatalf("SetZoneAttributes: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"DesiredZoneName", "Snug"},
		Arg{"DesiredIcon", "x-rincon-roomicon:living"},
		Arg{"DesiredConfiguration", "1"})
}

// A rename must carry the icon and configuration through unchanged - writing
// them as empty strings is undocumented and not worth gambling on.
func TestRenamePreservesIconAndConfiguration(t *testing.T) {
	client, calls := actionServer(t, DeviceProperties, map[string]string{
		"GetZoneAttributes": "<CurrentZoneName>Kitchen</CurrentZoneName>" +
			"<CurrentIcon>x-rincon-roomicon:kitchen</CurrentIcon>" +
			"<CurrentConfiguration>1</CurrentConfiguration>",
		"SetZoneAttributes": "",
	}, nil)
	if err := client.Rename(context.Background(), "Snug"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if len(*calls) != 2 || (*calls)[0].action != "GetZoneAttributes" || (*calls)[1].action != "SetZoneAttributes" {
		t.Fatalf("calls = %+v", *calls)
	}
	wantArgs(t, (*calls)[1].args,
		Arg{"DesiredZoneName", "Snug"},
		Arg{"DesiredIcon", "x-rincon-roomicon:kitchen"},
		Arg{"DesiredConfiguration", "1"})
}

// An empty name, or one that is only whitespace, has nothing to rename to and
// must be refused before any request is sent.
func TestRenameRejectsEmptyName(t *testing.T) {
	client, calls := actionServer(t, DeviceProperties, nil, nil)
	if err := client.Rename(context.Background(), "   "); !errors.Is(err, ErrEmptyName) {
		t.Fatalf("Rename(whitespace) err = %v, want ErrEmptyName", err)
	}
	if len(*calls) != 0 {
		t.Errorf("calls = %+v, want none - refused before any network call", *calls)
	}
}

// Renaming a player to the name it already has must not write anything - the
// read is unavoidable, but the write is not.
func TestRenameSameNameIsNoop(t *testing.T) {
	client, calls := actionServer(t, DeviceProperties, map[string]string{
		"GetZoneAttributes": "<CurrentZoneName>Kitchen</CurrentZoneName>" +
			"<CurrentIcon>x-rincon-roomicon:kitchen</CurrentIcon>" +
			"<CurrentConfiguration>1</CurrentConfiguration>",
	}, nil)
	if err := client.Rename(context.Background(), "Kitchen"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if len(*calls) != 1 || (*calls)[0].action != "GetZoneAttributes" {
		t.Fatalf("calls = %+v, want only the read - renaming to the current name must not write", *calls)
	}
}

func TestRenameFaultPropagates(t *testing.T) {
	client, _ := actionServer(t, DeviceProperties, nil, map[string]int{"GetZoneAttributes": 501})
	err := client.Rename(context.Background(), "Snug")
	var fault *Fault
	if !errors.As(err, &fault) {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 501 || fault.Action != "GetZoneAttributes" {
		t.Errorf("fault = %+v", fault)
	}
}
