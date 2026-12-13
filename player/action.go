package player

import (
	"errors"
	"time"

	"github.com/woodhouseio/woodhouse-sonos/sonos"
)

// actionTimeout bounds one user-initiated command. A transport call can wait
// on a coordinator that is itself slow to answer, so this is generous next to
// household's own DefaultTimeout.
const actionTimeout = 30 * time.Second

// describeActionError turns a sonos fault into something a user can act on.
// 701 on its own just says "UPnP error 701 (transition not available)",
// which means nothing to someone who pressed skip - see sonos/fault.go for
// the sentinels this branches on.
func describeActionError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, sonos.ErrTransitionNotAvailable):
		return errors.New("nothing to skip to: the queue is stopped, or this source has no track list")
	case errors.Is(err, sonos.ErrNotCoordinator):
		return errors.New("this player's coordinator changed mid-action; try again")
	case errors.Is(err, sonos.ErrNoContent):
		return errors.New("nothing loaded to control")
	}
	return err
}
