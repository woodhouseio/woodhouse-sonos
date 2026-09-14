package sonos

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// argValue reads back one argument's value by name, for a test that only
// cares about one field on the wire rather than the whole call.
func argValue(args []Arg, name string) string {
	for _, a := range args {
		if a.Name == name {
			return a.Value
		}
	}
	return ""
}

// didlItemXML builds one <item> element the way a player's Browse response
// carries it, res and albumArtURI/description/resMD only included when
// non-empty - a favourite radio station, say, has no resMD of its own to
// nest.
func didlItemXML(id, parentID, title, class, res, albumArt, description, resMD string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<item id="%s" parentID="%s" restricted="true">`, id, parentID)
	fmt.Fprintf(&b, `<dc:title>%s</dc:title>`, escapeXMLText(title))
	fmt.Fprintf(&b, `<upnp:class>%s</upnp:class>`, class)
	if albumArt != "" {
		fmt.Fprintf(&b, `<upnp:albumArtURI>%s</upnp:albumArtURI>`, escapeXMLText(albumArt))
	}
	if res != "" {
		fmt.Fprintf(&b, `<res protocolInfo="x-rincon-playlist:*:*:*">%s</res>`, escapeXMLText(res))
	}
	if description != "" {
		fmt.Fprintf(&b, `<r:description>%s</r:description>`, escapeXMLText(description))
	}
	if resMD != "" {
		fmt.Fprintf(&b, `<r:resMD>%s</r:resMD>`, escapeXMLText(resMD))
	}
	b.WriteString(`</item>`)
	return b.String()
}

func didlDoc(items ...string) string {
	return `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" ` +
		`xmlns:r="urn:schemas-rinconnetworks-com:metadata-1-0/" ` +
		`xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/">` + strings.Join(items, "") + `</DIDL-Lite>`
}

// browseResponse writes one Browse SOAP response, with Result escaped the way
// a real player's does - a DIDL-Lite document sitting as escaped text inside
// the outer envelope.
func browseResponse(w http.ResponseWriter, result, numberReturned, totalMatches string) {
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">`+
		`<s:Body><u:BrowseResponse xmlns:u=%q><Result>%s</Result>`+
		`<NumberReturned>%s</NumberReturned><TotalMatches>%s</TotalMatches>`+
		`<UpdateID>1</UpdateID></u:BrowseResponse></s:Body></s:Envelope>`,
		ContentDirectory.Type, escapeXMLText(result), numberReturned, totalMatches)
}

// Two pages, the StartingIndex advancing by NumberReturned each time - the
// counts on the wire drive the loop, not how many <item> elements the fixture
// actually carries, which is what lets this test cover a second page without
// needing 100 fake favourites to fill the first one.
func TestBrowsePaginates(t *testing.T) {
	first := didlDoc(didlItemXML("FV:2/0", "FV:2", "First", "object.item.audioItem.audioBroadcast", "x-sonosapi-stream:s1", "", "", ""))
	second := didlDoc(didlItemXML("FV:2/1", "FV:2", "Second", "object.item.audioItem.audioBroadcast", "x-sonosapi-stream:s2", "", "", ""))

	var starts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readAll(r)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		args := parseArgs(t, body, "Browse")
		start := argValue(args, "StartingIndex")
		starts = append(starts, start)

		switch start {
		case "0":
			browseResponse(w, first, "100", "101")
		case "100":
			browseResponse(w, second, "1", "101")
		default:
			t.Fatalf("unexpected StartingIndex %q", start)
		}
	}))
	t.Cleanup(server.Close)
	client := New(strings.TrimPrefix(server.URL, "http://"))

	items, err := client.Browse(context.Background(), FavouritesObjectID)
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	if len(starts) != 2 {
		t.Fatalf("requests = %v, want 2 pages", starts)
	}
	if len(items) != 2 || items[0].Title != "First" || items[1].Title != "Second" {
		t.Fatalf("items = %+v", items)
	}
}

// A page shorter than RequestedCount ends the browse even when TotalMatches
// claims there is more - a disagreeing count must not spin this forever
// asking for a page that will never come, the same rule woodhouse-bravia's
// channel paging follows.
func TestBrowseStopsOnShortPageDespiteTotalMatches(t *testing.T) {
	only := didlDoc(didlItemXML("FV:2/0", "FV:2", "Only", "object.item.audioItem.audioBroadcast", "x-sonosapi-stream:s1", "", "", ""))
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		browseResponse(w, only, "1", "5")
	}))
	t.Cleanup(server.Close)
	client := New(strings.TrimPrefix(server.URL, "http://"))

	items, err := client.Browse(context.Background(), FavouritesObjectID)
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	if calls != 1 {
		t.Errorf("requests = %d, want 1 - a short page must end the browse", calls)
	}
	if len(items) != 1 {
		t.Errorf("items = %+v, want 1", items)
	}
}

// PlayDirect must pick out radio and streams, line-in and TV by URI scheme,
// and an audiobook by class alone - a queued music track or a playlist
// container must not be classified as either.
func TestPlayDirectClassification(t *testing.T) {
	cases := []struct {
		name string
		item Item
		want bool
	}{
		{"radio stream", Item{URI: "x-sonosapi-stream:s1"}, true},
		{"radio station", Item{URI: "x-sonosapi-radio:s1"}, true},
		{"hls stream", Item{URI: "x-sonosapi-hls:s1"}, true},
		{"mp3 radio", Item{URI: "x-rincon-mp3radio:s1"}, true},
		{"sonos program stream", Item{URI: "x-sonosprog-http:s1"}, true},
		{"line-in", Item{URI: "x-rincon-stream:RINCON_000AKITCHEN01400"}, true},
		{"tv", Item{URI: "x-sonos-htastream:RINCON_000AKITCHEN01400"}, true},
		{"queued music track", Item{URI: "x-file-cifs://192.0.2.50/share/track.mp3", Class: "object.item.audioItem.musicTrack"}, false},
		{"playlist", Item{URI: "file:///jffs/settings/savedqueues.rsq#1", Class: "object.container.playlistContainer"}, false},
		{"audiobook classified by class alone", Item{URI: "x-file-cifs://192.0.2.50/share/book.m4b", Class: "object.item.audioItem.audioBook"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.item.PlayDirect(); got != tc.want {
				t.Errorf("PlayDirect() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A playlist has no r:resMD, so metadata() must build the minimal document
// SoCo sends - and an ampersand in the title must not produce a document that
// fails to parse.
func TestPlaylistMetadataEscapesTitle(t *testing.T) {
	item := Item{ID: "SQ:3", Title: "Rock & Roll"}
	doc := item.metadata()
	if strings.Contains(doc, "Rock & Roll") {
		t.Fatalf("metadata = %s, title was not escaped", doc)
	}
	if !strings.Contains(doc, "Rock &amp; Roll") {
		t.Errorf("metadata = %s, want the ampersand escaped", doc)
	}
	var parsed struct {
		XMLName xml.Name `xml:"DIDL-Lite"`
		Class   string   `xml:"item>class"`
	}
	if err := xml.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("metadata produced invalid XML: %v", err)
	}
	if parsed.Class != "object.container.playlistContainer" {
		t.Errorf("class = %q", parsed.Class)
	}
}

// A favourite's r:resMD carries a document round-tripped verbatim, not the
// minimal one metadata() builds for a playlist.
func TestFavouriteMetadataUsesResMDVerbatim(t *testing.T) {
	const resMD = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<item id="R1" parentID="FV:2" restricted="true"><dc:title>Radio Station</dc:title>` +
		`<upnp:class>object.item.audioItem.audioBroadcast</upnp:class></item></DIDL-Lite>`
	item := Item{ID: "FV:2/1", Title: "Radio Station", Metadata: resMD}
	if got := item.metadata(); got != resMD {
		t.Errorf("metadata() = %s, want the resMD document verbatim", got)
	}
}

// A radio favourite plays directly: SetAVTransportURI then Play, with the
// favourite's own r:resMD sent back as CurrentURIMetaData verbatim - never
// touching the queue.
func TestPlayItemDirectPathSendsResMDVerbatim(t *testing.T) {
	const resMD = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<item id="R1" parentID="FV:2" restricted="true"><dc:title>Radio Station</dc:title>` +
		`<upnp:class>object.item.audioItem.audioBroadcast</upnp:class></item></DIDL-Lite>`
	item := Item{
		ID:       "FV:2/1",
		Title:    "Radio Station",
		Class:    "object.item.audioItem.audioBroadcast",
		URI:      "x-sonosapi-stream:s1",
		Metadata: resMD,
	}
	client, calls := actionServer(t, AVTransport, map[string]string{
		"SetAVTransportURI": "",
		"Play":              "",
	}, nil)

	if err := client.PlayItem(context.Background(), item, "RINCON_000ACOORD001400"); err != nil {
		t.Fatalf("PlayItem: %v", err)
	}
	if len(*calls) != 2 || (*calls)[0].action != "SetAVTransportURI" || (*calls)[1].action != "Play" {
		t.Fatalf("calls = %+v, want SetAVTransportURI then Play only - no queue path for a direct item", *calls)
	}
	wantArgs(t, (*calls)[0].args,
		Arg{"InstanceID", "0"},
		Arg{"CurrentURI", item.URI},
		Arg{"CurrentURIMetaData", resMD},
	)
}

// A playlist plays through the queue: RemoveAllTracksFromQueue,
// AddURIToQueue with the exact argument order and its metadata verbatim,
// SetAVTransportURI to the coordinator's x-rincon-queue: URI, Seek to track
// 1, then Play.
func TestPlayItemQueuePathSendsResMDVerbatimAndCorrectArgOrder(t *testing.T) {
	const resMD = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<item id="S1" parentID="FV:2" restricted="true"><dc:title>Archived Track</dc:title>` +
		`<upnp:class>object.item.audioItem.musicTrack</upnp:class></item></DIDL-Lite>`
	item := Item{
		ID:       "FV:2/3",
		Title:    "Archived Track",
		Class:    "object.item.audioItem.musicTrack",
		URI:      "x-file-cifs://192.0.2.50/share/track.mp3",
		Metadata: resMD,
	}
	client, calls := actionServer(t, AVTransport, map[string]string{
		"RemoveAllTracksFromQueue": "",
		"AddURIToQueue":            "<FirstTrackNumberEnqueued>1</FirstTrackNumberEnqueued><NumTracksAdded>1</NumTracksAdded><NewQueueLength>1</NewQueueLength>",
		"SetAVTransportURI":        "",
		"Seek":                     "",
		"Play":                     "",
	}, nil)

	if err := client.PlayItem(context.Background(), item, "RINCON_000ACOORD001400"); err != nil {
		t.Fatalf("PlayItem: %v", err)
	}

	wantActions := []string{"RemoveAllTracksFromQueue", "AddURIToQueue", "SetAVTransportURI", "Seek", "Play"}
	if len(*calls) != len(wantActions) {
		t.Fatalf("calls = %+v, want %v", *calls, wantActions)
	}
	for i, want := range wantActions {
		if (*calls)[i].action != want {
			t.Errorf("call %d = %q, want %q", i, (*calls)[i].action, want)
		}
	}

	wantArgs(t, (*calls)[1].args,
		Arg{"InstanceID", "0"},
		Arg{"EnqueuedURI", item.URI},
		Arg{"EnqueuedURIMetaData", resMD},
		Arg{"DesiredFirstTrackNumberEnqueued", "0"},
		Arg{"EnqueueAsNext", "0"},
	)
	wantArgs(t, (*calls)[2].args,
		Arg{"InstanceID", "0"},
		Arg{"CurrentURI", "x-rincon-queue:RINCON_000ACOORD001400#0"},
		Arg{"CurrentURIMetaData", ""},
	)
	wantArgs(t, (*calls)[3].args,
		Arg{"InstanceID", "0"}, Arg{"Unit", "TRACK_NR"}, Arg{"Target", "1"},
	)
}

// A queue that is already empty answers RemoveAllTracksFromQueue with 804,
// which is the state PlayItem wanted anyway - it must proceed rather than
// fail.
func TestPlayItemProceedsWhenQueueAlreadyEmpty(t *testing.T) {
	item := Item{
		ID: "SQ:1", Title: "Empty Queue Playlist",
		Class: "object.container.playlistContainer",
		URI:   "file:///jffs/settings/savedqueues.rsq#1",
	}
	client, calls := actionServer(t, AVTransport, map[string]string{
		"AddURIToQueue":     "<FirstTrackNumberEnqueued>1</FirstTrackNumberEnqueued>",
		"SetAVTransportURI": "",
		"Seek":              "",
		"Play":              "",
	}, map[string]int{"RemoveAllTracksFromQueue": 804})

	if err := client.PlayItem(context.Background(), item, "RINCON_000ACOORD001400"); err != nil {
		t.Fatalf("PlayItem: %v", err)
	}
	if len(*calls) != 5 {
		t.Fatalf("calls = %+v, want all five steps despite the 804", *calls)
	}
}

// 804 on RemoveAllTracksFromQueue is swallowed as success...
func TestRemoveAllTracksSwallows804(t *testing.T) {
	client, calls := actionServer(t, AVTransport, nil, map[string]int{"RemoveAllTracksFromQueue": 804})
	if err := client.removeAllTracks(context.Background()); err != nil {
		t.Fatalf("removeAllTracks: %v, want 804 swallowed as success", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %+v", *calls)
	}
}

// ...but any other fault is not, and must still fail PlayItem.
func TestRemoveAllTracksPropagatesOtherFaults(t *testing.T) {
	client, _ := actionServer(t, AVTransport, nil, map[string]int{"RemoveAllTracksFromQueue": FaultCodeActionFailed})
	err := client.removeAllTracks(context.Background())
	if !errors.Is(err, ErrActionFailed) {
		t.Fatalf("err = %v, want ErrActionFailed", err)
	}

	item := Item{ID: "SQ:1", Title: "Broken", Class: "object.container.playlistContainer", URI: "file:///x#1"}
	fullClient, _ := actionServer(t, AVTransport, nil, map[string]int{"RemoveAllTracksFromQueue": FaultCodeActionFailed})
	if err := fullClient.PlayItem(context.Background(), item, "RINCON_000ACOORD001400"); !errors.Is(err, ErrActionFailed) {
		t.Errorf("PlayItem err = %v, want ErrActionFailed", err)
	}
}
