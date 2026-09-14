package player

import (
	"slices"
	"testing"

	"github.com/jimjibone/woodhouse-sonos/sonos"
)

var exampleFavourites = []sonos.Item{
	{ID: "FV:2/0", ParentID: "FV:2", Title: "Kitchen Radio", Class: "object.item.audioItem.audioBroadcast", URI: "x-sonosapi-stream:s1"},
	{ID: "FV:2/1", ParentID: "FV:2", Title: "Rock & Roll", Class: "object.item.audioItem.audioBroadcast", URI: "x-sonosapi-stream:s2"},
}

var examplePlaylists = []sonos.Item{
	{ID: "SQ:1", ParentID: "SQ:", Title: "Dinner Party", Class: "object.container.playlistContainer", URI: "file:///jffs/settings/savedqueues.rsq#1"},
}

func TestLibraryRoundTrip(t *testing.T) {
	store := newMemStore()
	if err := SaveLibrary(store, exampleFavourites, examplePlaylists); err != nil {
		t.Fatalf("SaveLibrary: %v", err)
	}
	favourites, playlists, err := LoadLibrary(store)
	if err != nil {
		t.Fatalf("LoadLibrary: %v", err)
	}
	if !sameLibrary(favourites, exampleFavourites) {
		t.Errorf("favourites = %+v, want %+v", favourites, exampleFavourites)
	}
	if !sameLibrary(playlists, examplePlaylists) {
		t.Errorf("playlists = %+v, want %+v", playlists, examplePlaylists)
	}
}

// A bridge that has never browsed the library is not an error.
func TestLoadLibraryEmpty(t *testing.T) {
	favourites, playlists, err := LoadLibrary(newMemStore())
	if err != nil {
		t.Fatalf("LoadLibrary: %v", err)
	}
	if favourites != nil || playlists != nil {
		t.Errorf("favourites = %+v, playlists = %+v, want both nil", favourites, playlists)
	}
}

func TestLoadLibraryCorrupt(t *testing.T) {
	store := newMemStore()
	_ = store.Set(libraryKey, []byte("not json"))
	if _, _, err := LoadLibrary(store); err == nil {
		t.Fatal("want an error for an unparseable record")
	}
}

func TestSameLibrary(t *testing.T) {
	if !sameLibrary(exampleFavourites, exampleFavourites) {
		t.Error("a list should equal itself")
	}
	renamed := append([]sonos.Item(nil), exampleFavourites...)
	renamed[0].Title = "Snug Radio"
	if sameLibrary(exampleFavourites, renamed) {
		t.Error("a renamed favourite should count as a change")
	}
	if sameLibrary(exampleFavourites, examplePlaylists) {
		t.Error("different-length lists must not compare equal")
	}
}

// recordLibrary must not rewrite the store when the browse found nothing new
// - the same short circuit remember applies in known.go.
func TestRecordLibrarySkipsUnchangedWrite(t *testing.T) {
	store := newMemStore()
	m := &Manager{store: store, devices: make(map[string]*Device), log: testLog()}

	m.recordLibrary(exampleFavourites, examplePlaylists)
	if got := store.writes(libraryKey); got != 1 {
		t.Fatalf("writes after first recordLibrary = %d, want 1", got)
	}

	m.recordLibrary(exampleFavourites, examplePlaylists)
	if got := store.writes(libraryKey); got != 1 {
		t.Errorf("writes after an unchanged recordLibrary = %d, want 1 (no rewrite)", got)
	}

	changed := append([]sonos.Item(nil), exampleFavourites...)
	changed[0].Title = "Snug Radio"
	m.recordLibrary(changed, examplePlaylists)
	if got := store.writes(libraryKey); got != 2 {
		t.Errorf("writes after a changed recordLibrary = %d, want 2", got)
	}
}

// recordLibrary must push the lists it was given onto every device it knows
// about, whether or not the store write was skipped.
func TestRecordLibraryAppliesToEveryDevice(t *testing.T) {
	m := &Manager{store: newMemStore(), devices: make(map[string]*Device), log: testLog()}
	dev := NewDevice(exampleKnownDevice, noCoordinator, noRoom, nil)
	t.Cleanup(dev.Bridged().Close)
	m.devices[dev.ID()] = dev

	m.recordLibrary(exampleFavourites, examplePlaylists)

	if got := dev.favouritesPlay.Pb().GetEnum().GetOptions(); !slices.Equal(got, []string{"Kitchen Radio", "Rock & Roll"}) {
		t.Errorf("favourites options = %v", got)
	}
	if got := dev.playlistsPlay.Pb().GetEnum().GetOptions(); !slices.Equal(got, []string{"Dinner Party"}) {
		t.Errorf("playlists options = %v", got)
	}
}
