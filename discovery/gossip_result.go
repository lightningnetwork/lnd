package discovery

import (
	"context"
	"sync"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/fn/v2"
)

// completeGossipResult resolves a gossip processing promise with the provided
// error value. A nil error indicates successful processing. This function is
// safe to call multiple times; only the first call takes effect.
//
// NOTE: The error is wrapped via fn.Ok (the "success" side of Result), so
// AwaitGossipResult can distinguish gossip errors from context cancellation.
func completeGossipResult(p actor.Promise[error], err error) {
	if p == nil {
		return
	}

	actor.CompleteWith(p, err)
}

// AwaitGossipResult blocks until the gossip processing future resolves or the
// provided context is cancelled. It returns the gossip processing error on
// success, or a context cancellation error if the context expired first.
func AwaitGossipResult(ctx context.Context, f actor.Future[error]) error {
	gossipErr, ctxErr := actor.AwaitFuture[error](ctx, f)
	if ctxErr != nil {
		return ctxErr
	}

	return gossipErr
}

// trackedPromise is a promise for the result of processing a gossip message
// which also reports that result to whoever tracks the message.
type trackedPromise struct {
	actor.Promise[error]

	// onResult is called once with the error the message was processed
	// with, if any, before the promise is completed. Whoever waits for
	// the future of the promise therefore finds the result reported.
	onResult func(error)

	reported sync.Once
}

// Complete attempts to set the result of the future. The first result it is
// called with is reported.
func (p *trackedPromise) Complete(result fn.Result[error]) bool {
	p.reported.Do(func() {
		gossipErr, err := result.Unpack()
		if err == nil {
			err = gossipErr
		}

		p.onResult(err)
	})

	return p.Promise.Complete(result)
}
