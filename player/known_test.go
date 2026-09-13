package player

import (
	"errors"
	"sync"
	"testing"
)

// memStore is a Store in memory. Writes are counted, so a test can tell
// "wrote the same thing again" from "left it alone".
type memStore struct {
	mu      sync.Mutex
	values  map[string][]byte
	written map[string]int
}

func newMemStore() *memStore {
	return &memStore{values: map[string][]byte{}, written: map[string]int{}}
}

func (s *memStore) Set(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	s.written[key]++
	return nil
}

func (s *memStore) writes(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written[key]
}

func (s *memStore) Has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.values[key]
	return ok
}

func (s *memStore) Get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return value, nil
}

func (s *memStore) Del(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	return nil
}

var exampleKnown = Known{
	ID:              "RINCON_000E58C3A8B801400",
	ZoneName:        "Kitchen",
	Address:         "192.0.2.10:1400",
	Location:        "http://192.0.2.10:1400/xml/device_description.xml",
	ModelName:       "One SL",
	ModelNumber:     "S17",
	SerialNumber:    "00-11-22-33-44-55:B",
	SoftwareVersion: "80.1-1",
}

func TestKnownRoundTrip(t *testing.T) {
	store := newMemStore()
	if err := SaveKnown(store, []Known{exampleKnown}); err != nil {
		t.Fatalf("SaveKnown: %v", err)
	}
	got, err := LoadKnown(store)
	if err != nil {
		t.Fatalf("LoadKnown: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d players, want 1", len(got))
	}
	if got[0] != exampleKnown {
		t.Errorf("got %+v, want %+v", got[0], exampleKnown)
	}
}

// A bridge that has never met a player is not an error.
func TestLoadKnownEmpty(t *testing.T) {
	got, err := LoadKnown(newMemStore())
	if err != nil {
		t.Fatalf("LoadKnown: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d players, want none", len(got))
	}
}

func TestLoadKnownCorrupt(t *testing.T) {
	store := newMemStore()
	_ = store.Set(knownKey, []byte("not json"))
	if _, err := LoadKnown(store); err == nil {
		t.Fatal("want an error for an unparseable record")
	}
}

// The stored order must not depend on map iteration, or every run would
// rewrite the file for no reason.
func TestSaveKnownIsStable(t *testing.T) {
	second := exampleKnown
	second.ID = "RINCON_000E58C3A8B901400"
	second.ZoneName = "Study"

	first := newMemStore()
	if err := SaveKnown(first, []Known{exampleKnown, second}); err != nil {
		t.Fatalf("SaveKnown: %v", err)
	}
	reversed := newMemStore()
	if err := SaveKnown(reversed, []Known{second, exampleKnown}); err != nil {
		t.Fatalf("SaveKnown: %v", err)
	}

	a, _ := first.Get(knownKey)
	b, _ := reversed.Get(knownKey)
	if string(a) != string(b) {
		t.Error("the stored order depends on the order given")
	}
}

func TestSameKnown(t *testing.T) {
	if !sameKnown(exampleKnown, exampleKnown) {
		t.Error("a record should equal itself")
	}
	moved := exampleKnown
	moved.Address = "192.0.2.11:1400"
	if sameKnown(exampleKnown, moved) {
		t.Error("a moved address should count as a change")
	}
	renamed := exampleKnown
	renamed.ZoneName = "Snug"
	if sameKnown(exampleKnown, renamed) {
		t.Error("a rename should count as a change")
	}
}

// Manager.remember (exercised indirectly here through the store primitives it
// is built on) must not rewrite the file when nothing has changed - the
// bravia "sameTV" short circuit.
func TestSaveKnownSkipsUnchangedWrite(t *testing.T) {
	store := newMemStore()
	m := &Manager{store: store, known: make(map[string]Known), log: testLog()}

	m.remember(exampleKnown)
	if got := store.writes(knownKey); got != 1 {
		t.Fatalf("writes after first remember = %d, want 1", got)
	}

	m.remember(exampleKnown)
	if got := store.writes(knownKey); got != 1 {
		t.Errorf("writes after an unchanged remember = %d, want 1 (no rewrite)", got)
	}

	changed := exampleKnown
	changed.ZoneName = "Snug"
	m.remember(changed)
	if got := store.writes(knownKey); got != 2 {
		t.Errorf("writes after a changed remember = %d, want 2", got)
	}
}
