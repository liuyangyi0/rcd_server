// Copyright 2021 Converter Systems LLC. All rights reserved.

package server

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awcullen/opcua/ua"
	deque "github.com/gammazero/deque"
)

// EventMonitoredItem specifies a node that is monitored for events.
type EventMonitoredItem struct {
	sync.RWMutex
	id               uint32
	itemToMonitor    ua.ReadValueID
	monitoringMode   ua.MonitoringMode
	clientHandle     uint32
	samplingInterval float64
	queueSize        uint32
	discardOldest    bool
	queue            deque.Deque[[]ua.Variant]
	node             Node
	eventFilter      ua.EventFilter
	sub              *Subscription
	srv              *Server
	triggeredItems   []MonitoredItem
	triggered        bool
	deleted          bool
}

// NewEventMonitoredItem constructs a new EventMonitoredItem.
func NewEventMonitoredItem(sub *Subscription, node Node, itemToMonitor ua.ReadValueID, monitoringMode ua.MonitoringMode, parameters ua.MonitoringParameters) *EventMonitoredItem {
	srv, _, _, ok := sub.monitoredItemContext()
	if !ok {
		return nil
	}
	mi := &EventMonitoredItem{
		sub:            sub,
		srv:            srv,
		node:           node,
		id:             atomic.AddUint32(&monitoredItemID, 1),
		itemToMonitor:  itemToMonitor,
		monitoringMode: monitoringMode,
		clientHandle:   parameters.ClientHandle,
		discardOldest:  parameters.DiscardOldest,
		queue:          deque.Deque[[]ua.Variant]{},
	}
	mi.setQueueSize(parameters.QueueSize)
	mi.setSamplingInterval(parameters.SamplingInterval)
	mi.setFilter(parameters.Filter)

	mi.Lock()
	mi.startMonitoring()
	mi.Unlock()
	return mi
}

// ID returns the identifier of the MonitoredItem.
func (mi *EventMonitoredItem) ID() uint32 {
	return mi.id
}

// Node returns the Node of the MonitoredItem.
func (mi *EventMonitoredItem) Node() Node {
	return mi.node
}

// ItemToMonitor returns the ReadValueID of the MonitoredItem.
func (mi *EventMonitoredItem) ItemToMonitor() ua.ReadValueID {
	return mi.itemToMonitor
}

// SamplingInterval returns the sampling interval in ms of the MonitoredItem.
func (mi *EventMonitoredItem) SamplingInterval() float64 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.samplingInterval
}

// QueueSize returns the queue size of the MonitoredItem.
func (mi *EventMonitoredItem) QueueSize() uint32 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.queueSize
}

// MonitoringMode returns the monitoring mode of the MonitoredItem.
func (mi *EventMonitoredItem) MonitoringMode() ua.MonitoringMode {
	mi.RLock()
	defer mi.RUnlock()
	return mi.monitoringMode
}

// ClientHandle returns the client handle of the MonitoredItem.
func (mi *EventMonitoredItem) ClientHandle() uint32 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.clientHandle
}

// Triggered returns true when the MonitoredItem is triggered.
func (mi *EventMonitoredItem) Triggered() bool {
	mi.RLock()
	defer mi.RUnlock()
	return mi.triggered
}

// SetTriggered sets when the MonitoredItem is triggered.
func (mi *EventMonitoredItem) SetTriggered(val bool) {
	mi.Lock()
	defer mi.Unlock()
	mi.triggered = val
}

// Modify modifies the MonitoredItem.
func (mi *EventMonitoredItem) Modify(req ua.MonitoredItemModifyRequest) ua.MonitoredItemModifyResult {
	mi.Lock()
	defer mi.Unlock()
	if mi.deleted {
		return ua.MonitoredItemModifyResult{RevisedSamplingInterval: mi.samplingInterval, RevisedQueueSize: mi.queueSize}
	}
	mi.stopMonitoring()
	mi.clientHandle = req.RequestedParameters.ClientHandle
	mi.discardOldest = req.RequestedParameters.DiscardOldest
	mi.setQueueSize(req.RequestedParameters.QueueSize)
	mi.setSamplingInterval(req.RequestedParameters.SamplingInterval)
	mi.setFilter(req.RequestedParameters.Filter)
	mi.startMonitoring()
	return ua.MonitoredItemModifyResult{RevisedSamplingInterval: mi.samplingInterval, RevisedQueueSize: mi.queueSize}
}

// Delete deletes the DataMonitoredItem.
func (mi *EventMonitoredItem) Delete() {
	mi.Lock()
	defer mi.Unlock()
	if mi.deleted {
		return
	}
	mi.deleted = true
	mi.stopMonitoring()
	mi.queue.Clear()
	mi.triggeredItems = nil
}

// SetMonitoringMode sets the MonitoringMode of the MonitoredItem.
func (mi *EventMonitoredItem) SetMonitoringMode(mode ua.MonitoringMode) {
	mi.Lock()
	defer mi.Unlock()
	if mi.deleted {
		return
	}
	if mi.monitoringMode == mode {
		return
	}
	oldMode := mi.monitoringMode
	mi.stopMonitoring()
	mi.monitoringMode = mode
	if mode == ua.MonitoringModeDisabled {
		mi.queue.Clear()
		atomic.AddUint32(&mi.sub.disabledMonitoredItemCount, 1)
	} else if oldMode == ua.MonitoringModeDisabled {
		atomic.AddUint32(&mi.sub.disabledMonitoredItemCount, ^uint32(0))
	}
	mi.startMonitoring()
}

func (mi *EventMonitoredItem) setQueueSize(queueSize uint32) {
	mi.queueSize = maxQueueSize

	// trim to size
	if mi.discardOldest {
		for mi.queue.Len() > int(mi.queueSize) {
			mi.queue.PopFront()
		}
	} else {
		for mi.queue.Len() > int(mi.queueSize) {
			mi.queue.PopBack()
		}
	}
}

func (mi *EventMonitoredItem) setSamplingInterval(samplingInterval float64) {
	mi.samplingInterval = 0
}

func (mi *EventMonitoredItem) setFilter(filter any) {
	if ef, ok := filter.(ua.EventFilter); ok {
		mi.eventFilter = ef
	} else {
		mi.eventFilter = ua.EventFilter{}
	}
}

func (mi *EventMonitoredItem) enqueue(item []ua.Variant) []MonitoredItem {
	overflow := false
	if mi.discardOldest {
		for mi.queue.Len() >= int(mi.queueSize) {
			mi.queue.PopFront() // discard oldest
			overflow = true
		}
		mi.queue.PushBack(item)
		if overflow && mi.queueSize > 1 {
			atomic.AddUint32(&mi.sub.monitoringQueueOverflowCount, 1)
		}
	} else {
		for mi.queue.Len() >= int(mi.queueSize) {
			mi.queue.PopBack() // discard newest
			overflow = true
		}
		mi.queue.PushBack(item)
		if overflow && mi.queueSize > 1 {
			atomic.AddUint32(&mi.sub.monitoringQueueOverflowCount, 1)
		}
	}
	if len(mi.triggeredItems) == 0 {
		return nil
	}
	return append([]MonitoredItem(nil), mi.triggeredItems...)
}

func (mi *EventMonitoredItem) OnEvent(evt ua.Event) {
	mi.Lock()
	if mi.deleted || mi.monitoringMode == ua.MonitoringModeDisabled {
		mi.Unlock()
		return
	}
	var triggered []MonitoredItem
	if res, ok := mi.whereClause(evt, 0).(bool); ok && res {
		triggered = mi.enqueue(mi.selectFields(evt))
	}
	mi.Unlock()
	notifyTriggeredItems(triggered)
}

var (
	attributeOperandEventType = ua.SimpleAttributeOperand{TypeDefinitionID: ua.ObjectTypeIDBaseEventType, BrowsePath: ua.ParseBrowsePath("EventType"), AttributeID: ua.AttributeIDValue}
)

const (
	maxWhereClauseDepth       = 32
	maxWhereClauseElements    = 256
	maxWhereClauseEvaluations = 256
)

func validateEventFilter(ef ua.EventFilter) ua.StatusCode {
	elems := ef.WhereClause.Elements
	if len(elems) == 0 {
		return ua.Good
	}
	if len(elems) > maxWhereClauseElements {
		return ua.BadEventFilterInvalid
	}
	for i, elem := range elems {
		switch elem.FilterOperator {
		case ua.FilterOperatorEquals:
			if len(elem.FilterOperands) < 2 {
				return ua.BadEventFilterInvalid
			}
		case ua.FilterOperatorOfType:
			if len(elem.FilterOperands) < 1 {
				return ua.BadEventFilterInvalid
			}
		}
		for _, operand := range elem.FilterOperands {
			if op, ok := operand.(ua.ElementOperand); ok {
				if uint64(op.Index) >= uint64(len(elems)) || int(op.Index) <= i {
					return ua.BadEventFilterInvalid
				}
			}
		}
	}
	depths := make([]int, len(elems))
	for i := len(elems) - 1; i >= 0; i-- {
		d := 1
		for _, operand := range elems[i].FilterOperands {
			if op, ok := operand.(ua.ElementOperand); ok {
				if childDepth := depths[int(op.Index)] + 1; childDepth > d {
					d = childDepth
				}
			}
		}
		if d > maxWhereClauseDepth {
			return ua.BadEventFilterInvalid
		}
		depths[i] = d
	}
	return ua.Good
}

func (mi *EventMonitoredItem) whereClause(evt ua.Event, idx int) any {
	if len(mi.eventFilter.WhereClause.Elements) == 0 {
		return idx == 0
	}
	steps := 0
	return mi.evalWhereClause(evt, idx, 0, make(map[int]struct{}), &steps)
}

func (mi *EventMonitoredItem) evalWhereClause(evt ua.Event, idx int, depth int, active map[int]struct{}, steps *int) any {
	elements := mi.eventFilter.WhereClause.Elements
	if depth >= maxWhereClauseDepth || idx < 0 || idx >= len(elements) {
		return false
	}
	*steps++
	if *steps > maxWhereClauseEvaluations {
		return false
	}
	if _, seen := active[idx]; seen {
		return false
	}
	active[idx] = struct{}{}
	defer delete(active, idx)

	element := elements[idx]
	switch element.FilterOperator {

	case ua.FilterOperatorEquals:
		if len(element.FilterOperands) < 2 {
			return false
		}
		var a, b ua.Variant
		switch c := element.FilterOperands[0].(type) {
		case ua.LiteralOperand:
			a = c.Value
		case ua.SimpleAttributeOperand:
			a = evt.GetAttribute(c)
		case ua.ElementOperand:
			if uint64(c.Index) >= uint64(len(elements)) {
				return false
			}
			a = mi.evalWhereClause(evt, int(c.Index), depth+1, active, steps)
		default:
			return false
		}
		switch c := element.FilterOperands[1].(type) {
		case ua.LiteralOperand:
			b = c.Value
		case ua.SimpleAttributeOperand:
			b = evt.GetAttribute(c)
		case ua.ElementOperand:
			if uint64(c.Index) >= uint64(len(elements)) {
				return false
			}
			b = mi.evalWhereClause(evt, int(c.Index), depth+1, active, steps)
		default:
			return false
		}
		return reflect.DeepEqual(a, b)

	case ua.FilterOperatorOfType:
		if len(element.FilterOperands) < 1 {
			return false
		}
		if a, ok := element.FilterOperands[0].(ua.LiteralOperand); ok {
			if b, ok := a.Value.(ua.NodeID); ok {
				if c, ok := evt.GetAttribute(attributeOperandEventType).(ua.NodeID); ok {
					if c == b || (mi.srv != nil && mi.srv.namespaceManager != nil && mi.srv.namespaceManager.IsSubtype(c, b)) {
						return true
					}
				}
			}
		}
		return false

	default:
		return false
	}
}

func (mi *EventMonitoredItem) selectFields(evt ua.Event) []ua.Variant {
	clauses := mi.eventFilter.SelectClauses
	ret := make([]ua.Variant, len(clauses))
	for i, clause := range clauses {
		ret[i] = evt.GetAttribute(clause)
	}
	return ret
}

func (mi *EventMonitoredItem) startMonitoring() {
	if mi.monitoringMode == ua.MonitoringModeDisabled {
		return
	}
	if n2, ok := mi.node.(*ObjectNode); ok {
		n2.AddEventListener(mi)
	}
}

func (mi *EventMonitoredItem) stopMonitoring() {
	if n2, ok := mi.node.(*ObjectNode); ok {
		n2.RemoveEventListener(mi)
	}
}

func (mi *EventMonitoredItem) notifications(max int) (notifications []any, more bool) {
	mi.Lock()
	defer mi.Unlock()
	notifications = make([]any, 0, 4)
	if mi.deleted {
		return notifications, false
	}
	for i := 0; i < max; i++ {
		if mi.queue.Len() > 0 {
			notifications = append(notifications, mi.queue.PopFront())
		} else {
			break
		}
	}
	more = mi.queue.Len() > 0
	if mi.triggered && !more {
		mi.triggered = false
		// log.Printf("Reset triggered %d", mi.id)
	}
	return notifications, more
}

func (mi *EventMonitoredItem) notificationsAvailable(tn time.Time, late bool, resend bool) bool {
	_ = late
	mi.Lock()
	defer mi.Unlock()
	if mi.deleted {
		return false
	}
	// if disabled, then report false.
	if mi.monitoringMode == ua.MonitoringModeDisabled {
		return false
	}

	return mi.queue.Len() > 0 && (mi.monitoringMode == ua.MonitoringModeReporting || mi.triggered)
}

// AddTriggeredItem adds a item to be triggered by this item.
func (mi *EventMonitoredItem) AddTriggeredItem(item MonitoredItem) bool {
	if item == nil || item.ID() == mi.id {
		return false
	}
	mi.Lock()
	if mi.deleted {
		mi.Unlock()
		return false
	}
	for _, existing := range mi.triggeredItems {
		if existing.ID() == item.ID() {
			mi.Unlock()
			return true
		}
	}
	mi.triggeredItems = append(mi.triggeredItems, item)
	mi.Unlock()
	return true
}

// RemoveTriggeredItem removes an item to be triggered by this item.
func (mi *EventMonitoredItem) RemoveTriggeredItem(item MonitoredItem) bool {
	if item == nil {
		return false
	}
	mi.Lock()
	if mi.deleted {
		mi.Unlock()
		return false
	}
	ret := false
	for i, e := range mi.triggeredItems {
		if e.ID() == item.ID() {
			mi.triggeredItems[i] = mi.triggeredItems[len(mi.triggeredItems)-1]
			mi.triggeredItems[len(mi.triggeredItems)-1] = nil
			mi.triggeredItems = mi.triggeredItems[:len(mi.triggeredItems)-1]
			ret = true
			break
		}
	}
	mi.Unlock()
	return ret
}
