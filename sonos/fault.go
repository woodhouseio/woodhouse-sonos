package sonos

import "errors"

// UPnP error codes AVTransport and RenderingControl actually send back for
// the actions this package calls. The spec defines more than these; these
// are the ones worth naming because a caller has to tell them apart from
// "the speaker is unreachable".
const (
	FaultCodeInvalidAction          = 401
	FaultCodeInvalidArgs            = 402
	FaultCodeActionFailed           = 501
	FaultCodeTransitionNotAvailable = 701
	FaultCodeNoContent              = 702
	FaultCodeSeekModeNotSupported   = 710
	FaultCodeIllegalSeekTarget      = 711
	FaultCodePlayModeNotSupported   = 712
	FaultCodeIllegalMIMEType        = 714
	FaultCodeContentBusy            = 715
	FaultCodeResourceNotFound       = 716
	FaultCodeInvalidInstanceID      = 718
	// FaultCodeNotCoordinator is what a group member answers to a transport
	// call that only its coordinator can act on.
	FaultCodeNotCoordinator = 800
	// FaultCodeQueueEmpty is what RemoveAllTracksFromQueue answers when the
	// queue already has nothing in it - the state that call wants anyway, so
	// PlayItem treats it as success rather than failure.
	FaultCodeQueueEmpty = 804
)

// Sentinel errors, so a caller can branch with errors.Is rather than
// comparing a fault's Code by hand. (*Fault).Is maps the code on the wire to
// whichever of these it means.
var (
	ErrInvalidArgument = errors.New("sonos: invalid argument")
	ErrActionFailed    = errors.New("sonos: action failed")
	// ErrTransitionNotAvailable is what a stopped queue or a line-in answers
	// to Next, Previous or Seek: there is nothing to move to, which is a
	// different problem from the speaker not answering at all.
	ErrTransitionNotAvailable = errors.New("sonos: transition not available")
	ErrNoContent              = errors.New("sonos: no content")
	ErrSeekModeNotSupported   = errors.New("sonos: seek mode not supported")
	ErrIllegalSeekTarget      = errors.New("sonos: illegal seek target")
	ErrPlayModeNotSupported   = errors.New("sonos: play mode not supported")
	// ErrNotCoordinator is what a group member answers to a transport call
	// that only its coordinator can act on.
	ErrNotCoordinator = errors.New("sonos: not a coordinator")
	// ErrQueueEmpty is what RemoveAllTracksFromQueue answers on a queue that
	// is already empty - not a failure, just the state asked for.
	ErrQueueEmpty = errors.New("sonos: queue already empty")
)

// faultMeaning names the codes worth explaining in (*Fault).Error, beyond
// what the player's own fault string says.
var faultMeaning = map[int]string{
	FaultCodeInvalidAction:          "invalid action",
	FaultCodeInvalidArgs:            "invalid args",
	FaultCodeActionFailed:           "action failed",
	FaultCodeTransitionNotAvailable: "transition not available",
	FaultCodeNoContent:              "no content",
	FaultCodeSeekModeNotSupported:   "seek mode not supported",
	FaultCodeIllegalSeekTarget:      "illegal seek target",
	FaultCodePlayModeNotSupported:   "play mode not supported",
	FaultCodeIllegalMIMEType:        "illegal MIME type",
	FaultCodeContentBusy:            "content busy",
	FaultCodeResourceNotFound:       "resource not found",
	FaultCodeInvalidInstanceID:      "invalid InstanceID",
	FaultCodeNotCoordinator:         "command not supported or not a coordinator",
	FaultCodeQueueEmpty:             "queue already empty",
}

// faultSentinel maps a wire code to the sentinel error it means. Codes with
// no entry (404 style faults that need no special handling, or ones this
// package has not met yet) are not "no error", just not one a caller has
// asked to branch on by name.
var faultSentinel = map[int]error{
	FaultCodeInvalidArgs:            ErrInvalidArgument,
	FaultCodeActionFailed:           ErrActionFailed,
	FaultCodeTransitionNotAvailable: ErrTransitionNotAvailable,
	FaultCodeNoContent:              ErrNoContent,
	FaultCodeSeekModeNotSupported:   ErrSeekModeNotSupported,
	FaultCodeIllegalSeekTarget:      ErrIllegalSeekTarget,
	FaultCodePlayModeNotSupported:   ErrPlayModeNotSupported,
	FaultCodeNotCoordinator:         ErrNotCoordinator,
	FaultCodeQueueEmpty:             ErrQueueEmpty,
}

// Is lets errors.Is(err, sonos.ErrTransitionNotAvailable) see through a
// wrapped *Fault to what its code means, without the caller working out the
// UPnP number underneath.
func (f *Fault) Is(target error) bool {
	sentinel, ok := faultSentinel[f.Code]
	return ok && sentinel == target
}
