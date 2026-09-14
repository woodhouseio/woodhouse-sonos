package sonos

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ContentDirectory serves the household's Sonos favourites and playlists.
// Both are household-wide - any player answers with the same list - unlike
// AVTransport and RenderingControl, which only make sense on the player or
// group they belong to.
var ContentDirectory = Service{
	Type:        "urn:schemas-upnp-org:service:ContentDirectory:1",
	ControlPath: "/MediaServer/ContentDirectory/Control",
	EventPath:   "/MediaServer/ContentDirectory/Event",
}

// FavouritesObjectID is where the household's Sonos favourites live.
const FavouritesObjectID = "FV:2"

// PlaylistsObjectID is where saved queues - Sonos playlists - live.
const PlaylistsObjectID = "SQ:"

// browsePageSize is RequestedCount on every Browse call. 100 keeps a large
// favourites or playlists list to a handful of requests without asking a
// player to build an enormous single response.
const browsePageSize = 100

// Item is one entry from a ContentDirectory Browse: a favourite, a playlist,
// or (recursively) whatever either of those points at.
type Item struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
	Title    string `json:"title"`
	// Class is the DIDL class, e.g. "object.item.audioItem.audioBroadcast"
	// for a favourite radio station or "object.container.playlistContainer"
	// for a playlist.
	Class string `json:"class"`
	// URI is what PlayItem loads: the entry's res. For a playlist that is
	// the player's own saved-queue file, "file:///jffs/settings/savedqueues.rsq#N".
	URI         string `json:"uri,omitempty"`
	AlbumArtURI string `json:"albumArtUri,omitempty"`
	// Description is r:description - a favourite's subtitle in the app, e.g.
	// the station's genre.
	Description string `json:"description,omitempty"`
	// Metadata is r:resMD, unescaped once - the DIDL-Lite document
	// describing what the favourite points at. It is empty for a playlist,
	// which carries no r:resMD of its own; metadata() builds the minimal
	// document SoCo sends in that case.
	Metadata string `json:"metadata,omitempty"`
}

// directSchemes are URI schemes played straight to AVTransport rather than
// through the queue: radio and streams, plus line-in and TV, should either
// of those ever turn up as a favourite.
var directSchemes = map[string]bool{
	"x-sonosapi-stream": true,
	"x-sonosapi-radio":  true,
	"x-sonosapi-hls":    true,
	"x-rincon-mp3radio": true,
	"x-sonosprog-http":  true,
	"pndrradio":         true,
	"aac":               true,
	"hls-radio":         true,
	"x-rincon-stream":   true,
	"x-sonos-htastream": true,
}

// PlayDirect reports whether i should be sent straight to
// SetAVTransportURI/Play, rather than loaded into the queue with
// RemoveAllTracksFromQueue/AddURIToQueue.
//
// An audiobook is on this list even though its class carries no scheme of
// its own to check: Sonos plays one from a session that tracks the
// listener's place in the book, not a slot in an ordinary queue, so queuing
// it alongside music tracks would lose that position.
func (i Item) PlayDirect() bool {
	if i.Class == "object.item.audioItem.audioBook" {
		return true
	}
	scheme, _, found := strings.Cut(i.URI, ":")
	return found && directSchemes[scheme]
}

// escapeXMLText runs s through the same escaping soapRequest uses for
// argument values, for building the DIDL-Lite this package writes rather
// than parses.
func escapeXMLText(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// playlistMetadataFormat is the minimal DIDL-Lite document SoCo has always
// sent for a playlist, which carries no r:resMD of its own - see metadata.
const playlistMetadataFormat = `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
	`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" ` +
	`xmlns:r="urn:schemas-rinconnetworks-com:metadata-1-0/" ` +
	`xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/">` +
	`<item id="%s" parentID="SQ:" restricted="true"><dc:title>%s</dc:title>` +
	`<upnp:class>object.container.playlistContainer</upnp:class>` +
	`<desc id="cdudn" nameSpace="urn:schemas-rinconnetworks-com:metadata-1-0/">RINCON_AssociatedZPUDN</desc>` +
	`</item></DIDL-Lite>`

// metadata is what PlayItem sends as CurrentURIMetaData/EnqueuedURIMetaData.
//
// A favourite's r:resMD is sent back verbatim - Home Assistant and
// node-sonos-discovery both do exactly that, and nothing else describes what
// the favourite points at as completely. A playlist has no r:resMD, so the
// minimal document SoCo builds is used instead; its title is escaped
// properly rather than interpolated raw, since a playlist called
// "Rock & Roll" would otherwise break the document PlayItem sends.
func (i Item) metadata() string {
	if i.Metadata != "" {
		return i.Metadata
	}
	return fmt.Sprintf(playlistMetadataFormat, escapeXMLText(i.ID), escapeXMLText(i.Title))
}

// didlLibraryDoc is a Browse result: a flat list of items and containers,
// mirroring the shape parseMetadata already reads in transport.go. Class,
// title and the rest are matched by local name regardless of the dc:/upnp:/
// r: prefix a player happens to use, the same as that type.
type didlLibraryDoc struct {
	Items      []didlLibraryEntry `xml:"item"`
	Containers []didlLibraryEntry `xml:"container"`
}

type didlLibraryEntry struct {
	ID          string `xml:"id,attr"`
	ParentID    string `xml:"parentID,attr"`
	Title       string `xml:"title"`
	Class       string `xml:"class"`
	AlbumArtURI string `xml:"albumArtURI"`
	Res         string `xml:"res"`
	Description string `xml:"description"`
	ResMD       string `xml:"resMD"`
}

// itemFromDIDL converts one parsed entry, resolving relative album art
// against c the same way parseMetadata does.
func (c *Client) itemFromDIDL(e didlLibraryEntry) Item {
	return Item{
		ID:          e.ID,
		ParentID:    e.ParentID,
		Title:       strings.TrimSpace(e.Title),
		Class:       strings.TrimSpace(e.Class),
		URI:         strings.TrimSpace(e.Res),
		AlbumArtURI: c.resolveArt(strings.TrimSpace(e.AlbumArtURI)),
		Description: strings.TrimSpace(e.Description),
		Metadata:    strings.TrimSpace(e.ResMD),
	}
}

// parseBrowseResult reads one page of a Browse response.
func (c *Client) parseBrowseResult(raw string) ([]Item, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var doc didlLibraryDoc
	if err := xml.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("parse browse result: %w", err)
	}
	items := make([]Item, 0, len(doc.Items)+len(doc.Containers))
	for _, e := range doc.Items {
		items = append(items, c.itemFromDIDL(e))
	}
	for _, e := range doc.Containers {
		items = append(items, c.itemFromDIDL(e))
	}
	return items, nil
}

// Browse lists the direct children of objectID, paging with RequestedCount
// 100 until TotalMatches is satisfied.
//
// A page shorter than requested ends the browse even when TotalMatches
// disagrees, the same rule woodhouse-bravia's channel paging follows - a
// player that miscounts must not be trusted to spin this forever asking for
// more that will never come.
func (c *Client) Browse(ctx context.Context, objectID string) ([]Item, error) {
	var items []Item
	start := 0
	for {
		var resp struct {
			Result         string `xml:"Result"`
			NumberReturned string `xml:"NumberReturned"`
			TotalMatches   string `xml:"TotalMatches"`
		}
		args := []Arg{
			{Name: "ObjectID", Value: objectID},
			{Name: "BrowseFlag", Value: "BrowseDirectChildren"},
			{Name: "Filter", Value: "*"},
			{Name: "StartingIndex", Value: strconv.Itoa(start)},
			{Name: "RequestedCount", Value: strconv.Itoa(browsePageSize)},
			{Name: "SortCriteria", Value: ""},
		}
		if err := c.Call(ctx, ContentDirectory, "Browse", args, &resp); err != nil {
			return nil, err
		}
		page, err := c.parseBrowseResult(resp.Result)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)

		returned, _ := strconv.Atoi(resp.NumberReturned)
		total, _ := strconv.Atoi(resp.TotalMatches)
		start += returned
		if returned == 0 || returned < browsePageSize || start >= total {
			return items, nil
		}
	}
}

// Favourites lists the household's Sonos favourites. Household-wide: any
// player returns the same list.
func (c *Client) Favourites(ctx context.Context) ([]Item, error) {
	return c.Browse(ctx, FavouritesObjectID)
}

// Playlists lists the household's saved queues (Sonos playlists).
// Household-wide, the same as Favourites.
func (c *Client) Playlists(ctx context.Context) ([]Item, error) {
	return c.Browse(ctx, PlaylistsObjectID)
}

// removeAllTracks empties the queue before PlayItem loads one through it.
// FaultCodeQueueEmpty is what a player answers when the queue already has
// nothing in it - the state this call wants anyway, so it is swallowed
// rather than treated as failure.
func (c *Client) removeAllTracks(ctx context.Context) error {
	err := c.Call(ctx, AVTransport, "RemoveAllTracksFromQueue", []Arg{{Name: "InstanceID", Value: "0"}}, nil)
	if errors.Is(err, ErrQueueEmpty) {
		return nil
	}
	return err
}

// PlayItem plays item on c, which the caller must already have resolved to
// the group's coordinator - the same rule Play and Next follow, since a
// member accepts either path's calls and does nothing useful with them.
//
// coordinatorID is the coordinator's own RINCON, needed to build the
// x-rincon-queue: URI the queue path plays back through - it cannot be read
// off c, which is nothing but an address.
func (c *Client) PlayItem(ctx context.Context, item Item, coordinatorID string) error {
	metadata := item.metadata()

	if item.PlayDirect() {
		args := []Arg{
			{Name: "InstanceID", Value: "0"},
			{Name: "CurrentURI", Value: item.URI},
			{Name: "CurrentURIMetaData", Value: metadata},
		}
		if err := c.Call(ctx, AVTransport, "SetAVTransportURI", args, nil); err != nil {
			return err
		}
		return c.Play(ctx)
	}

	if err := c.removeAllTracks(ctx); err != nil {
		return err
	}
	addArgs := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "EnqueuedURI", Value: item.URI},
		{Name: "EnqueuedURIMetaData", Value: metadata},
		{Name: "DesiredFirstTrackNumberEnqueued", Value: "0"},
		{Name: "EnqueueAsNext", Value: "0"},
	}
	if err := c.Call(ctx, AVTransport, "AddURIToQueue", addArgs, nil); err != nil {
		return err
	}
	queueArgs := []Arg{
		{Name: "InstanceID", Value: "0"},
		{Name: "CurrentURI", Value: "x-rincon-queue:" + coordinatorID + "#0"},
		{Name: "CurrentURIMetaData", Value: ""},
	}
	if err := c.Call(ctx, AVTransport, "SetAVTransportURI", queueArgs, nil); err != nil {
		return err
	}
	if err := c.SeekTrack(ctx, 1); err != nil {
		return err
	}
	return c.Play(ctx)
}
