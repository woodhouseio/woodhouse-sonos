package sonos

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// multiActionServer builds a Client whose every request goes to one server,
// answering GetZoneGroupState with coordinatorFixture and any AVTransport
// action named in responses or faults. JoinGroupOf and DelegateCoordination
// both read the topology before they act, so a single test needs one server
// to answer both the read and the write.
func multiActionServer(t *testing.T, address string, responses map[string]string, faults map[string]int) (*Client, *[]recordedCall) {
	t.Helper()
	calls := &[]recordedCall{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("SOAPACTION")
		_, action, _ := strings.Cut(strings.Trim(header, `"`), "#")
		body, err := readAll(r)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		*calls = append(*calls, recordedCall{action: action, path: r.URL.Path, args: parseArgs(t, body, action)})

		if code, ok := faults[action]; ok {
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
				`<s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>`+
				`<detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode></UPnPError>`+
				`</detail></s:Fault></s:Body></s:Envelope>`, code)
			return
		}

		if action == "GetZoneGroupState" {
			w.Header().Set("Content-Type", "text/xml")
			w.Write([]byte(soapResponse(coordinatorFixture)))
			return
		}

		resp, ok := responses[action]
		if !ok {
			t.Errorf("unexpected action %q", action)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<s:Body><u:%sResponse xmlns:u=%q>%s</u:%sResponse></s:Body></s:Envelope>`,
			action, AVTransport.Type, resp, action)
	}))
	t.Cleanup(server.Close)
	return &Client{
		Address: address,
		HTTP:    &http.Client{Transport: rewriteTransport{target: strings.TrimPrefix(server.URL, "http://")}},
	}, calls
}

func TestJoinSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"SetAVTransportURI": ""}, nil)
	if err := client.Join(context.Background(), "RINCON_000ASTUDY001400"); err != nil {
		t.Fatalf("Join: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"},
		Arg{"CurrentURI", "x-rincon:RINCON_000ASTUDY001400"},
		Arg{"CurrentURIMetaData", ""})
}

// An empty ID has nowhere to point, so it must be rejected before a request
// is sent at all - not turned into "x-rincon:" and left for the player to
// reject.
func TestJoinRejectsEmpty(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"SetAVTransportURI": ""}, nil)
	if err := client.Join(context.Background(), ""); err == nil {
		t.Error("Join(\"\"): want error")
	}
	if len(*calls) != 0 {
		t.Errorf("calls = %+v, want none", *calls)
	}
}

// An already-prefixed ID would double up to "x-rincon:x-rincon:...", which is
// not a mistake worth sending to a player to find out about.
func TestJoinRejectsAlreadyPrefixed(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"SetAVTransportURI": ""}, nil)
	if err := client.Join(context.Background(), "x-rincon:RINCON_000ASTUDY001400"); err == nil {
		t.Error("Join(prefixed): want error")
	}
	if len(*calls) != 0 {
		t.Errorf("calls = %+v, want none", *calls)
	}
}

func TestJoinFault(t *testing.T) {
	client, _ := actionServer(t, AVTransport, nil, map[string]int{"SetAVTransportURI": 501})
	err := client.Join(context.Background(), "RINCON_000ASTUDY001400")
	var fault *Fault
	if !errors.As(err, &fault) {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 501 || fault.Action != "SetAVTransportURI" {
		t.Errorf("fault = %+v", fault)
	}
}

// Lounge is a member of Study's group, not its coordinator. Joining c to
// "Lounge's group" must land on Study, the coordinator - joining Lounge
// itself would leave c playing alongside a player that is not driving
// anything.
func TestJoinGroupOfJoinsCoordinatorNotMember(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.50:1400", map[string]string{"SetAVTransportURI": ""}, nil)
	lounge := &Client{Address: "192.0.2.22:1400"}
	if err := client.JoinGroupOf(context.Background(), lounge); err != nil {
		t.Fatalf("JoinGroupOf: %v", err)
	}
	if len(*calls) != 2 || (*calls)[0].action != "GetZoneGroupState" || (*calls)[1].action != "SetAVTransportURI" {
		t.Fatalf("calls = %+v", *calls)
	}
	wantArgs(t, (*calls)[1].args,
		Arg{"InstanceID", "0"},
		Arg{"CurrentURI", "x-rincon:RINCON_000ASTUDY001400"},
		Arg{"CurrentURIMetaData", ""})
}

// Lounge is already in Study's group. Asking it to join Study's group again
// is a no-op that succeeds, not an error - the player answers the repeat
// instruction the same way it answered the first one.
func TestJoinGroupOfAlreadyInTargetGroupSucceeds(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.22:1400", map[string]string{"SetAVTransportURI": ""}, nil)
	study := &Client{Address: "192.0.2.21:1400"}
	if err := client.JoinGroupOf(context.Background(), study); err != nil {
		t.Fatalf("JoinGroupOf: %v", err)
	}
	if len(*calls) != 2 || (*calls)[1].action != "SetAVTransportURI" {
		t.Fatalf("calls = %+v", *calls)
	}
}

// A player not in the topology at all cannot be joined - there is no group
// to route to, and nothing should be sent trying.
func TestJoinGroupOfErrorsWhenOtherAbsent(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.50:1400", nil, nil)
	absent := &Client{Address: "192.0.2.99:1400"}
	if err := client.JoinGroupOf(context.Background(), absent); err == nil {
		t.Error("JoinGroupOf: want error for a player absent from the topology")
	}
	if len(*calls) != 1 || (*calls)[0].action != "GetZoneGroupState" {
		t.Fatalf("calls = %+v, want only the topology read", *calls)
	}
}

func TestLeaveParsesResponse(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{
		"BecomeCoordinatorOfStandaloneGroup": "<DelegatedGroupCoordinatorID>RINCON_000ASTUDY001400</DelegatedGroupCoordinatorID>" +
			"<NewGroupID>RINCON_000AKITCHEN01400:99</NewGroupID>",
	}, nil)
	standalone, err := client.Leave(context.Background())
	if err != nil {
		t.Fatalf("Leave: %v", err)
	}
	if standalone.DelegatedCoordinator != "RINCON_000ASTUDY001400" {
		t.Errorf("DelegatedCoordinator = %q", standalone.DelegatedCoordinator)
	}
	if standalone.GroupID != "RINCON_000AKITCHEN01400:99" {
		t.Errorf("GroupID = %q", standalone.GroupID)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"})
}

// A player that was already alone hands nothing to anyone, and the response
// carries neither field.
func TestLeaveCopesWithNeitherField(t *testing.T) {
	client, _ := actionServer(t, AVTransport, map[string]string{"BecomeCoordinatorOfStandaloneGroup": ""}, nil)
	standalone, err := client.Leave(context.Background())
	if err != nil {
		t.Fatalf("Leave: %v", err)
	}
	if standalone.DelegatedCoordinator != "" || standalone.GroupID != "" {
		t.Errorf("standalone = %+v, want both empty", standalone)
	}
}

func TestLeaveFault(t *testing.T) {
	client, _ := actionServer(t, AVTransport, nil, map[string]int{"BecomeCoordinatorOfStandaloneGroup": 501})
	_, err := client.Leave(context.Background())
	var fault *Fault
	if !errors.As(err, &fault) {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 501 || fault.Action != "BecomeCoordinatorOfStandaloneGroup" {
		t.Errorf("fault = %+v", fault)
	}
}

func TestDelegateCoordinationSendsAction(t *testing.T) {
	for _, rejoin := range []bool{true, false} {
		client, calls := multiActionServer(t, "192.0.2.21:1400", map[string]string{"DelegateGroupCoordinationTo": ""}, nil)
		if err := client.DelegateCoordination(context.Background(), "RINCON_000ALOUNGE01400", rejoin); err != nil {
			t.Fatalf("DelegateCoordination(rejoin=%v): %v", rejoin, err)
		}
		if len(*calls) != 2 || (*calls)[0].action != "GetZoneGroupState" || (*calls)[1].action != "DelegateGroupCoordinationTo" {
			t.Fatalf("calls = %+v", *calls)
		}
		wantArgs(t, (*calls)[1].args,
			Arg{"InstanceID", "0"},
			Arg{"NewCoordinator", "RINCON_000ALOUNGE01400"},
			Arg{"RejoinGroup", boolArg(rejoin)})
	}
}

// The service description says this "has no results" when sent to a player
// that is not a coordinator - a silent failure worse than an error, so the
// client refuses before making the call.
func TestDelegateCoordinationRefusesWhenNotCoordinator(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.22:1400", map[string]string{"DelegateGroupCoordinationTo": ""}, nil)
	if err := client.DelegateCoordination(context.Background(), "RINCON_000ASTUDY001400", true); err == nil {
		t.Error("DelegateCoordination: want error when c is not the coordinator")
	}
	if len(*calls) != 1 || (*calls)[0].action != "GetZoneGroupState" {
		t.Fatalf("calls = %+v, want only the topology read", *calls)
	}
}

// Handing coordination to a player in a different group makes no sense, and
// is refused the same way as handing it to a non-member.
func TestDelegateCoordinationRefusesWhenDifferentGroup(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.20:1400", map[string]string{"DelegateGroupCoordinationTo": ""}, nil)
	if err := client.DelegateCoordination(context.Background(), "RINCON_000ALOUNGE01400", true); err == nil {
		t.Error("DelegateCoordination: want error for a player in a different group")
	}
	if len(*calls) != 1 || (*calls)[0].action != "GetZoneGroupState" {
		t.Fatalf("calls = %+v, want only the topology read", *calls)
	}
}

func TestDelegateCoordinationFault(t *testing.T) {
	client, _ := multiActionServer(t, "192.0.2.21:1400", nil, map[string]int{"DelegateGroupCoordinationTo": 501})
	err := client.DelegateCoordination(context.Background(), "RINCON_000ALOUNGE01400", true)
	var fault *Fault
	if !errors.As(err, &fault) {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 501 || fault.Action != "DelegateGroupCoordinationTo" {
		t.Errorf("fault = %+v", fault)
	}
}

func TestLocateReturnsMemberAndGroup(t *testing.T) {
	client := coordinatorClient(t, "192.0.2.20:1400")
	member, group, err := client.Locate(context.Background())
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if member.ID != "RINCON_000AKITCHEN01400" {
		t.Errorf("member.ID = %q", member.ID)
	}
	if group.Name() != "Kitchen" {
		t.Errorf("group.Name() = %q", group.Name())
	}
}

func TestLocateErrorsForUnknownAddress(t *testing.T) {
	client := coordinatorClient(t, "192.0.2.99:1400")
	if _, _, err := client.Locate(context.Background()); err == nil {
		t.Error("Locate: want error for a player not in the topology")
	}
}

// A player joining itself would end up following its own x-rincon: URI, so it
// is refused before any request is made.
func TestJoinGroupOfRefusesItself(t *testing.T) {
	client := New("192.0.2.10")
	if err := client.JoinGroupOf(context.Background(), New("192.0.2.10")); err == nil {
		t.Fatal("JoinGroupOf on itself: nil error")
	}
}

// Delegating to the player that already coordinates changes nothing, and the
// member check alone would let it through.
func TestDelegateCoordinationRefusesItself(t *testing.T) {
	client, calls := multiActionServer(t, "192.0.2.21:1400", nil, nil)
	if err := client.DelegateCoordination(context.Background(), "RINCON_000ASTUDY001400", true); err == nil {
		t.Fatal("DelegateCoordination to itself: nil error")
	}
	// Only the topology read, never the delegation itself.
	if len(*calls) != 1 || (*calls)[0].action != "GetZoneGroupState" {
		t.Errorf("calls = %+v", *calls)
	}
}
