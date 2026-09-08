package sonos

import (
	"errors"
	"testing"
)

func TestFaultErrorKnownCode(t *testing.T) {
	fault := &Fault{Code: 701, Description: "UPnPError", Action: "Next"}
	want := "sonos: Next failed: UPnP error 701 (transition not available)"
	if got := fault.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// A code this package has no name for still gets a message, from whatever
// the player sent as its fault string.
func TestFaultErrorUnknownCode(t *testing.T) {
	fault := &Fault{Code: 999, Description: "Something odd", Action: "Foo"}
	want := "sonos: Foo failed: UPnP error 999 (Something odd)"
	if got := fault.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// Every sentinel this package defines must be reachable through the fault
// code it means, or a caller's errors.Is check silently never matches.
func TestFaultIsMapsEverySentinel(t *testing.T) {
	for code, want := range faultSentinel {
		fault := &Fault{Code: code, Action: "Test"}
		if !errors.Is(fault, want) {
			t.Errorf("code %d does not map to %v", code, want)
		}
	}
}

// A code with no sentinel of its own must not accidentally match one that
// belongs to a different code.
func TestFaultIsUnmappedCode(t *testing.T) {
	fault := &Fault{Code: 404, Action: "Test"}
	for _, sentinel := range []error{
		ErrTransitionNotAvailable, ErrNoContent, ErrIllegalSeekTarget,
		ErrSeekModeNotSupported, ErrPlayModeNotSupported, ErrInvalidArgument,
		ErrNotCoordinator, ErrActionFailed,
	} {
		if errors.Is(fault, sentinel) {
			t.Errorf("unmapped code 404 matched %v", sentinel)
		}
	}
}
