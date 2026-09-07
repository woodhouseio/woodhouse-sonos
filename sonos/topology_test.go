package sonos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// topologyXML is the shape GetZoneGroupState returns, with the four cases that
// matter: a lone player, a stereo pair, a home theatre with satellites, and a
// player the household has lost track of.
const topologyXML = `<ZoneGroupState>
  <ZoneGroups>
    <ZoneGroup Coordinator="RINCON_000ABBCCDDEE01400" ID="RINCON_000ABBCCDDEE01400:123">
      <ZoneGroupMember UUID="RINCON_000ABBCCDDEE01400" Location="http://192.0.2.10:1400/xml/device_description.xml" ZoneName="Kitchen" Icon="x-rincon-roomicon:kitchen" SoftwareVersion="86.8-78270" BootSeq="230" MoreInfo=""/>
    </ZoneGroup>
    <ZoneGroup Coordinator="RINCON_000A11111111101400" ID="RINCON_000A11111111101400:456">
      <ZoneGroupMember UUID="RINCON_000A11111111101400" Location="http://192.0.2.11:1400/xml/device_description.xml" ZoneName="Lounge" SoftwareVersion="86.8-78270" BootSeq="12" ChannelMapSet="RINCON_000A11111111101400:LF,LF;RINCON_000A22222222201400:RF,RF"/>
      <ZoneGroupMember UUID="RINCON_000A22222222201400" Location="http://192.0.2.12:1400/xml/device_description.xml" ZoneName="Lounge" Invisible="1" SoftwareVersion="86.8-78270" BootSeq="9"/>
      <ZoneGroupMember UUID="RINCON_000A33333333301400" Location="http://192.0.2.13:1400/xml/device_description.xml" ZoneName="Bedroom" SoftwareVersion="96.0-79160" BootSeq="242" MoreInfo="RawBattPct:94,BattPct:100,BattChg:CHARGING,BattTmp:35"/>
    </ZoneGroup>
    <ZoneGroup Coordinator="RINCON_000A44444444401400" ID="RINCON_000A44444444401400:789">
      <ZoneGroupMember UUID="RINCON_000A44444444401400" Location="http://192.0.2.14:1400/xml/device_description.xml" ZoneName="Snug" SoftwareVersion="86.8-78270" BootSeq="4" HTSatChanMapSet="RINCON_000A44444444401400:LF,RF;RINCON_000A55555555501400:SW">
        <Satellite UUID="RINCON_000A55555555501400" Location="http://192.0.2.15:1400/xml/device_description.xml" ZoneName="Snug" Invisible="1" SoftwareVersion="86.8-78270" BootSeq="4"/>
      </ZoneGroupMember>
    </ZoneGroup>
  </ZoneGroups>
  <VanishedDevices>
    <Device UUID="RINCON_000A66666666601400" ZoneName="Study" Reason="powered off"/>
  </VanishedDevices>
</ZoneGroupState>`

func TestParseTopology(t *testing.T) {
	topology, err := parseTopology([]byte(topologyXML))
	if err != nil {
		t.Fatalf("parseTopology: %v", err)
	}
	if len(topology.Groups) != 3 {
		t.Fatalf("groups = %d, want 3", len(topology.Groups))
	}

	kitchen := topology.Groups[0]
	if kitchen.Coordinator != "RINCON_000ABBCCDDEE01400" {
		t.Errorf("coordinator = %q", kitchen.Coordinator)
	}
	// A player on its own still coordinates a group, and should read as
	// just its room name.
	if kitchen.Name() != "Kitchen" {
		t.Errorf("Name() = %q, want Kitchen", kitchen.Name())
	}
	if kitchen.CoordinatorMember().Address != "192.0.2.10:1400" {
		t.Errorf("address = %q", kitchen.CoordinatorMember().Address)
	}

	// Lounge is a stereo pair with the Bedroom joined to it: three members,
	// but only two rooms.
	lounge := topology.Groups[1]
	if got := len(lounge.Members); got != 3 {
		t.Errorf("lounge members = %d, want 3", got)
	}
	if got := len(lounge.VisibleMembers()); got != 2 {
		t.Errorf("lounge visible members = %d, want 2", got)
	}
	if lounge.Name() != "Lounge + 1" {
		t.Errorf("Name() = %q, want \"Lounge + 1\"", lounge.Name())
	}
	if lounge.Members[1].Invisible != true {
		t.Error("the right half of a stereo pair must be invisible")
	}
	if !strings.Contains(lounge.Members[0].ChannelMapSet, "RF,RF") {
		t.Errorf("ChannelMapSet = %q", lounge.Members[0].ChannelMapSet)
	}
}

// A bonded satellite is listed inside its player and is not a room of its own.
func TestParseTopologySatellites(t *testing.T) {
	topology, err := parseTopology([]byte(topologyXML))
	if err != nil {
		t.Fatalf("parseTopology: %v", err)
	}
	snug := topology.Groups[2].CoordinatorMember()
	if len(snug.Satellites) != 1 {
		t.Fatalf("satellites = %d, want 1", len(snug.Satellites))
	}
	satellite := snug.Satellites[0]
	if satellite.ID != "RINCON_000A55555555501400" || !satellite.Invisible {
		t.Errorf("satellite = %+v", satellite)
	}
}

// Every player the household knows about must survive being switched off, or
// a bridge would drop the device the moment someone unplugs a speaker.
func TestParseTopologyVanished(t *testing.T) {
	topology, err := parseTopology([]byte(topologyXML))
	if err != nil {
		t.Fatalf("parseTopology: %v", err)
	}
	if len(topology.Vanished) != 1 {
		t.Fatalf("vanished = %d, want 1", len(topology.Vanished))
	}
	if topology.Vanished[0].ZoneName != "Study" || topology.Vanished[0].Reason != "powered off" {
		t.Errorf("vanished = %+v", topology.Vanished[0])
	}
}

func TestTopologyPlayersAndGroupOf(t *testing.T) {
	topology, err := parseTopology([]byte(topologyXML))
	if err != nil {
		t.Fatalf("parseTopology: %v", err)
	}
	// Kitchen, Lounge, Bedroom, Snug - not the pair's other half, and not
	// the satellite.
	if got := len(topology.Players()); got != 4 {
		t.Errorf("players = %d, want 4", got)
	}
	group, ok := topology.GroupOf("RINCON_000A33333333301400")
	if !ok {
		t.Fatal("GroupOf: bedroom not found")
	}
	// Control has to go to the coordinator, so a member must be able to
	// name it.
	if group.Coordinator != "RINCON_000A11111111101400" {
		t.Errorf("coordinator = %q", group.Coordinator)
	}
	if _, ok := topology.GroupOf("RINCON_NOTHERE01400"); ok {
		t.Error("GroupOf: want miss for an unknown player")
	}
}

func TestParseBattery(t *testing.T) {
	battery := parseBattery("RawBattPct:94,BattPct:100,BattChg:CHARGING,BattTmp:35")
	if battery == nil {
		t.Fatal("parseBattery: nil")
	}
	if battery.Percent != 100 || !battery.Charging || battery.Temperature != 35 {
		t.Errorf("battery = %+v", battery)
	}
	if parseBattery("") != nil {
		t.Error("a player on mains power has no battery")
	}
	if parseBattery("SomethingElse:1") != nil {
		t.Error("MoreInfo without a charge level is not a battery")
	}
	discharging := parseBattery("BattPct:62,BattChg:NOT_CHARGING,BattTmp:22")
	if discharging.Charging || discharging.State != "NOT_CHARGING" {
		t.Errorf("battery = %+v", discharging)
	}
}

// soapResponse wraps a body the way a player does, with the topology escaped
// inside it.
func soapResponse(state string) string {
	var escaped strings.Builder
	for _, r := range state {
		switch r {
		case '<':
			escaped.WriteString("&lt;")
		case '>':
			escaped.WriteString("&gt;")
		case '&':
			escaped.WriteString("&amp;")
		case '"':
			escaped.WriteString("&quot;")
		default:
			escaped.WriteRune(r)
		}
	}
	return `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
		`<s:Body><u:GetZoneGroupStateResponse xmlns:u="urn:schemas-upnp-org:service:ZoneGroupTopology:1">` +
		`<ZoneGroupState>` + escaped.String() + `</ZoneGroupState>` +
		`</u:GetZoneGroupStateResponse></s:Body></s:Envelope>`
}

func TestClientTopology(t *testing.T) {
	var gotAction, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ZoneGroupTopology.ControlPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAction = r.Header.Get("SOAPACTION")
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "text/xml")
		w.Write([]byte(soapResponse(topologyXML)))
	}))
	defer server.Close()

	client := New(strings.TrimPrefix(server.URL, "http://"))
	topology, err := client.Topology(context.Background())
	if err != nil {
		t.Fatalf("Topology: %v", err)
	}
	// The action header is what UPnP routes on; a missing or unquoted one
	// gets a 400 from the player.
	want := `"urn:schemas-upnp-org:service:ZoneGroupTopology:1#GetZoneGroupState"`
	if gotAction != want {
		t.Errorf("SOAPACTION = %q, want %q", gotAction, want)
	}
	if !strings.Contains(gotBody, "<u:GetZoneGroupState xmlns:u=") {
		t.Errorf("request body = %q", gotBody)
	}
	if len(topology.Groups) != 3 {
		t.Errorf("groups = %d, want 3", len(topology.Groups))
	}
}

// A player reports errors as a SOAP fault with HTTP 500, so the code has to
// come out of the body rather than the status.
func TestClientFault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
			`<s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>` +
			`<detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>401</errorCode></UPnPError>` +
			`</detail></s:Fault></s:Body></s:Envelope>`))
	}))
	defer server.Close()

	client := New(strings.TrimPrefix(server.URL, "http://"))
	_, err := client.Topology(context.Background())
	fault, ok := err.(*Fault)
	if !ok {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 401 || fault.Action != "GetZoneGroupState" {
		t.Errorf("fault = %+v", fault)
	}
}

func TestNewAddsControlPort(t *testing.T) {
	if got := New("192.0.2.10").Address; got != "192.0.2.10:1400" {
		t.Errorf("Address = %q", got)
	}
	if got := New("192.0.2.10:5000").Address; got != "192.0.2.10:5000" {
		t.Errorf("Address = %q", got)
	}
}
