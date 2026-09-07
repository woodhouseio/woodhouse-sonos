package discovery

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// descriptionXML is the shape a player actually serves, trimmed to the parts
// that are read.
const descriptionXML = `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <device>
    <deviceType>urn:schemas-upnp-org:device:ZonePlayer:1</deviceType>
    <friendlyName>192.0.2.10 - Sonos One SL</friendlyName>
    <manufacturer>Sonos, Inc.</manufacturer>
    <modelNumber>S18</modelNumber>
    <modelName>Sonos One SL</modelName>
    <serialNum>00-0A-BB-CC-DD-EE:A</serialNum>
    <softwareVersion>84.1-60110</softwareVersion>
    <hardwareVersion>1.20.1.6-1.1</hardwareVersion>
    <MACAddress>00:0a:bb:cc:dd:ee</MACAddress>
    <UDN>uuid:RINCON_000ABBCCDDEE01400</UDN>
    <roomName>Kitchen</roomName>
    <displayName>One SL</displayName>
  </device>
</root>`

// searchResponseRaw is the reply a player sends to an M-SEARCH.
const searchResponseRaw = "HTTP/1.1 200 OK\r\n" +
	"CACHE-CONTROL: max-age = 1800\r\n" +
	"EXT:\r\n" +
	"LOCATION: http://192.0.2.10:1400/xml/device_description.xml\r\n" +
	"SERVER: Linux UPnP/1.0 Sonos/84.1-60110 (ZPS18)\r\n" +
	"ST: urn:schemas-upnp-org:device:ZonePlayer:1\r\n" +
	"USN: uuid:RINCON_000ABBCCDDEE01400::urn:schemas-upnp-org:device:ZonePlayer:1\r\n" +
	"X-RINCON-HOUSEHOLD: Sonos_AbCdEf0123456789\r\n" +
	"X-RINCON-BOOTSEQ: 42\r\n" +
	"X-RINCON-WIFIMODE: 0\r\n" +
	"\r\n"

func TestParseDescription(t *testing.T) {
	player, err := parseDescription([]byte(descriptionXML))
	if err != nil {
		t.Fatalf("parseDescription: %v", err)
	}
	// The ID must be the bare RINCON, not the "uuid:" form, because that is
	// what the rest of the Sonos protocol uses.
	if player.ID != "RINCON_000ABBCCDDEE01400" {
		t.Errorf("ID = %q", player.ID)
	}
	if player.RoomName != "Kitchen" || player.DisplayName != "One SL" {
		t.Errorf("names = %q / %q", player.RoomName, player.DisplayName)
	}
	if player.ModelName != "Sonos One SL" || player.ModelNumber != "S18" {
		t.Errorf("model = %q / %q", player.ModelName, player.ModelNumber)
	}
	if player.SerialNumber != "00-0A-BB-CC-DD-EE:A" {
		t.Errorf("SerialNumber = %q", player.SerialNumber)
	}
	if player.SoftwareVersion != "84.1-60110" {
		t.Errorf("SoftwareVersion = %q", player.SoftwareVersion)
	}
	if player.MAC != "00:0A:BB:CC:DD:EE" {
		t.Errorf("MAC = %q", player.MAC)
	}
	if player.Name() != "Kitchen" {
		t.Errorf("Name() = %q", player.Name())
	}
}

// Anything serving a description that is not a ZonePlayer must be rejected,
// not published as a speaker that can never be driven.
func TestParseDescriptionRejectsOtherDevices(t *testing.T) {
	other := strings.Replace(descriptionXML,
		"urn:schemas-upnp-org:device:ZonePlayer:1",
		"urn:schemas-upnp-org:device:MediaRenderer:1", 1)
	if _, err := parseDescription([]byte(other)); !errors.Is(err, ErrNotZonePlayer) {
		t.Fatalf("err = %v, want ErrNotZonePlayer", err)
	}
}

func TestParseSearchResponse(t *testing.T) {
	from := &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1900}
	response, err := parseSearchResponse([]byte(searchResponseRaw), from)
	if err != nil {
		t.Fatalf("parseSearchResponse: %v", err)
	}
	if response.id != "RINCON_000ABBCCDDEE01400" {
		t.Errorf("id = %q", response.id)
	}
	if response.household != "Sonos_AbCdEf0123456789" {
		t.Errorf("household = %q", response.household)
	}
	if response.bootSeq != 42 {
		t.Errorf("bootSeq = %d", response.bootSeq)
	}
	if response.location != "http://192.0.2.10:1400/xml/device_description.xml" {
		t.Errorf("location = %q", response.location)
	}
}

// A player whose address changed can advertise the old one, so the address the
// datagram came from wins.
func TestParseSearchResponsePrefersSourceAddress(t *testing.T) {
	from := &net.UDPAddr{IP: net.ParseIP("192.0.2.77"), Port: 1900}
	response, err := parseSearchResponse([]byte(searchResponseRaw), from)
	if err != nil {
		t.Fatalf("parseSearchResponse: %v", err)
	}
	if response.location != "http://192.0.2.77:1400/xml/device_description.xml" {
		t.Errorf("location = %q", response.location)
	}
}

func TestParseSearchResponseIgnoresOtherDevices(t *testing.T) {
	other := strings.Replace(searchResponseRaw,
		"ST: urn:schemas-upnp-org:device:ZonePlayer:1",
		"ST: urn:schemas-upnp-org:device:MediaRenderer:1", 1)
	from := &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1900}
	if _, err := parseSearchResponse([]byte(other), from); !errors.Is(err, ErrNotZonePlayer) {
		t.Fatalf("err = %v, want ErrNotZonePlayer", err)
	}
}

func TestDescribe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xml/device_description.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		w.Write([]byte(descriptionXML))
	}))
	defer server.Close()

	player, err := Describe(context.Background(), server.Client(),
		server.URL+"/xml/device_description.xml")
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	// The address to talk to is where the description came from, port and
	// all, not a guess built from the ID.
	host := strings.TrimPrefix(server.URL, "http://")
	if player.Address != host {
		t.Errorf("Address = %q, want %q", player.Address, host)
	}
	if player.BaseURL() != server.URL {
		t.Errorf("BaseURL() = %q, want %q", player.BaseURL(), server.URL)
	}
	if player.ID != "RINCON_000ABBCCDDEE01400" {
		t.Errorf("ID = %q", player.ID)
	}
}

// Lookup is the no-multicast path: an address is enough.
func TestLookup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(descriptionXML))
	}))
	defer server.Close()

	player, err := Lookup(context.Background(), server.Client(),
		strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if player.RoomName != "Kitchen" {
		t.Errorf("RoomName = %q", player.RoomName)
	}
}

func TestDescribeRejectsUnreachable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	if _, err := Describe(context.Background(), server.Client(), server.URL); err == nil {
		t.Fatal("Describe: want error on HTTP 403")
	}
}

// An address with no port must reach the control port, which is where every
// player listens.
func TestAddressFromLocationDefaultsToControlPort(t *testing.T) {
	address, err := addressFromLocation("http://192.0.2.10/xml/device_description.xml")
	if err != nil {
		t.Fatalf("addressFromLocation: %v", err)
	}
	if address != "192.0.2.10:1400" {
		t.Errorf("address = %q", address)
	}
}
