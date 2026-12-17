package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
)

// OPCBackend keeps the two public protocol adapters decoupled: Runtime serves
// the HTTP API while this narrow wrapper implements opc.UpstreamBackend.
type OPCBackend struct{ Runtime *Runtime }

func (b OPCBackend) OpenSession(sessionID string) error { return b.Runtime.openSession(sessionID) }
func (b OPCBackend) CloseSession(sessionID string)      { b.Runtime.closeSession(sessionID) }
func (b OPCBackend) TouchSession(sessionID string) error {
	return b.Runtime.touchSession(sessionID)
}
func (b OPCBackend) ReadSample(sessionID string, key domain.NodeKey) domain.Sample {
	return b.Runtime.ReadSample(sessionID, key)
}
func (b OPCBackend) WriteCommand(ctx context.Context, sessionID string, key domain.NodeKey, value any) (domain.StatusCode, error) {
	return b.Runtime.WriteCommand(ctx, sessionID, key, value)
}
func (b OPCBackend) CallCommand(ctx context.Context, sessionID string, key domain.NodeKey, hexData string) (string, domain.StatusCode, error) {
	return b.Runtime.CallCommand(ctx, sessionID, key, hexData)
}
func (b OPCBackend) SelectSource(sessionID, groupID, sourceID string, revision uint64) (domain.GroupRoute, error) {
	return b.Runtime.selectSourceWithContext(context.Background(), sessionID, groupID, sourceID, revision, "opc")
}
func (b OPCBackend) SetDefaultSource(groupID, sourceID string, revision uint64) (domain.Group, error) {
	return b.Runtime.setDefault(context.Background(), groupID, sourceID, revision, "opc")
}
func (b OPCBackend) Session(sessionID string) (domain.Session, error) {
	return b.Runtime.routes.Session(sessionID)
}
func (b OPCBackend) Groups() []domain.Group   { return b.Runtime.routes.Groups() }
func (b OPCBackend) Sources() []domain.Source { return b.Runtime.routes.Sources() }
func (b OPCBackend) LowerStatus(sourceID string) (opc.LowerStatus, bool) {
	return b.Runtime.LowerStatus(sourceID)
}
func (b OPCBackend) SourcePointStatistics(sourceID string) opc.PointStatistics {
	return b.Runtime.SourcePointStatistics(sourceID)
}
func (b OPCBackend) GroupForNode(identifier string) (string, bool) {
	return b.Runtime.GroupForNode(identifier)
}
func (b OPCBackend) PendingCount(groupID string) int { return b.Runtime.routes.PendingCount(groupID) }

var _ opc.UpstreamBackend = OPCBackend{}

func (r *Runtime) openSession(sessionID string) error {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return domain.ErrShuttingDown
	}
	if _, err := r.routes.Session(sessionID); err == nil {
		session, err := r.routes.OpenSession(sessionID)
		if err == nil {
			r.broker.Publish(api.Event{Type: "session.changed", SessionID: sessionID, Data: session})
		}
		return err
	}
	if len(r.routes.Sessions()) >= r.options.MaxSessions {
		return fmt.Errorf("maximum %d upstream sessions reached", r.options.MaxSessions)
	}
	session, err := r.routes.OpenSession(sessionID)
	if err == nil {
		r.broker.Publish(api.Event{Type: "session.changed", SessionID: sessionID, Data: session})
	}
	return err
}

func (r *Runtime) touchSession(sessionID string) error {
	if err := r.routes.TouchSession(sessionID); err != nil {
		return err
	}
	r.broker.Publish(api.Event{Type: "session.changed", SessionID: sessionID, Data: map[string]any{"session_id": sessionID}})
	return nil
}

func (r *Runtime) closeSession(sessionID string) {
	r.routes.CloseSession(sessionID)
	r.broker.Publish(api.Event{Type: "session.changed", Data: map[string]string{"closed_id": sessionID}})
}

func (r *Runtime) selectSource(sessionID, groupID, sourceID string, revision uint64, actor string) (domain.GroupRoute, error) {
	return r.selectSourceWithContext(context.Background(), sessionID, groupID, sourceID, revision, actor)
}

func (r *Runtime) selectSourceWithContext(ctx context.Context, sessionID, groupID, sourceID string, revision uint64, actor string) (domain.GroupRoute, error) {
	clientName, _ := r.sessionClientInfo(sessionID)
	r.configMu.Lock()
	if r.closing.Load() {
		r.configMu.Unlock()
		return domain.GroupRoute{}, domain.ErrShuttingDown
	}
	previousSourceID := ""
	if prevRoute, routeErr := r.routes.Route(sessionID, groupID); routeErr == nil {
		previousSourceID = prevRoute.SourceID
	}
	route, err := r.routes.Select(sessionID, groupID, sourceID, revision)
	if err != nil {
		r.configMu.Unlock()
		return domain.GroupRoute{}, err
	}
	r.configMu.Unlock()
	r.queueSessionRefresh(sessionID, groupID)
	r.recordSelection(groupID)
	details := map[string]any{
		"previous_source_id": previousSourceID,
		"source_id":          sourceID,
		"actor":              actor,
	}
	if clientName != "" {
		details["session_client_name"] = clientName
	}
	r.audit(ctx, "session.selection", sessionID+"/"+groupID, route.Revision, details)
	r.broker.Publish(api.Event{Type: "selection.changed", Data: map[string]any{"session_id": sessionID, "route": route}})
	return route, nil
}

func (r *Runtime) ReadSample(sessionID string, key domain.NodeKey) domain.Sample {
	point, ok := r.pointForIdentifier(key.Identifier)
	if !ok {
		return domain.Sample{StatusCode: domain.StatusBadConfigurationError}
	}
	route, err := r.routes.Route(sessionID, point.GroupID)
	if err != nil {
		return domain.Sample{Type: point.Node.DataType, Value: zeroValue(point.Node.DataType, point.Node.ValueRank), StatusCode: domain.StatusBadConfigurationError}
	}
	if route.SourceID == "" {
		return domain.Sample{Type: point.Node.DataType, Value: zeroValue(point.Node.DataType, point.Node.ValueRank), StatusCode: domain.StatusBadConfigurationError}
	}
	return r.sampleForSource(route.SourceID, point)
}

func (r *Runtime) sampleForSource(sourceID string, point indexedPoint) domain.Sample {
	r.mu.RLock()
	index := r.index
	r.mu.RUnlock()
	return r.sampleForSourceAtIndex(sourceID, point, index)
}

func (r *Runtime) sampleForSourceAtIndex(sourceID string, point indexedPoint, index *catalogIndex) domain.Sample {
	if sourceID == "" {
		return domain.Sample{Type: point.Node.DataType, Value: zeroValue(point.Node.DataType, point.Node.ValueRank), StatusCode: domain.StatusBadConfigurationError}
	}
	r.mu.RLock()
	status := r.statuses[sourceID]
	r.mu.RUnlock()
	return r.sampleForSourceWithStatus(sourceID, status, point, index)
}

func (r *Runtime) sampleForSourceWithStatus(sourceID string, status opc.LowerStatus, point indexedPoint, index *catalogIndex) domain.Sample {
	if sourceID == "" || index == nil {
		return domain.Sample{Type: point.Node.DataType, Value: zeroValue(point.Node.DataType, point.Node.ValueRank), StatusCode: domain.StatusBadConfigurationError}
	}
	sourceNode, exists := index.sourceNode(sourceID, point.Node.Key.Identifier)
	if !exists {
		return domain.Sample{Type: point.Node.DataType, Value: zeroValue(point.Node.DataType, point.Node.ValueRank), StatusCode: domain.StatusBadConfigurationError}
	}
	if sourceNode.Retired || point.Node.Retired {
		return domain.Sample{Type: sourceNode.DataType, Value: zeroValue(sourceNode.DataType, sourceNode.ValueRank), StatusCode: domain.StatusBadOutOfService}
	}
	sample, hasSample := r.cache.Get(sourceID, sourceNode.Key)
	connected := status.Connection == opc.ConnectionConnected && status.Session == opc.SessionActive
	if !hasSample {
		code := domain.StatusBadWaitingInitialData
		if !connected {
			code = domain.StatusBadNoCommunication
		}
		return domain.Sample{Type: sourceNode.DataType, Value: zeroValue(sourceNode.DataType, sourceNode.ValueRank), StatusCode: code, Epoch: status.Epoch}
	}
	if connected && (status.Subscription != opc.SubscriptionActive || sample.Epoch != status.Epoch) {
		return domain.Sample{Type: sourceNode.DataType, Value: zeroValue(sourceNode.DataType, sourceNode.ValueRank),
			StatusCode: domain.StatusBadWaitingInitialData, Epoch: status.Epoch}
	}
	if sample.Type == "" {
		sample.Type = sourceNode.DataType
	}
	if !connected {
		sample.StatusCode = domain.StatusBadNoCommunication
	}
	return sample
}

func (r *Runtime) pointForIdentifier(identifier string) (indexedPoint, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.index.pointForNode(identifier)
}

func (r *Runtime) WriteCommand(ctx context.Context, sessionID string, key domain.NodeKey, value any) (domain.StatusCode, error) {
	if !strings.HasSuffix(key.Identifier, "_Send") || strings.HasSuffix(key.Identifier, "_SendCommand") {
		return domain.StatusBadConfigurationError, domain.ErrInvalid
	}
	payload, ok := value.(string)
	if !ok {
		return domain.StatusBadConfigurationError, &domain.FieldError{Field: "value", Message: "must be a string"}
	}
	if passiveSendValue(payload) {
		return r.writePassiveSendValue(ctx, sessionID, key, payload)
	}
	clientName, remoteAddr := r.sessionClientInfo(sessionID)
	preview := sanitizeCommandPreview(payload, 128)
	r.configMu.Lock()
	if r.closing.Load() {
		r.configMu.Unlock()
		return domain.StatusBadOutOfService, domain.ErrShuttingDown
	}
	point, err := r.commandPointForSessionLocked(sessionID, key.Identifier)
	if err != nil {
		r.configMu.Unlock()
		return commandErrorStatus(err), err
	}
	port := strings.TrimSuffix(key.Identifier, "_Send")
	command, err := r.routes.BeginCommand(sessionID, point.GroupID, port, "Write")
	if err != nil {
		r.configMu.Unlock()
		return commandErrorStatus(err), err
	}
	command.PayloadPreview = preview
	command.ClientName = clientName
	command.RemoteAddress = remoteAddr
	r.routes.SetPendingCommandMeta(command.ID, preview, clientName, remoteAddr)
	saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
	saveErr := r.repo.SaveCommand(saveCtx, command)
	saveCancel()
	if saveErr != nil {
		_, _ = r.routes.FinishCommand(command.ID, domain.CommandFailed, domain.StatusCode(0x80010000), saveErr.Error())
		r.configMu.Unlock()
		return domain.StatusCode(0x80010000), fmt.Errorf("persist command before dispatch: %w", saveErr)
	}
	r.commandMu.Lock()
	target, targetOK := r.captureLowerCommandTarget(command.SourceID, port, true)
	if targetOK {
		r.pendingCommandMeta[command.ID] = pendingCommandMeta{
			generation: target.generation, epoch: target.globalEpoch, baselineSequence: target.baselineSequence,
		}
	}
	r.commandMu.Unlock()
	r.inFlightCommands.Add(1)
	r.configMu.Unlock()
	defer r.inFlightCommands.Done()
	// Publish Waiting before dispatch. A fast lower source may publish its ACK
	// before Write returns, so publishing afterward could regress the audit feed.
	r.broker.Publish(api.Event{Type: "command.changed", Data: command})
	if !targetOK {
		r.finishCommand(command.ID, domain.CommandFailed, domain.StatusBadNoCommunication, opc.ErrLowerUnavailable.Error())
		return domain.StatusBadNoCommunication, opc.ErrLowerUnavailable
	}
	operationContext, cancel := r.commandOperationContext(ctx)
	defer cancel()
	status, err := writePinned(operationContext, target, key, payload)
	if err != nil || !statusIsGood(status) {
		if errors.Is(operationContext.Err(), context.DeadlineExceeded) {
			status = domain.StatusBadTimeout
		}
		if statusIsGood(status) {
			status = domain.StatusBadNoCommunication
		}
		r.finishCommand(command.ID, domain.CommandFailed, status, errorText(err))
		return status, err
	}
	if terminal := r.armWriteCommand(command.ID); terminal != nil {
		r.finishCommandWithResponse(command.ID, terminal.state, terminal.status, terminal.message, terminal.response)
	}
	return status, nil
}

func (r *Runtime) CallCommand(ctx context.Context, sessionID string, key domain.NodeKey, hexData string) (string, domain.StatusCode, error) {
	if !strings.HasSuffix(key.Identifier, "_SendCommand") {
		return "", domain.StatusBadConfigurationError, domain.ErrInvalid
	}
	clientName, remoteAddr := r.sessionClientInfo(sessionID)
	preview := sanitizeCommandPreview(hexData, 128)
	r.configMu.Lock()
	if r.closing.Load() {
		r.configMu.Unlock()
		return "", domain.StatusBadOutOfService, domain.ErrShuttingDown
	}
	point, err := r.commandPointForSessionLocked(sessionID, key.Identifier)
	if err != nil {
		r.configMu.Unlock()
		return "", commandErrorStatus(err), err
	}
	port := strings.TrimSuffix(key.Identifier, "_SendCommand")
	command, err := r.routes.BeginCommand(sessionID, point.GroupID, port, "Call")
	if err != nil {
		r.configMu.Unlock()
		return "", commandErrorStatus(err), err
	}
	command.PayloadPreview = preview
	command.ClientName = clientName
	command.RemoteAddress = remoteAddr
	r.routes.SetPendingCommandMeta(command.ID, preview, clientName, remoteAddr)
	saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
	saveErr := r.repo.SaveCommand(saveCtx, command)
	saveCancel()
	if saveErr != nil {
		_, _ = r.routes.FinishCommand(command.ID, domain.CommandFailed, domain.StatusCode(0x80010000), saveErr.Error())
		r.configMu.Unlock()
		return "", domain.StatusCode(0x80010000), fmt.Errorf("persist command before dispatch: %w", saveErr)
	}
	target, targetOK := r.captureLowerCommandTarget(command.SourceID, port, false)
	r.inFlightCommands.Add(1)
	r.configMu.Unlock()
	defer r.inFlightCommands.Done()
	r.broker.Publish(api.Event{Type: "command.changed", Data: command})
	if !targetOK {
		r.finishCommand(command.ID, domain.CommandFailed, domain.StatusBadNoCommunication, opc.ErrLowerUnavailable.Error())
		return "", domain.StatusBadNoCommunication, opc.ErrLowerUnavailable
	}
	operationContext, cancel := r.commandOperationContext(ctx)
	defer cancel()
	result, status, err := callPinned(operationContext, target, key, hexData)
	state := domain.CommandReceived
	message := ""
	if err != nil || !statusIsGood(status) {
		state = domain.CommandFailed
		message = errorText(err)
		if errors.Is(operationContext.Err(), context.DeadlineExceeded) {
			status = domain.StatusBadTimeout
		} else if statusIsGood(status) {
			status = domain.StatusBadNoCommunication
		}
		trimmedResult := strings.TrimSpace(result)
		if message == "" {
			if trimmedResult != "" {
				message = trimmedResult
			} else {
				message = fmt.Sprintf("downstream method returned status 0x%08X", uint32(status))
			}
		} else if trimmedResult != "" && !strings.Contains(message, trimmedResult) {
			message = message + ": " + trimmedResult
		}
	}
	r.finishCommandWithResponse(command.ID, state, status, message, sanitizeCommandPreview(result, 128))
	return result, status, err
}

func (r *Runtime) completeWriteFromAck(sourceID, port string, sample domain.Sample, sequence uint64) {
	command, exists := r.routes.PendingCommand(sourceID, port)
	if !exists || command.Kind != "Write" || !sample.StatusCode.IsGood() {
		return
	}
	ack := strings.TrimSpace(fmt.Sprint(sample.Value))
	if ack != "1" && ack != "2" && ack != "3" {
		return
	}
	r.commandMu.Lock()
	meta, exists := r.pendingCommandMeta[command.ID]
	sampleGeneration := sample.Epoch >> 32
	if !exists || sample.Epoch != meta.epoch || sequence <= meta.baselineSequence ||
		(sampleGeneration != 0 && sampleGeneration != meta.generation) {
		r.commandMu.Unlock()
		return
	}
	if ack == "2" {
		r.commandMu.Unlock()
		return
	}
	// The Rust lower can publish Waiting("2") and Received("1") inside one
	// 250 ms sampling window. QueueSize=1 then exposes only the terminal 1.
	// Exact source, epoch and a sequence newer than the pre-dispatch baseline
	// already reject retained/late ACKs, so observing 2 is useful but optional.
	terminal := pendingCommandTerminal{state: domain.CommandReceived, status: sample.StatusCode, response: ack}
	if ack == "3" {
		terminal = pendingCommandTerminal{state: domain.CommandFailed, status: domain.StatusBadUnexpectedError, message: "lower source rejected command", response: ack}
	}
	if !meta.armed {
		meta.terminal = &terminal
		r.pendingCommandMeta[command.ID] = meta
		r.commandMu.Unlock()
		return
	}
	r.commandMu.Unlock()
	r.finishCommandWithResponse(command.ID, terminal.state, terminal.status, terminal.message, terminal.response)
}

func passiveSendValue(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "IDLE", "0", "1", "2", "3":
		return true
	default:
		return false
	}
}

func (r *Runtime) writePassiveSendValue(ctx context.Context, sessionID string, key domain.NodeKey, payload string) (domain.StatusCode, error) {
	r.configMu.Lock()
	if r.closing.Load() {
		r.configMu.Unlock()
		return domain.StatusBadOutOfService, domain.ErrShuttingDown
	}
	point, err := r.commandPointForSessionLocked(sessionID, key.Identifier)
	if err != nil {
		r.configMu.Unlock()
		return commandErrorStatus(err), err
	}
	session, err := r.routes.Session(sessionID)
	if err != nil {
		r.configMu.Unlock()
		return commandErrorStatus(err), err
	}
	sourceID := session.Routes[point.GroupID].SourceID
	port := strings.TrimSuffix(key.Identifier, "_Send")
	if _, pending := r.routes.PendingCommand(sourceID, port); pending {
		r.configMu.Unlock()
		return domain.StatusBadWaitingForResponse, domain.ErrCommandPending
	}
	target, targetOK := r.captureLowerCommandTarget(sourceID, port, false)
	if !targetOK {
		r.configMu.Unlock()
		return domain.StatusBadNoCommunication, opc.ErrLowerUnavailable
	}
	r.inFlightCommands.Add(1)
	r.configMu.Unlock()
	defer r.inFlightCommands.Done()
	if strings.EqualFold(strings.TrimSpace(payload), "IDLE") {
		payload = "IDLE"
	}
	operationContext, cancel := r.commandOperationContext(ctx)
	defer cancel()
	status, err := writePinned(operationContext, target, key, payload)
	if errors.Is(operationContext.Err(), context.DeadlineExceeded) {
		return domain.StatusBadTimeout, operationContext.Err()
	}
	return status, err
}

func (r *Runtime) commandOperationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	operationContext, cancel := context.WithTimeout(ctx, r.options.CommandTimeout)
	r.mu.RLock()
	runCtx := r.runContext
	r.mu.RUnlock()
	if runCtx == nil {
		return operationContext, cancel
	}
	stop := context.AfterFunc(runCtx, cancel)
	return operationContext, func() {
		stop()
		cancel()
	}
}

func (r *Runtime) armWriteCommand(commandID string) *pendingCommandTerminal {
	r.commandMu.Lock()
	defer r.commandMu.Unlock()
	meta, exists := r.pendingCommandMeta[commandID]
	if !exists {
		return nil
	}
	meta.armed = true
	r.pendingCommandMeta[commandID] = meta
	if meta.terminal == nil {
		return nil
	}
	terminal := *meta.terminal
	return &terminal
}

func (r *Runtime) finishCommand(id string, state domain.CommandState, status domain.StatusCode, message string) {
	r.finishCommandWithResponse(id, state, status, message, "")
}

func (r *Runtime) finishCommandWithResponse(id string, state domain.CommandState, status domain.StatusCode, message, response string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r.finishCommandContextWithResponse(ctx, id, state, status, message, response)
}

func (r *Runtime) finishCommandContext(ctx context.Context, id string, state domain.CommandState, status domain.StatusCode, message string) {
	r.finishCommandContextWithResponse(ctx, id, state, status, message, "")
}

func (r *Runtime) finishCommandContextWithResponse(ctx context.Context, id string, state domain.CommandState, status domain.StatusCode, message, response string) {
	r.commandMu.Lock()
	command, exists := r.dirtyCommands[id]
	if !exists {
		var err error
		command, err = r.routes.PrepareCommandFinishWithResponse(id, state, status, message, response, r.now())
		if err != nil {
			r.commandMu.Unlock()
			return
		}
	}
	if err := r.repo.SaveCommand(ctx, command); err != nil {
		r.dirtyCommands[id] = command
		r.setCommandPersistError(err)
		r.commandMu.Unlock()
		slog.Error("save command audit", "command_id", command.ID, "error", err)
		return
	}
	routeChanges, err := r.routes.CommitCommandFinish(id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		r.dirtyCommands[id] = command
		r.setCommandPersistError(err)
		r.commandMu.Unlock()
		slog.Error("release persisted command", "command_id", command.ID, "error", err)
		return
	}
	delete(r.dirtyCommands, id)
	delete(r.pendingCommandMeta, id)
	if len(r.dirtyCommands) == 0 {
		r.setCommandPersistError(nil)
	}
	r.commandMu.Unlock()
	r.emitSessionRouteChanges(routeChanges)
	r.broker.Publish(api.Event{Type: "command.changed", Data: command})
}

func (r *Runtime) setCommandPersistError(err error) {
	r.mu.Lock()
	if err == nil {
		r.commandPersistError = ""
	} else {
		r.commandPersistError = err.Error()
	}
	r.mu.Unlock()
}

func (r *Runtime) retryDirtyCommands(ctx context.Context) {
	r.commandMu.Lock()
	commands := make([]domain.PendingCommand, 0, len(r.dirtyCommands))
	for _, command := range r.dirtyCommands {
		commands = append(commands, command)
	}
	r.commandMu.Unlock()
	for _, command := range commands {
		r.finishCommandContextWithResponse(ctx, command.ID, command.State, command.StatusCode, command.Error, command.Response)
	}
}

func (r *Runtime) sessionClientInfo(sessionID string) (clientName, remoteAddress string) {
	r.mu.RLock()
	fast := r.sessionClientInfoFn
	provider := r.sessionViews
	r.mu.RUnlock()
	if fast != nil {
		if name, addr, ok := fast(sessionID); ok {
			return name, addr
		}
		return "", ""
	}
	if provider == nil {
		return "", ""
	}
	views := provider()
	if view, ok := views[sessionID]; ok {
		return view.ClientName, view.RemoteAddress
	}
	return "", ""
}

func sanitizeCommandPreview(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 128
	}
	var builder strings.Builder
	builder.Grow(min(len(raw), maxRunes))
	for _, ch := range raw {
		if ch == '\r' || ch == '\n' || ch == '\t' {
			builder.WriteByte(' ')
			continue
		}
		if unicode.IsControl(ch) || unicode.Is(unicode.Cf, ch) {
			continue
		}
		builder.WriteRune(ch)
	}
	cleaned := strings.TrimSpace(builder.String())
	runes := []rune(cleaned)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return cleaned
}

type lowerCommandTarget struct {
	client           opc.LowerClient
	generation       uint64
	globalEpoch      uint64
	localEpoch       uint64
	baselineSequence uint64
}

func (r *Runtime) captureLowerCommandTarget(sourceID, port string, requireSubscription bool) (lowerCommandTarget, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	handle, ok := r.lowers[sourceID]
	if !ok {
		return lowerCommandTarget{}, false
	}
	status := r.statuses[sourceID]
	if status.Connection != opc.ConnectionConnected || status.Session != opc.SessionActive ||
		(requireSubscription && status.Subscription != opc.SubscriptionActive) {
		return lowerCommandTarget{}, false
	}
	ackKey := sourceID + "\x00" + port
	ackEpoch, ackObserved := r.ackEpochs[ackKey]
	// A newly created subscription publishes the retained _Send value
	// asynchronously.  Do not dispatch a write until that value has passed
	// through OnSample for this exact connection epoch; otherwise a delayed
	// retained "3" could be mistaken for the new command's immediate failure.
	if requireSubscription && (!ackObserved || ackEpoch != status.Epoch) {
		return lowerCommandTarget{}, false
	}
	localEpoch := status.Epoch
	if status.Epoch>>32 == handle.generation {
		localEpoch = status.Epoch & 0xffffffff
	}
	return lowerCommandTarget{
		client: handle.client, generation: handle.generation, globalEpoch: status.Epoch, localEpoch: localEpoch,
		baselineSequence: r.ackSequences[ackKey],
	}, true
}

func writePinned(ctx context.Context, target lowerCommandTarget, key domain.NodeKey, value any) (domain.StatusCode, error) {
	if client, ok := target.client.(opc.EpochPinnedLowerClient); ok {
		return client.WriteAtEpoch(ctx, key, value, target.localEpoch)
	}
	return target.client.Write(ctx, key, value)
}

func callPinned(ctx context.Context, target lowerCommandTarget, key domain.NodeKey, value string) (string, domain.StatusCode, error) {
	if client, ok := target.client.(opc.EpochPinnedLowerClient); ok {
		return client.CallAtEpoch(ctx, key, value, target.localEpoch)
	}
	return target.client.Call(ctx, key, value)
}

func (r *Runtime) commandSweeper() {
	defer r.wg.Done()
	r.mu.RLock()
	ctx := r.runContext
	r.mu.RUnlock()
	interval := r.options.CommandPendingTTL / 4
	if interval > time.Second {
		interval = time.Second
	}
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	eventFlushTicker := time.NewTicker(100 * time.Millisecond)
	defer eventFlushTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-eventFlushTicker.C:
			r.flushPendingSampleEvent(now)
		case <-r.statusPersistWake:
			r.retryDirtyStatuses(ctx)
		case now := <-ticker.C:
			r.retryDirtyCommands(ctx)
			r.sweepExpiredCommands(now)
			r.retryDirtyCatalogs(ctx)
			r.retryDirtyAudits(ctx)
			r.checkOperationalAlarms(r.now())
			r.retryDirtyStatuses(ctx)
			r.retryDirtyUpstream()
			r.retryMissingLowers()
		}
	}
}

func (r *Runtime) sweepExpiredCommands(now time.Time) {
	for _, command := range r.routes.ExpiredPending(now, r.options.CommandPendingTTL) {
		r.finishCommand(command.ID, domain.CommandTimedOut, domain.StatusBadTimeout, "command timed out")
	}
}

func (r *Runtime) retryMissingLowers() {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() || !r.running.Load() {
		return
	}
	for _, source := range r.routes.Sources() {
		if !source.Enabled {
			continue
		}
		r.mu.RLock()
		_, exists := r.lowers[source.ID]
		r.mu.RUnlock()
		if exists {
			continue
		}
		if err := r.startLower(source); err != nil {
			slogSourceError("retry lower source start", source.ID, err)
			r.recordLowerStartFailure(source, err)
		}
	}
}

func (r *Runtime) retryDirtyUpstream() {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return
	}
	r.mu.RLock()
	dirty := r.upstreamReconcileDirty
	r.mu.RUnlock()
	if !dirty {
		return
	}
	if err := r.reconcileUpstream(); err != nil {
		slog.Error("retry upstream catalog reconciliation", "error", err)
	}
}

func (r *Runtime) retryDirtyAudits(ctx context.Context) {
	r.mu.RLock()
	dirty := make(map[string]domain.AuditEntry, len(r.dirtyAudits))
	for key, entry := range r.dirtyAudits {
		dirty[key] = entry
	}
	r.mu.RUnlock()
	persisted := false
	for key, entry := range dirty {
		persistContext, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := r.repo.AppendAudit(persistContext, entry)
		cancel()
		r.mu.Lock()
		if err != nil {
			r.auditPersistError = err.Error()
			r.mu.Unlock()
			continue
		}
		if current, exists := r.dirtyAudits[key]; exists && current.OccurredAt.Equal(entry.OccurredAt) {
			delete(r.dirtyAudits, key)
		}
		if len(r.dirtyAudits) == 0 {
			r.auditPersistError = ""
		}
		r.mu.Unlock()
		persisted = true
	}
	if persisted {
		r.broker.Publish(api.Event{Type: "management.audit"})
	}
}

func (r *Runtime) retryDirtyCatalogs(ctx context.Context) {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return
	}
	r.persistDirtyCatalogs(ctx)
}

func (r *Runtime) persistDirtyCatalogs(ctx context.Context) {
	r.mu.RLock()
	dirty := cloneCatalogMap(r.dirtyCatalogs)
	r.mu.RUnlock()
	for sourceID, catalog := range dirty {
		if err := r.repo.ReplaceSourceCatalog(ctx, catalog); err != nil {
			r.mu.Lock()
			r.catalogPersistError = err.Error()
			r.mu.Unlock()
			continue
		}
		r.mu.Lock()
		current, exists := r.dirtyCatalogs[sourceID]
		if exists && current.DiscoveredAt.Equal(catalog.DiscoveredAt) &&
			current.State == catalog.State && len(current.Nodes) == len(catalog.Nodes) {
			delete(r.dirtyCatalogs, sourceID)
		}
		if len(r.dirtyCatalogs) == 0 {
			r.catalogPersistError = ""
		}
		r.mu.Unlock()
	}
}

func (r *Runtime) lowerClient(sourceID string) (opc.LowerClient, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	handle, ok := r.lowers[sourceID]
	if !ok {
		return nil, false
	}
	status := r.statuses[sourceID]
	if status.Connection != opc.ConnectionConnected {
		return nil, false
	}
	return handle.client, true
}

func (r *Runtime) LowerStatus(sourceID string) (opc.LowerStatus, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	status, ok := r.statuses[sourceID]
	return status, ok
}

func (r *Runtime) SourcePointStatistics(sourceID string) opc.PointStatistics {
	stats, _ := r.sourcePointDetails(sourceID)
	return stats
}

func (r *Runtime) sourcePointDetails(sourceID string) (opc.PointStatistics, map[string]int) {
	r.mu.RLock()
	index := r.index
	status := r.statuses[sourceID]
	var indexedNodes map[string]domain.CatalogNode
	if index != nil {
		indexedNodes = index.sourceNodes[sourceID]
	}
	fallbackBad := 0
	if len(indexedNodes) == 0 {
		for _, node := range r.catalogs[sourceID].Nodes {
			if node.Class == domain.NodeClassVariable {
				fallbackBad++
			}
		}
	}
	r.mu.RUnlock()

	if len(indexedNodes) == 0 {
		var counts map[string]int
		if fallbackBad > 0 {
			code := domain.StatusBadNoCommunication
			if status.Connection == opc.ConnectionConnected && status.Session == opc.SessionActive {
				code = domain.StatusBadWaitingInitialData
			}
			counts = map[string]int{fmt.Sprintf("0x%08X", uint32(code)): fallbackBad}
		}
		return opc.PointStatistics{Bad: fallbackBad, Total: fallbackBad}, counts
	}
	stats := opc.PointStatistics{}
	var badCodes map[string]int
	recordBad := func(code domain.StatusCode) {
		if badCodes == nil {
			badCodes = make(map[string]int)
		}
		badCodes[fmt.Sprintf("0x%08X", uint32(code))]++
	}
	for identifier, node := range indexedNodes {
		if node.Class != domain.NodeClassVariable {
			continue
		}
		stats.Total++
		point, exists := index.pointByNode[identifier]
		if !exists || !containsString(point.SourceIDs, sourceID) {
			stats.Bad++
			recordBad(domain.StatusBadConfigurationError)
			continue
		}
		sample := r.sampleForSourceWithStatus(sourceID, status, point, index)
		if statusIsGood(sample.StatusCode) {
			stats.Good++
		} else {
			stats.Bad++
			recordBad(sample.StatusCode)
		}
	}
	return stats, badCodes
}

func (r *Runtime) GroupForNode(identifier string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.index.groupForNode(identifier)
}

func commandErrorStatus(err error) domain.StatusCode {
	switch {
	case errors.Is(err, domain.ErrCommandPending), errors.Is(err, domain.ErrGroupPending):
		return domain.StatusBadWaitingForResponse
	case errors.Is(err, domain.ErrSessionClosed), errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrSourceNotSelectable), errors.Is(err, domain.ErrNodeNotConfigured):
		return domain.StatusBadConfigurationError
	case errors.Is(err, domain.ErrNodeRetired):
		return domain.StatusBadOutOfService
	case errors.Is(err, domain.ErrShuttingDown):
		return domain.StatusBadOutOfService
	default:
		return domain.StatusBadConfigurationError
	}
}

// commandPointForSessionLocked must be called while configMu is held. It closes
// the catalog-to-dispatch TOCTOU window and enforces the same union-missing and
// hot-retired rules used by ReadSample before a pending command is created.
func (r *Runtime) commandPointForSessionLocked(sessionID, identifier string) (indexedPoint, error) {
	point, ok := r.pointForIdentifier(identifier)
	if !ok {
		return indexedPoint{}, domain.ErrNotFound
	}
	if point.Node.Retired {
		return indexedPoint{}, domain.ErrNodeRetired
	}
	session, err := r.routes.Session(sessionID)
	if err != nil {
		return indexedPoint{}, err
	}
	route, ok := session.Routes[point.GroupID]
	if !ok || route.SourceID == "" {
		return indexedPoint{}, domain.ErrNodeNotConfigured
	}
	r.mu.RLock()
	sourceNode, exists := r.index.sourceNode(route.SourceID, identifier)
	r.mu.RUnlock()
	if !exists {
		return indexedPoint{}, domain.ErrNodeNotConfigured
	}
	if sourceNode.Retired {
		return indexedPoint{}, domain.ErrNodeRetired
	}
	return point, nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
