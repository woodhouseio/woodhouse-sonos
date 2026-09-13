package player

import (
	"context"
	"errors"
	"fmt"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v1/clients"
	"github.com/jimjibone/woodhouse-sonos/sonos"
)

// actionTimeout bounds one user-initiated command. A transport call can wait
// on a coordinator that is itself slow to answer, so this is generous next to
// household's own DefaultTimeout.
const actionTimeout = 30 * time.Second

// actionRouter dispatches an action to a handler per attribute.
//
// The SDK's per-attribute OnAction callbacks return nothing, so a refusal
// there reaches the user as silence. Handling the action at service level
// instead lets the error travel back as an ActionResponse - see
// woodhouse-bravia's tv/action.go, which this mirrors exactly.
type actionRouter map[string]func(context.Context, *clientsapi.Value) error

func (r actionRouter) handle(ctx context.Context, req *clientsapi.ActionRequest) error {
	values := req.GetValues()
	if len(values) == 0 {
		return fmt.Errorf("action for %q carried no values", req.GetServiceId())
	}
	for _, value := range values {
		handler, ok := r[value.GetId()]
		if !ok {
			return fmt.Errorf("%q has no attribute %q", req.GetServiceId(), value.GetId())
		}
		if err := handler(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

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
