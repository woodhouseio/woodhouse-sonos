package player

import (
	"encoding/json"
	"fmt"
	"sort"
)

// knownKey is where the players this bridge has already met are recorded.
//
// One key holds them all because the store cannot be enumerated - it offers
// only get, set and delete - so there would be no way to find per-player keys
// again on the next run. Mirrors woodhouse-bravia's "bravia.known".
const knownKey = "sonos.known"

// Known is what this bridge remembers about a player between runs.
//
// household.Player carries none of the description-document fields - model,
// serial, software version - and household itself starts from nothing on
// every run, so a player switched off at the wall would otherwise vanish
// from woodhouse the moment the process restarts. This is published straight
// away, offline, until the household proves the player is there.
//
// HasBattery is recorded separately from the rest because a battery service
// cannot be added to a device after construction (see NewDevice): a restored
// portable has to know before NewDevice is ever called, and household will
// not say so again until it rediscovers the player.
type Known struct {
	ID              string `json:"id"`
	ZoneName        string `json:"zoneName"`
	Address         string `json:"address,omitempty"`
	Location        string `json:"location,omitempty"`
	ModelName       string `json:"modelName,omitempty"`
	ModelNumber     string `json:"modelNumber,omitempty"`
	SerialNumber    string `json:"serialNumber,omitempty"`
	SoftwareVersion string `json:"softwareVersion,omitempty"`
	HasBattery      bool   `json:"hasBattery,omitempty"`
}

// LoadKnown returns the players recorded by SaveKnown, or nothing when the
// bridge has never seen one.
func LoadKnown(store Store) ([]Known, error) {
	if store == nil || !store.Has(knownKey) {
		return nil, nil
	}
	raw, err := store.Get(knownKey)
	if err != nil {
		return nil, fmt.Errorf("read known players: %w", err)
	}
	var known []Known
	if err := json.Unmarshal(raw, &known); err != nil {
		return nil, fmt.Errorf("parse known players: %w", err)
	}
	return known, nil
}

// SaveKnown records the players this bridge has met, ordered by RINCON so an
// unchanged sweep writes an unchanged file.
func SaveKnown(store Store, known []Known) error {
	if store == nil {
		return nil
	}
	ordered := append([]Known(nil), known...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	raw, err := json.MarshalIndent(ordered, "", "  ")
	if err != nil {
		return fmt.Errorf("encode known players: %w", err)
	}
	if err := store.Set(knownKey, append(raw, '\n')); err != nil {
		return fmt.Errorf("save known players: %w", err)
	}
	return nil
}

// sameKnown reports whether two records describe the player identically, so
// an unchanged sweep does not rewrite the store.
func sameKnown(a, b Known) bool {
	return a == b
}
