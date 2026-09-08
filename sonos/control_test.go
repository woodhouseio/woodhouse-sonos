package sonos

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordedCall is one action invocation an actionServer answered, kept with
// its arguments in the order they arrived on the wire and the path it was
// posted to. Getting SOAPACTION right but the arguments wrong is the failure
// mode that silently does nothing on a real player, so a test needs the body
// as well as the header - and the path, since a group call posted to the
// wrong service would still get a SOAPACTION that looks right.
type recordedCall struct {
	action string
	path   string
	args   []Arg
}

// actionServer builds a Client against a server that answers the actions
// named in responses with the body given, or the UPnP fault code named in
// faults, and records every call made to it.
func actionServer(t *testing.T, service Service, responses map[string]string, faults map[string]int) (*Client, *[]recordedCall) {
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

		resp, ok := responses[action]
		if !ok {
			t.Errorf("unexpected action %q", action)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<s:Body><u:%sResponse xmlns:u=%q>%s</u:%sResponse></s:Body></s:Envelope>`,
			action, service.Type, resp, action)
	}))
	t.Cleanup(server.Close)
	return New(strings.TrimPrefix(server.URL, "http://")), calls
}

func readAll(r *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// parseArgs reads back the <Name>value</Name> children of the named action
// element, in the order they were written - what soapRequest built, decoded
// rather than assumed, so a test checks the actual argument names, order and
// values instead of just the SOAPACTION header.
func parseArgs(t *testing.T, body []byte, action string) []Arg {
	t.Helper()
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var args []Arg
	inAction := false
	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !inAction {
			if start.Name.Local == action {
				inAction = true
			}
			continue
		}
		var value string
		if next, err := decoder.Token(); err == nil {
			if cdata, ok := next.(xml.CharData); ok {
				value = string(cdata)
			}
		}
		args = append(args, Arg{Name: start.Name.Local, Value: value})
	}
	return args
}

func wantArgs(t *testing.T, got []Arg, want ...Arg) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("args = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestPlaySendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Play": ""}, nil)
	if err := client.Play(context.Background()); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if len(*calls) != 1 || (*calls)[0].action != "Play" {
		t.Fatalf("calls = %+v", *calls)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"}, Arg{"Speed", "1"})
}

func TestPauseSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Pause": ""}, nil)
	if err := client.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"})
}

func TestStopSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Stop": ""}, nil)
	if err := client.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"})
}

func TestNextSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Next": ""}, nil)
	if err := client.Next(context.Background()); err != nil {
		t.Fatalf("Next: %v", err)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"})
}

func TestPreviousSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Previous": ""}, nil)
	if err := client.Previous(context.Background()); err != nil {
		t.Fatalf("Previous: %v", err)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"})
}

// A stopped queue or a line-in answers Next with 701, and that has to come
// back as something a caller can branch on, not just an error string.
func TestNextTransitionNotAvailable(t *testing.T) {
	client, _ := actionServer(t, AVTransport, nil, map[string]int{"Next": 701})
	err := client.Next(context.Background())
	if !errors.Is(err, ErrTransitionNotAvailable) {
		t.Fatalf("err = %v, want ErrTransitionNotAvailable", err)
	}
	var fault *Fault
	if !errors.As(err, &fault) {
		t.Fatalf("err = %v (%T), want *Fault", err, err)
	}
	if fault.Code != 701 || fault.Action != "Next" {
		t.Errorf("fault = %+v", fault)
	}
}

// 800 is Sonos's own code for "not a coordinator", which a bridge needs to
// tell apart from every other kind of failure.
func TestNotCoordinatorFault(t *testing.T) {
	client, _ := actionServer(t, AVTransport, nil, map[string]int{"Play": 800})
	err := client.Play(context.Background())
	if !errors.Is(err, ErrNotCoordinator) {
		t.Fatalf("err = %v, want ErrNotCoordinator", err)
	}
}

func TestSeekSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.Seek(context.Background(), SeekRelTime, "0:01:23"); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Unit", "REL_TIME"}, Arg{"Target", "0:01:23"})
}

func TestSeekTimeFormatsHMMSS(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.SeekTime(context.Background(), time.Hour+2*time.Minute+3*time.Second); err != nil {
		t.Fatalf("SeekTime: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Unit", "REL_TIME"}, Arg{"Target", "1:02:03"})
}

// A duration under an hour still gets the hour field: the player expects
// three fields, not two.
func TestSeekTimeIncludesZeroHour(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.SeekTime(context.Background(), 83*time.Second); err != nil {
		t.Fatalf("SeekTime: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Unit", "REL_TIME"}, Arg{"Target", "0:01:23"})
}

func TestSeekTimeRejectsNegative(t *testing.T) {
	client, _ := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.SeekTime(context.Background(), -time.Second); err == nil {
		t.Error("SeekTime(-1s): want error")
	}
}

func TestSeekTrackSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.SeekTrack(context.Background(), 4); err != nil {
		t.Fatalf("SeekTrack: %v", err)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"}, Arg{"Unit", "TRACK_NR"}, Arg{"Target", "4"})
}

// Tracks are numbered from 1; 0 is never a valid target.
func TestSeekTrackRejectsZero(t *testing.T) {
	client, _ := actionServer(t, AVTransport, map[string]string{"Seek": ""}, nil)
	if err := client.SeekTrack(context.Background(), 0); err == nil {
		t.Error("SeekTrack(0): want error")
	}
}

func TestSetPlayModeSendsAction(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{"SetPlayMode": ""}, nil)
	if err := client.SetPlayMode(context.Background(), PlayModeShuffle); err != nil {
		t.Fatalf("SetPlayMode: %v", err)
	}
	wantArgs(t, (*calls)[0].args, Arg{"InstanceID", "0"}, Arg{"NewPlayMode", "SHUFFLE"})
}

// PlayModeFor and its two readers must round-trip: every one of the six
// values PlayMode can take, and nothing else.
func TestPlayModeRoundTrip(t *testing.T) {
	cases := []struct {
		shuffle bool
		repeat  RepeatMode
		want    PlayMode
	}{
		{false, RepeatOff, PlayModeNormal},
		{false, RepeatAll, PlayModeRepeatAll},
		{false, RepeatOne, PlayModeRepeatOne},
		{true, RepeatOff, PlayModeShuffleNoRepeat},
		// SHUFFLE on its own means shuffle and repeat all - the trap in this
		// enum, and the reason PlayModeFor exists at all.
		{true, RepeatAll, PlayModeShuffle},
		{true, RepeatOne, PlayModeShuffleRepeatOne},
	}
	for _, c := range cases {
		mode := PlayModeFor(c.shuffle, c.repeat)
		if mode != c.want {
			t.Errorf("PlayModeFor(%v, %v) = %q, want %q", c.shuffle, c.repeat, mode, c.want)
		}
		if got := mode.Shuffle(); got != c.shuffle {
			t.Errorf("%s.Shuffle() = %v, want %v", mode, got, c.shuffle)
		}
		if got := mode.Repeat(); got != c.repeat {
			t.Errorf("%s.Repeat() = %q, want %q", mode, got, c.repeat)
		}
	}
}

// An unrecognised mode string must read as everything off, not panic or pick
// an arbitrary state.
func TestPlayModeUnknownReadsOff(t *testing.T) {
	mode := PlayMode("SOMETHING_NEW")
	if mode.Shuffle() {
		t.Error("unknown mode Shuffle() = true, want false")
	}
	if mode.Repeat() != RepeatOff {
		t.Errorf("unknown mode Repeat() = %q, want RepeatOff", mode.Repeat())
	}
}

func TestTransportSettingsReadsPlayMode(t *testing.T) {
	client, _ := actionServer(t, AVTransport, map[string]string{
		"GetTransportSettings": "<PlayMode>SHUFFLE_REPEAT_ONE</PlayMode><RecQualityMode>NOT_IMPLEMENTED</RecQualityMode>",
	}, nil)
	settings, err := client.TransportSettings(context.Background())
	if err != nil {
		t.Fatalf("TransportSettings: %v", err)
	}
	if settings.PlayMode != PlayModeShuffleRepeatOne {
		t.Errorf("PlayMode = %q", settings.PlayMode)
	}
}

// SetShuffle must read the current mode before writing, so turning shuffle
// on does not silently reset repeat to off.
func TestSetShufflePreservesRepeat(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{
		"GetTransportSettings": "<PlayMode>REPEAT_ONE</PlayMode><RecQualityMode>NOT_IMPLEMENTED</RecQualityMode>",
		"SetPlayMode":          "",
	}, nil)
	if err := client.SetShuffle(context.Background(), true); err != nil {
		t.Fatalf("SetShuffle: %v", err)
	}
	last := (*calls)[len(*calls)-1]
	wantArgs(t, last.args, Arg{"InstanceID", "0"}, Arg{"NewPlayMode", "SHUFFLE_REPEAT_ONE"})
}

// SetRepeat must likewise leave shuffle alone.
func TestSetRepeatPreservesShuffle(t *testing.T) {
	client, calls := actionServer(t, AVTransport, map[string]string{
		"GetTransportSettings": "<PlayMode>SHUFFLE_NOREPEAT</PlayMode><RecQualityMode>NOT_IMPLEMENTED</RecQualityMode>",
		"SetPlayMode":          "",
	}, nil)
	if err := client.SetRepeat(context.Background(), RepeatAll); err != nil {
		t.Fatalf("SetRepeat: %v", err)
	}
	last := (*calls)[len(*calls)-1]
	wantArgs(t, last.args, Arg{"InstanceID", "0"}, Arg{"NewPlayMode", "SHUFFLE"})
}

// rewriteTransport lets a Client carry an Address that is not where the
// request actually goes: Coordinator's job is to compare c.Address against
// addresses in a topology fixture, and those addresses need to be stable,
// invented ones (192.0.2.x) rather than an httptest server's ephemeral
// port. Every request is redirected to the real server underneath.
type rewriteTransport struct {
	target string
}

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = rt.target
	req.Host = rt.target
	return http.DefaultTransport.RoundTrip(req)
}

// coordinatorFixture is a household of three players: Kitchen coordinates
// its own group, Study coordinates a group Lounge has joined, and nothing
// answers for 192.0.2.99.
const coordinatorFixture = `<ZoneGroupState>
  <ZoneGroups>
    <ZoneGroup Coordinator="RINCON_000AKITCHEN01400" ID="RINCON_000AKITCHEN01400:1">
      <ZoneGroupMember UUID="RINCON_000AKITCHEN01400" Location="http://192.0.2.20:1400/xml/device_description.xml" ZoneName="Kitchen"/>
    </ZoneGroup>
    <ZoneGroup Coordinator="RINCON_000ASTUDY001400" ID="RINCON_000ASTUDY001400:2">
      <ZoneGroupMember UUID="RINCON_000ASTUDY001400" Location="http://192.0.2.21:1400/xml/device_description.xml" ZoneName="Study"/>
      <ZoneGroupMember UUID="RINCON_000ALOUNGE01400" Location="http://192.0.2.22:1400/xml/device_description.xml" ZoneName="Lounge"/>
    </ZoneGroup>
  </ZoneGroups>
</ZoneGroupState>`

// coordinatorClient builds a Client that claims to be at address but sends
// every request to a server answering with coordinatorFixture.
func coordinatorClient(t *testing.T, address string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.Write([]byte(soapResponse(coordinatorFixture)))
	}))
	t.Cleanup(server.Close)
	return &Client{
		Address: address,
		HTTP:    &http.Client{Transport: rewriteTransport{target: strings.TrimPrefix(server.URL, "http://")}},
	}
}

// A player that already coordinates its own group is its own answer, and
// must be the same pointer so a caller's custom HTTP client survives.
func TestCoordinatorOnCoordinatorReturnsSelf(t *testing.T) {
	client := coordinatorClient(t, "192.0.2.20:1400")
	coordinator, err := client.Coordinator(context.Background())
	if err != nil {
		t.Fatalf("Coordinator: %v", err)
	}
	if coordinator != client {
		t.Error("Coordinator() on a coordinator did not return the same pointer")
	}
}

// A member routes to its coordinator's address, inheriting the caller's HTTP
// client rather than getting a bare default one.
func TestCoordinatorOnMemberReturnsCoordinator(t *testing.T) {
	client := coordinatorClient(t, "192.0.2.22:1400")
	coordinator, err := client.Coordinator(context.Background())
	if err != nil {
		t.Fatalf("Coordinator: %v", err)
	}
	if coordinator.Address != "192.0.2.21:1400" {
		t.Errorf("Address = %q, want Study's address", coordinator.Address)
	}
	if coordinator.HTTP != client.HTTP {
		t.Error("Coordinator() did not inherit the caller's HTTP client")
	}
}

// A player missing from the topology it just read cannot be routed anywhere.
func TestCoordinatorMissingFromTopology(t *testing.T) {
	client := coordinatorClient(t, "192.0.2.99:1400")
	if _, err := client.Coordinator(context.Background()); err == nil {
		t.Error("Coordinator(): want error for a player not in its own topology")
	}
}
