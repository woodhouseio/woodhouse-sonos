// Package sonos talks to a Sonos player over the UPnP/SOAP API it serves on
// port 1400.
//
// Sonos documents a cloud Control API and no supported LAN one, so this is the
// undocumented interface instead - the same one the app itself used for years,
// and the one every local integration is built on. Nothing here needs an
// account, a token or the internet.
package sonos

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ControlPort is the port every player serves its UPnP services on.
const ControlPort = 1400

// DefaultTimeout bounds a single request. Players on wifi are not always
// quick, but a request that takes this long is not coming back.
const DefaultTimeout = 10 * time.Second

// maxResponse bounds a SOAP response read. Topology on a large household is
// the biggest of them and is still far below this.
const maxResponse = 4 << 20

// Service is one of the UPnP services a player exposes.
type Service struct {
	// Type is the service type URN, sent as part of the SOAPACTION header.
	Type string
	// ControlPath is where actions are POSTed.
	ControlPath string
	// EventPath is where GENA subscriptions are made. Unused so far, but it
	// belongs with the rest of the service's identity.
	EventPath string
}

// ZoneGroupTopology reports how the household is grouped, and which players
// exist at all. Every player answers for the whole household, not just itself.
var ZoneGroupTopology = Service{
	Type:        "urn:schemas-upnp-org:service:ZoneGroupTopology:1",
	ControlPath: "/ZoneGroupTopology/Control",
	EventPath:   "/ZoneGroupTopology/Event",
}

// AVTransport is playback: what is playing, where it has got to, and the
// commands that change either. It answers for the group, so only the
// coordinator's is worth asking.
var AVTransport = Service{
	Type:        "urn:schemas-upnp-org:service:AVTransport:1",
	ControlPath: "/MediaRenderer/AVTransport/Control",
	EventPath:   "/MediaRenderer/AVTransport/Event",
}

// RenderingControl is one player's own volume, mute and tone controls. Every
// player in a group keeps its own, which is what makes a group's balance
// adjustable room by room.
var RenderingControl = Service{
	Type:        "urn:schemas-upnp-org:service:RenderingControl:1",
	ControlPath: "/MediaRenderer/RenderingControl/Control",
	EventPath:   "/MediaRenderer/RenderingControl/Event",
}

// GroupRenderingControl is the volume of a whole group at once, held by the
// coordinator. Setting it moves every member while keeping their relative
// levels, which is not something the per-player service can do.
var GroupRenderingControl = Service{
	Type:        "urn:schemas-upnp-org:service:GroupRenderingControl:1",
	ControlPath: "/MediaRenderer/GroupRenderingControl/Control",
	EventPath:   "/MediaRenderer/GroupRenderingControl/Event",
}

// Client talks to one player.
type Client struct {
	// Address is the player's host:port.
	Address string
	// HTTP is the client used for requests. Defaults to one bounded by
	// DefaultTimeout.
	HTTP *http.Client
}

// New builds a client for a player at host or host:port.
func New(address string) *Client {
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(address, strconv.Itoa(ControlPort))
	}
	return &Client{
		Address: address,
		HTTP:    &http.Client{Timeout: DefaultTimeout},
	}
}

// BaseURL is the root of the player's endpoints, with no trailing slash.
func (c *Client) BaseURL() string {
	return "http://" + c.Address
}

// Arg is one named argument to a SOAP action. They are a slice rather than a
// map because UPnP requires them in the order the service declares.
type Arg struct {
	Name  string
	Value string
}

// Fault is a UPnP error returned by a player.
type Fault struct {
	// Code is the UPnP error code, e.g. 402 for invalid arguments or 701
	// for an action that does not apply in the player's current state.
	Code int
	// Description is the fault string, usually just "UPnPError".
	Description string
	// Action is the action that failed.
	Action string
}

func (f *Fault) Error() string {
	// A known code explains itself better than the fault string a player
	// sends, which is usually just "UPnPError" whatever went wrong.
	description := f.Description
	if meaning, ok := faultMeaning[f.Code]; ok {
		description = meaning
	}
	return fmt.Sprintf("sonos: %s failed: UPnP error %d (%s)", f.Action, f.Code, description)
}

// Call invokes a SOAP action and decodes the response body into out, which may
// be nil when the response carries nothing worth reading.
func (c *Client) Call(ctx context.Context, service Service, action string, args []Arg, out any) error {
	body := soapRequest(service.Type, action, args)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL()+service.ControlPath, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s request: %w", action, err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", `"`+service.Type+"#"+action+`"`)

	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("call %s on %s: %w", action, c.Address, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("read %s response: %w", action, err)
	}

	// A UPnP fault arrives as HTTP 500 with the detail in the body, so the
	// body is worth parsing before the status is judged.
	var env envelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("call %s on %s: HTTP %s", action, c.Address, resp.Status)
		}
		return fmt.Errorf("parse %s response: %w", action, err)
	}
	if fault := env.Body.Fault; fault != nil {
		code, _ := strconv.Atoi(strings.TrimSpace(fault.Detail.UPnPError.ErrorCode))
		return &Fault{
			Code:        code,
			Description: strings.TrimSpace(fault.FaultString()),
			Action:      action,
		}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("call %s on %s: HTTP %s", action, c.Address, resp.Status)
	}
	if out == nil {
		return nil
	}
	if err := xml.Unmarshal(env.Body.Inner, out); err != nil {
		return fmt.Errorf("parse %s response: %w", action, err)
	}
	return nil
}

// soapRequest builds the envelope for one action.
func soapRequest(serviceType, action string, args []Arg) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"`)
	b.WriteString(` s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u=%q>`, action, serviceType)
	for _, arg := range args {
		fmt.Fprintf(&b, `<%s>`, arg.Name)
		xml.EscapeText(&b, []byte(arg.Value))
		fmt.Fprintf(&b, `</%s>`, arg.Name)
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	return b.Bytes()
}

// envelope is the SOAP response wrapper. The body is kept raw so each action
// can decode its own response shape out of it.
type envelope struct {
	XMLName xml.Name `xml:"Envelope"`
	Body    struct {
		Inner []byte `xml:",innerxml"`
		Fault *fault `xml:"Fault"`
	} `xml:"Body"`
}

type fault struct {
	FaultCode   string `xml:"faultcode"`
	Description string `xml:"faultstring"`
	Detail      struct {
		UPnPError struct {
			ErrorCode string `xml:"errorCode"`
		} `xml:"UPnPError"`
	} `xml:"detail"`
}

// FaultString is the fault's description, falling back to the fault code when
// a player sends no description.
func (f *fault) FaultString() string {
	if f.Description != "" {
		return f.Description
	}
	return f.FaultCode
}
