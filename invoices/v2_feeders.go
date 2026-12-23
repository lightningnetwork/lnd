package invoices

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/chainntnfs"
)

// v2MailboxSize is the size of the mailbox of the registry actor. Every sender
// waits for its answer, so a small mailbox is enough.
const v2MailboxSize = 20

// startActor starts the actor. It is only called through begun.
func (r *registryV2) startActor() {
	act, err := actor.NewActor(actor.ActorConfig[v2Msg, struct{}]{
		ID:          "invoice-registry",
		Behavior:    r,
		MailboxSize: v2MailboxSize,
	})
	if err != nil {
		log.Errorf("Unable to create the invoice registry actor: %v",
			err)

		return
	}
	r.act = act
	act.Start()
}

// start restores what the rows say, and starts the feeders. The registry can
// serve requests before that.
func (r *registryV2) start(ctx context.Context) error {
	restore := &v2Restore{}
	if err := r.ask(restore); err != nil {
		return err
	}
	if restore.err != nil {
		return restore.err
	}

	if err := r.reg.startSettleFinalizer(ctx, nil); err != nil {
		return err
	}

	if err := r.startBlocks(); err != nil {
		return err
	}
	r.reg.wg.Add(1)
	go r.wakeLoop()

	if r.reg.cfg.GcCanceledInvoicesOnStartup {
		log.Infof("Deleting canceled invoices")
		if err := r.reg.idb.DeleteCanceledInvoices(ctx); err != nil {
			log.Warnf("Deleting canceled invoices failed: %v", err)

			return err
		}
	}

	return nil
}

// stop stops the actor after its current message. The feeders and clients are
// gone by then.
func (r *registryV2) stop() {
	r.cancel()

	// If there was no message yet, then no later one starts the actor.
	r.begun.Do(func() {})
	if r.act == nil {
		return
	}

	err := r.act.StopAndWait(context.Background())
	if err != nil {
		log.Errorf("Unable to stop the invoice registry actor: %v", err)
	}
}

// startBlocks starts to feed the block heights to the actor.
func (r *registryV2) startBlocks() error {
	watcher := r.reg.expiryWatcher
	blocks, err := watcher.notifier.RegisterBlockEpochNtfn(
		&chainntnfs.BlockEpoch{
			Height: int32(watcher.currentHeight),
			Hash:   watcher.currentHash,
		},
	)
	if err != nil {
		return fmt.Errorf("unable to subscribe to blocks: %w", err)
	}

	r.reg.wg.Add(1)
	go func() {
		defer r.reg.wg.Done()
		defer blocks.Cancel()

		height := watcher.currentHeight
		for {
			if err := r.ask(&v2Block{height: height}); err != nil {
				return
			}

			select {
			case block, ok := <-blocks.Epochs:
				if !ok {
					log.Debugf("Block notifications ended")
					return
				}
				height = uint32(block.Height)

			case <-r.reg.quit:
				return
			}
		}
	}()

	return nil
}

// wakeLoop wakes the actor when the next entry is due.
func (r *registryV2) wakeLoop() {
	defer r.reg.wg.Done()

	var at uint64
	for {
		var tick <-chan time.Time
		if at != 0 {
			tick = r.reg.cfg.Clock.TickAt(
				time.Unix(0, int64(min(at, math.MaxInt64))),
			)
		}

		select {
		case at = <-r.wakes:

		// The actor publishes the next time before it answers.
		case <-tick:
			at = 0
			if err := r.ask(&v2Wakeup{}); err != nil {
				return
			}

		case <-r.reg.quit:
			return
		}
	}
}

// pendingKeys returns the HTLCs that wait for their final outcome.
func (r *registryV2) pendingKeys() []CircuitKey {
	var keys []CircuitKey
	err := r.ask(&v2Call{call: func() {
		keys = slices.SortedFunc(
			maps.Keys(r.pending), compareKeys,
		)
	}})
	if err != nil {
		return nil
	}

	return keys
}
