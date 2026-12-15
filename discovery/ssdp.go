// Package discovery finds Sonos players on the local network over SSDP.
//
// A player answers an M-SEARCH for the ZonePlayer device type and points at a
// UPnP device description on port 1400. That description names the room, the
// model and the player's stable ID, and none of it needs an account, a token
// or the Sonos cloud - the whole exchange stays on the LAN.
package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ZonePlayerDeviceType is the SSDP search target. It is Sonos-only, so nothing
// else on the network replies to the search at all.
const ZonePlayerDeviceType = "urn:schemas-upnp-org:device:ZonePlayer:1"

const (
	multicastAddr = "239.255.255.250:1900"
	// ControlPort is the port every player serves its UPnP services on. It is
	// fixed across the range, but the address is still taken from the
	// advertised LOCATION rather than assumed.
	ControlPort = 1400
	// searchMX is the largest random delay, in seconds, a player may wait
	// before replying.
	searchMX = 2
	// DefaultSearchTimeout is how long to listen for replies.
	DefaultSearchTimeout = 3 * time.Second
	// searchProbes is how many M-SEARCH datagrams go out per interface.
	// Multicast is unreliable and a lost probe means a missing speaker, so
	// the search repeats rather than trusting one send.
	searchProbes = 3
	// probeInterval is the gap between those probes.
	probeInterval = 300 * time.Millisecond
	// maxDescription bounds the description document read.
	maxDescription = 1 << 20
)

// Player is a Sonos ZonePlayer found on the network.
//
// The fields are tagged because a bridge records what it has found: a player
// that is unplugged stops answering searches, and it should not vanish from
// woodhouse the moment that happens.
type Player struct {
	// ID is the player's stable identity, e.g. "RINCON_949F3EC13D2801400".
	// It survives reboots and address changes, and it is what every other
	// part of the Sonos protocol refers to a player by.
	ID string `json:"id"`
	// Household groups the players belonging to one Sonos system, e.g.
	// "Sonos_AbCdEf0123456789". Two systems on one network are told apart
	// by this and nothing else.
	Household string `json:"household,omitempty"`
	// Address is the host:port serving the UPnP API, taken from the
	// advertised LOCATION.
	Address string `json:"address"`
	// RoomName is the zone name set in the Sonos app, e.g. "Kitchen". It is
	// the only user-chosen name a player carries.
	RoomName string `json:"roomName,omitempty"`
	// DisplayName is the short model label, e.g. "One SL".
	DisplayName     string `json:"displayName,omitempty"`
	ModelName       string `json:"modelName,omitempty"`
	ModelNumber     string `json:"modelNumber,omitempty"`
	SerialNumber    string `json:"serialNumber,omitempty"`
	SoftwareVersion string `json:"softwareVersion,omitempty"`
	HardwareVersion string `json:"hardwareVersion,omitempty"`
	MAC             string `json:"mac,omitempty"`
	// BootSeq increments on every boot. A change means the player restarted
	// and any event subscriptions held against it are gone.
	BootSeq int `json:"bootSeq,omitempty"`
	// Location is the URL the description was fetched from.
	Location string `json:"location,omitempty"`
}

// Name is the best human label for the player: the room it sits in, falling
// back to the model and then the ID.
func (p Player) Name() string {
	switch {
	case p.RoomName != "":
		return p.RoomName
	case p.DisplayName != "":
		return p.DisplayName
	case p.ModelName != "":
		return p.ModelName
	default:
		return p.ID
	}
}

// BaseURL is the root of the player's UPnP endpoints, with no trailing slash.
func (p Player) BaseURL() string {
	return "http://" + p.Address
}

// ErrNotZonePlayer means the device described itself but is not a Sonos
// player, so nothing here can drive it.
var ErrNotZonePlayer = errors.New("discovery: device is not a Sonos ZonePlayer")

// Search broadcasts an M-SEARCH on every usable interface and collects the
// players that answer.
//
// It returns whatever was found by the time the timeout elapses; a network
// with no Sonos on it yields an empty slice, not an error. Bonded players - a
// sub, or the surrounds of a home theatre set - answer the search like any
// other, so the result is every player present, not every player worth showing
// to a user. Sorting that out needs the zone group topology, which is a
// separate step.
//
// The M-SEARCH socket takes an ephemeral local port, which suits a tool run by
// hand. A host firewall that only opens declared ports drops the unicast
// replies to such a socket; SearchFrom pins the port for that case.
func Search(ctx context.Context, timeout time.Duration) ([]Player, error) {
	return SearchFrom(ctx, timeout, 0)
}

// SearchFrom is Search with the M-SEARCH sent from a fixed local UDP port, so
// that players' unicast replies can be allowed through a firewall. Port 0 means
// an ephemeral port, exactly as Search.
//
// Every interface's socket binds the same port, which is fine as each is bound
// to its own address. Two searches would clash on it, though, so searches with
// a non-zero port are serialised: a second caller waits for the first to
// finish (or for its own ctx to end). Other processes using the port, such as a
// second copy of the bridge, are not protected against; the bind error names
// the port.
func SearchFrom(ctx context.Context, timeout time.Duration, port int) ([]Player, error) {
	if timeout <= 0 {
		timeout = DefaultSearchTimeout
	}
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("discovery: invalid search port %d", port)
	}

	responses, err := search(ctx, timeout, port)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	players := make([]Player, 0, len(responses))
	for _, response := range responses {
		player, err := Describe(ctx, client, response.location)
		if err != nil {
			// A device that answered but will not describe itself cannot be
			// driven, so it is dropped rather than half-published.
			continue
		}
		// The SSDP reply carries facts the description does not.
		player.Household = response.household
		player.BootSeq = response.bootSeq
		players = append(players, *player)
	}
	sort.Slice(players, func(i, j int) bool {
		if players[i].Name() != players[j].Name() {
			return players[i].Name() < players[j].Name()
		}
		return players[i].ID < players[j].ID
	})
	return players, nil
}

// searchResponse is one player's reply to an M-SEARCH.
type searchResponse struct {
	id        string
	location  string
	household string
	bootSeq   int
}

// search sends the M-SEARCH and returns one response per distinct player.
//
// It probes from each interface in turn rather than from a single unbound
// socket: a machine with more than one network - a wired host that also runs
// docker or a VPN - otherwise sends the multicast wherever the routing table
// happens to point, which is regularly not the network the speakers are on.
func search(ctx context.Context, timeout time.Duration, port int) ([]searchResponse, error) {
	release, err := acquirePort(ctx, port)
	if err != nil {
		return nil, err
	}
	defer release()

	sources, err := searchSources()
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, errors.New("discovery: no multicast-capable IPv4 interface")
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		found  = make(map[string]searchResponse)
		failed []error
	)
	for _, source := range sources {
		wg.Add(1)
		go func(source netip.Addr) {
			defer wg.Done()
			responses, err := probe(ctx, source, port)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, fmt.Errorf("%s: %w", source, err))
			}
			for _, response := range responses {
				if _, seen := found[response.id]; !seen {
					found[response.id] = response
				}
			}
		}(source)
	}
	wg.Wait()

	// One dud interface is normal and not worth failing over; every
	// interface failing means the search never happened.
	if len(found) == 0 && len(failed) == len(sources) {
		return nil, errors.Join(failed...)
	}

	responses := make([]searchResponse, 0, len(found))
	for _, response := range found {
		responses = append(responses, response)
	}
	return responses, nil
}

// probe runs one M-SEARCH conversation from a single local address. Players
// reply by unicast to the source port, so the socket that sends also receives.
func probe(ctx context.Context, source netip.Addr, port int) ([]searchResponse, error) {
	group, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", multicastAddr, err)
	}

	// Binding to the interface's own address is what pins the multicast to
	// that interface. Joining the group is not needed: only the unicast
	// replies matter here, not unsolicited NOTIFYs.
	conn, err := listenProbe(source, port)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	request := "M-SEARCH * HTTP/1.1\r\n" +
		"HOST: " + multicastAddr + "\r\n" +
		"MAN: \"ssdp:discover\"\r\n" +
		fmt.Sprintf("MX: %d\r\n", searchMX) +
		"ST: " + ZonePlayerDeviceType + "\r\n\r\n"

	// The probes go out in the background so replies to the first are read
	// while the rest are still being sent.
	go func() {
		for range searchProbes {
			if _, err := conn.WriteToUDP([]byte(request), group); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(probeInterval):
			}
		}
	}()

	// The read loop ends when the search window closes.
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Now()) })
	defer stop()

	var responses []searchResponse
	seen := make(map[string]bool)
	buf := make([]byte, 8192)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			// The deadline expiring is how a search ends, not a failure.
			var netErr net.Error
			if ctx.Err() != nil || (errors.As(err, &netErr) && netErr.Timeout()) {
				return responses, nil
			}
			return responses, fmt.Errorf("read SSDP reply: %w", err)
		}
		response, err := parseSearchResponse(buf[:n], from)
		if err != nil || seen[response.id] {
			continue
		}
		seen[response.id] = true
		responses = append(responses, *response)
	}
}

// listenProbe opens the M-SEARCH socket on source, on the given UDP port or an
// ephemeral one if port is 0.
func listenProbe(source netip.Addr, port int) (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: source.AsSlice(), Port: port})
	if err != nil {
		if port != 0 {
			return nil, fmt.Errorf("open SSDP socket on %s UDP port %d: %w", source, port, err)
		}
		return nil, fmt.Errorf("open SSDP socket: %w", err)
	}
	return conn, nil
}

// fixedPortLock serialises searches that use a fixed port, which would
// otherwise fail to bind each other's sockets. It is a one-slot channel rather
// than a sync.Mutex so a waiting search can give up when its ctx ends.
var fixedPortLock = make(chan struct{}, 1)

// acquirePort takes the fixed-port lock for a non-zero port and returns the
// function that releases it. Port 0 needs no lock.
func acquirePort(ctx context.Context, port int) (func(), error) {
	if port == 0 {
		return func() {}, nil
	}
	select {
	case fixedPortLock <- struct{}{}:
		return func() { <-fixedPortLock }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("discovery: waiting for SSDP search port %d: %w", port, ctx.Err())
	}
}

// parseSearchResponse reads one SSDP reply. Anything that is not a Sonos
// player answering the search is rejected.
func parseSearchResponse(raw []byte, from *net.UDPAddr) (*searchResponse, error) {
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	status, err := reader.ReadLine()
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(status, "HTTP/1.1 200") {
		return nil, fmt.Errorf("unexpected SSDP status %q", status)
	}
	header, err := reader.ReadMIMEHeader()
	if err != nil {
		return nil, err
	}
	if header.Get("ST") != ZonePlayerDeviceType {
		return nil, ErrNotZonePlayer
	}
	id := idFromUSN(header.Get("USN"))
	if id == "" {
		return nil, errors.New("SSDP reply has no usable USN")
	}
	location := header.Get("LOCATION")
	if location == "" {
		return nil, errors.New("SSDP reply has no LOCATION")
	}
	// A player that moved address since it last advertised can name a stale
	// host in LOCATION, so prefer the address the reply actually came from.
	if from != nil {
		if fixed, err := rehost(location, from); err == nil {
			location = fixed
		}
	}
	bootSeq, _ := strconv.Atoi(header.Get("X-RINCON-BOOTSEQ"))
	return &searchResponse{
		id:        id,
		location:  location,
		household: header.Get("X-RINCON-HOUSEHOLD"),
		bootSeq:   bootSeq,
	}, nil
}

// idFromUSN pulls the player ID out of a USN such as
// "uuid:RINCON_949F3EC13D2801400::urn:schemas-upnp-org:device:ZonePlayer:1".
func idFromUSN(usn string) string {
	id, _, _ := strings.Cut(strings.TrimSpace(usn), "::")
	return strings.TrimPrefix(id, "uuid:")
}

// rehost rewrites a URL's host to the address a datagram arrived from, keeping
// its port and path.
func rehost(location string, from *net.UDPAddr) (string, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	ip, ok := netip.AddrFromSlice(from.IP)
	if !ok {
		return "", fmt.Errorf("bad source address %v", from.IP)
	}
	port := parsed.Port()
	if port == "" {
		port = strconv.Itoa(ControlPort)
	}
	parsed.Host = net.JoinHostPort(ip.Unmap().String(), port)
	return parsed.String(), nil
}

// searchSources lists the local addresses worth sending an M-SEARCH from: one
// per usable IPv4 address on every up, non-loopback, multicast-capable
// interface.
func searchSources() ([]netip.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	var sources []netip.Addr
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagMulticast == 0 ||
			iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err != nil {
				continue
			}
			ip := prefix.Addr().Unmap()
			if !ip.Is4() || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			sources = append(sources, ip)
		}
	}
	return sources, nil
}

// Lookup describes the player at a known address, e.g. "192.0.2.10" or
// "192.0.2.10:1400".
//
// Multicast does not always cross the network a bridge runs on - VLANs, wifi
// isolation and container networks all break it - so a player has to be
// reachable by address alone.
func Lookup(ctx context.Context, client *http.Client, host string) (*Player, error) {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, strconv.Itoa(ControlPort))
	}
	return Describe(ctx, client, "http://"+host+"/xml/device_description.xml")
}

// Describe fetches and parses a player's UPnP device description.
//
// Insisting the document declares itself a ZonePlayer is the second filter
// against false positives: whatever else may be listening on port 1400, only
// Sonos says this.
func Describe(ctx context.Context, client *http.Client, location string) (*Player, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, fmt.Errorf("build description request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", location, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %s", location, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDescription))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", location, err)
	}

	player, err := parseDescription(raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", location, err)
	}
	player.Location = location
	if address, err := addressFromLocation(location); err == nil {
		player.Address = address
	}
	return player, nil
}

// deviceDescription is the subset of the UPnP description that matters here.
type deviceDescription struct {
	Device struct {
		DeviceType      string `xml:"deviceType"`
		FriendlyName    string `xml:"friendlyName"`
		Manufacturer    string `xml:"manufacturer"`
		ModelName       string `xml:"modelName"`
		ModelNumber     string `xml:"modelNumber"`
		SerialNum       string `xml:"serialNum"`
		SoftwareVersion string `xml:"softwareVersion"`
		HardwareVersion string `xml:"hardwareVersion"`
		MACAddress      string `xml:"MACAddress"`
		UDN             string `xml:"UDN"`
		RoomName        string `xml:"roomName"`
		DisplayName     string `xml:"displayName"`
	} `xml:"device"`
}

func parseDescription(raw []byte) (*Player, error) {
	var desc deviceDescription
	if err := xml.Unmarshal(raw, &desc); err != nil {
		return nil, err
	}
	device := desc.Device
	if strings.TrimSpace(device.DeviceType) != ZonePlayerDeviceType {
		return nil, ErrNotZonePlayer
	}
	id := strings.TrimPrefix(strings.TrimSpace(device.UDN), "uuid:")
	if id == "" {
		return nil, errors.New("description has no UDN")
	}
	return &Player{
		ID:              id,
		RoomName:        strings.TrimSpace(device.RoomName),
		DisplayName:     strings.TrimSpace(device.DisplayName),
		ModelName:       strings.TrimSpace(device.ModelName),
		ModelNumber:     strings.TrimSpace(device.ModelNumber),
		SerialNumber:    strings.TrimSpace(device.SerialNum),
		SoftwareVersion: strings.TrimSpace(device.SoftwareVersion),
		HardwareVersion: strings.TrimSpace(device.HardwareVersion),
		MAC:             strings.ToUpper(strings.TrimSpace(device.MACAddress)),
	}, nil
}

// addressFromLocation reduces a description URL to the host:port it was served
// from, which is the address every other request goes to.
func addressFromLocation(location string) (string, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("parse location %q: %w", location, err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("location %q has no host", location)
	}
	if parsed.Port() == "" {
		return net.JoinHostPort(parsed.Host, strconv.Itoa(ControlPort)), nil
	}
	return parsed.Host, nil
}
