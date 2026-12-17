package app

import (
	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
)

// Only immutable routing and transport identity are retained. The payload is
// the accepted command.Request, never a later read of a writable OPC variable.
type queuedCommandDispatch struct {
	route  commandRoute
	target lowerCommandTarget
}

func (r *Runtime) startQueuedWrite(source, port string) {
	r.configMu.Lock()
	if r.closing.Load() {
		r.configMu.Unlock()
		return
	}
	command, dispatch, ok := r.commands.claimQueued(source, port)
	if !ok {
		r.configMu.Unlock()
		return
	}
	r.wg.Add(1)
	r.configMu.Unlock()
	go func() {
		defer r.wg.Done()
		_, _ = r.executeQueuedWrite(command, dispatch)
	}()
}

// Cancellation never recursively dispatches another entry from the same queue.
func (r *Runtime) cancelQueuedCommand(id, reason string) {
	command, changes, err := r.commands.cancelQueued(id, reason, r.finishCommandHistory)
	if err != nil {
		return // already dispatched or removed
	}
	r.tracking.audit.record(command)
	r.broker.Publish(api.Event{Type: "command.changed", Data: command})
	for _, change := range changes {
		r.queueSessionRefresh(change.SessionID, change.Route.GroupID)
	}
}

func (r *Runtime) cancelDisconnectedQueued() {
	r.cancelDisconnectedSnapshot(r.routes.QueuedCommands())
}

// A reconnect may already have queued new writes to the same physical port.
// Only cancel the exact reservation whose captured epoch was checked.
func (r *Runtime) cancelDisconnectedSnapshot(snapshot []domain.PendingCommand) {
	affected := make(map[[2]string]bool)
	for _, command := range snapshot {
		queued, present := r.commands.queuedTarget(command.ID)
		if !present {
			continue
		}
		target, ok := r.captureLowerCommandTarget(command.SourceID, command.Port, true)
		if r.closing.Load() || !ok || target.globalEpoch != queued.globalEpoch || target.generation != queued.generation {
			r.cancelQueuedCommand(command.ID, "queued command connection lost; not sent")
			affected[[2]string{command.SourceID, command.Port}] = true
		}
	}
	// Status callbacks may hold configMu. A newly exposed head (e.g. after
	// dropping an unready old write) must be claimed outside the callback.
	for key := range affected {
		if _, ok := r.routes.QueueHead(key[0], key[1]); ok && !r.closing.Load() {
			go r.startQueuedWrite(key[0], key[1])
		}
	}
}
