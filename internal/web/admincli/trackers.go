package admincli

import (
	"context"
	"errors"

	"github.com/skobkin/magnetico-web/internal/web/trackers"
)

// commandError turns a refused list change into a CommandError, which the
// command line prints as it is.
func commandError(err error) error {
	var refused *trackers.RefusedError
	if errors.As(err, &refused) {
		return cmdErr("%s", refused.Error())
	}
	return err
}

const trackerNote = "running web services pick this up within the configured tracker-cache-ttl\n"

func TrackerList(ctx context.Context, e *Env) error {
	list, err := e.Trackers.List(ctx)
	if err != nil {
		return err
	}
	for _, x := range list {
		e.printf("%d\t%d\t%s\n", x.Position, x.ID, x.URL)
	}
	return nil
}

func TrackerAdd(ctx context.Context, e *Env, rawURL string, position int) error {
	x, err := e.Trackers.Add(ctx, rawURL, position)
	if err != nil {
		return commandError(err)
	}
	e.printf("added tracker %d at position %d\n%s", x.ID, x.Position, trackerNote)
	return nil
}

func TrackerRemove(ctx context.Context, e *Env, ref string) error {
	x, err := e.Trackers.Remove(ctx, ref)
	if err != nil {
		return commandError(err)
	}
	e.printf("removed tracker %d (%s)\n%s", x.ID, x.URL, trackerNote)
	return nil
}

func TrackerMove(ctx context.Context, e *Env, ref string, position int) error {
	x, err := e.Trackers.Move(ctx, ref, position)
	if err != nil {
		return commandError(err)
	}
	e.printf("moved tracker %d to position %d\n%s", x.ID, x.Position, trackerNote)
	return nil
}
