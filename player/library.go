package player

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

// libraryKey is where the household's favourites and playlists are cached
// between runs. One key holds both lists, for the same reason knownKey holds
// every player: the store offers only get, set and delete, so there is no way
// to enumerate per-list keys again on the next run.
const libraryKey = "sonos.library"

// storedLibrary is libraryKey's JSON shape.
type storedLibrary struct {
	Favourites []sonos.Item `json:"favourites,omitempty"`
	Playlists  []sonos.Item `json:"playlists,omitempty"`
}

// LoadLibrary returns the favourites and playlists cached by SaveLibrary, or
// two nil slices when nothing has ever been cached.
func LoadLibrary(store Store) ([]sonos.Item, []sonos.Item, error) {
	if store == nil || !store.Has(libraryKey) {
		return nil, nil, nil
	}
	raw, err := store.Get(libraryKey)
	if err != nil {
		return nil, nil, fmt.Errorf("read favourites and playlists: %w", err)
	}
	var lib storedLibrary
	if err := json.Unmarshal(raw, &lib); err != nil {
		return nil, nil, fmt.Errorf("parse favourites and playlists: %w", err)
	}
	return lib.Favourites, lib.Playlists, nil
}

// SaveLibrary records the household's favourites and playlists, so a restart
// does not leave both pickers empty until a player is reachable again.
func SaveLibrary(store Store, favourites, playlists []sonos.Item) error {
	if store == nil {
		return nil
	}
	raw, err := json.MarshalIndent(storedLibrary{Favourites: favourites, Playlists: playlists}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode favourites and playlists: %w", err)
	}
	if err := store.Set(libraryKey, append(raw, '\n')); err != nil {
		return fmt.Errorf("save favourites and playlists: %w", err)
	}
	return nil
}

// sameLibrary reports whether two item lists are identical, in order - so a
// refresh that found nothing new does not rewrite the store. sonos.Item holds
// only strings, so slices.Equal is exact equality, not a deep comparison
// hiding a pointer somewhere.
func sameLibrary(a, b []sonos.Item) bool {
	return slices.Equal(a, b)
}
