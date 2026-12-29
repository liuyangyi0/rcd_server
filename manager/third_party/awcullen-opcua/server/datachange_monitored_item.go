// Copyright 2021 Converter Systems LLC. All rights reserved.

package server

import (
	"bytes"
	"math"
	"reflect"
	"sync/atomic"
	"time"

	"sync"

	"github.com/awcullen/opcua/ua"
	deque "github.com/gammazero/deque"
)

// DataChangeMonitoredItem specifies the node and attribute that is monitored for data changes.
type DataChangeMonitoredItem struct {
	sync.RWMutex
	id                  uint32
	itemToMonitor       ua.ReadValueID
	monitoringMode      ua.MonitoringMode
	clientHandle        uint32
	samplingInterval    float64
	queueSize           uint32
	discardOldest       bool
	timestampsToReturn  ua.TimestampsToReturn
	minSamplingInterval float64
	queue               deque.Deque[ua.DataValue]
	node                Node
	dataChangeFilter    ua.DataChangeFilter
	previousQueuedValue ua.DataValue
	sub                 *Subscription
	srv                 *Server
	session             *Session
	// subscriptionPublishingInterval is captured under the Subscription lock
	// so construction never races Modify or Delete.
	subscriptionPublishingInterval float64
	prequeue                       deque.Deque[ua.DataValue]
	ts                             time.Time
	ti                             time.Duration
	triggeredItems                 []MonitoredItem
	triggered                      bool
	deleted                        bool
	sampleGen                      uint64
}

// NewDataChangeMonitoredItem constructs a new DataChangeMonitoredItem.
func NewDataChangeMonitoredItem(sub *Subscription, node Node, itemToMonitor ua.ReadValueID, monitoringMode ua.MonitoringMode, parameters ua.MonitoringParameters, timestampsToReturn ua.TimestampsToReturn, minSamplingInterval float64) *DataChangeMonitoredItem {
	srv, session, publishingInterval, ok := sub.monitoredItemContext()
	if !ok {
		return nil
	}
	mi := &DataChangeMonitoredItem{
		sub:                            sub,
		srv:                            srv,
		session:                        session,
		subscriptionPublishingInterval: publishingInterval,
		node:                           node,
		id:                             atomic.AddUint32(&monitoredItemID, 1),
		itemToMonitor:                  itemToMonitor,
		monitoringMode:                 monitoringMode,
		clientHandle:                   parameters.ClientHandle,
		discardOldest:                  parameters.DiscardOldest,
		timestampsToReturn:             timestampsToReturn,
		minSamplingInterval:            minSamplingInterval,
		queue:                          deque.Deque[ua.DataValue]{},
		prequeue:                       deque.Deque[ua.DataValue]{},
		previousQueuedValue:            ua.NewDataValue(nil, ua.BadWaitingForInitialData, time.Time{}, 0, time.Time{}, 0),
	}
	mi.setQueueSize(parameters.QueueSize)
	mi.setSamplingInterval(parameters.SamplingInterval)
	mi.setFilter(parameters.Filter)

	mi.Lock()
	needInitialRead := mi.startMonitoringLocked()
	gen := mi.sampleGen
	mi.Unlock()
	if needInitialRead {
		mi.sampleInitial(srv, session, itemToMonitor, gen)
	}
	return mi
}

// ID returns the identifier of the MonitoredItem.
func (mi *DataChangeMonitoredItem) ID() uint32 {
	return mi.id
}

// Node returns the Node of the MonitoredItem.
func (mi *DataChangeMonitoredItem) Node() Node {
	return mi.node
}

// ItemToMonitor returns the ReadValueID of the MonitoredItem.
func (mi *DataChangeMonitoredItem) ItemToMonitor() ua.ReadValueID {
	return mi.itemToMonitor
}

// SamplingInterval returns the sampling interval in ms of the MonitoredItem.
func (mi *DataChangeMonitoredItem) SamplingInterval() float64 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.samplingInterval
}

// QueueSize returns the queue size of the MonitoredItem.
func (mi *DataChangeMonitoredItem) QueueSize() uint32 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.queueSize
}

// MonitoringMode returns the monitoring mode of the MonitoredItem.
func (mi *DataChangeMonitoredItem) MonitoringMode() ua.MonitoringMode {
	mi.RLock()
	defer mi.RUnlock()
	return mi.monitoringMode
}

// ClientHandle returns the client handle of the MonitoredItem.
func (mi *DataChangeMonitoredItem) ClientHandle() uint32 {
	mi.RLock()
	defer mi.RUnlock()
	return mi.clientHandle
}

// Triggered returns true when the MonitoredItem is triggered.
func (mi *DataChangeMonitoredItem) Triggered() bool {
	mi.RLock()
	defer mi.RUnlock()
	return mi.triggered
}

// SetTriggered sets when the MonitoredItem is triggered.
func (mi *DataChangeMonitoredItem) SetTriggered(val bool) {
	mi.Lock()
	defer mi.Unlock()
	mi.triggered = val
}

// Modify modifies the MonitoredItem.
func (mi *DataChangeMonitoredItem) Modify(req ua.MonitoredItemModifyRequest) ua.MonitoredItemModifyResult {
	mi.Lock()
	if mi.deleted {
		res := ua.MonitoredItemModifyResult{RevisedSamplingInterval: mi.samplingInterval, RevisedQueueSize: mi.queueSize}
		mi.Unlock()
		return res
	}
	mi.stopMonitoring()
	mi.sampleGen++
	mi.clientHandle = req.RequestedParameters.ClientHandle
	mi.discardOldest = req.RequestedParameters.DiscardOldest
	mi.setQueueSize(req.RequestedParameters.QueueSize)
	mi.setSamplingInterval(req.RequestedParameters.SamplingInterval)
	mi.setFilter(req.RequestedParameters.Filter)
	needInitialRead := mi.startMonitoringLocked()
	gen := mi.sampleGen
	srv, session, itemToMonitor := mi.srv, mi.session, mi.itemToMonitor
	res := ua.MonitoredItemModifyResult{RevisedSamplingInterval: mi.samplingInterval, RevisedQueueSize: mi.queueSize}
	mi.Unlock()
	if needInitialRead {
		mi.sampleInitial(srv, session, itemToMonitor, gen)
	}
	return res
}

// Delete deletes the DataMonitoredItem.
func (mi *DataChangeMonitoredItem) Delete() {
	mi.Lock()
	defer mi.Unlock()
	if mi.deleted {
		return
	}
	mi.deleted = true
	mi.stopMonitoring()
	mi.queue.Clear()
	mi.previousQueuedValue = ua.NewDataValue(nil, ua.BadWaitingForInitialData, time.Time{}, 0, time.Time{}, 0)
	mi.prequeue.Clear()
	mi.triggeredItems = nil
}

// SetMonitoringMode sets the MonitoringMode of the MonitoredItem.
func (mi *DataChangeMonitoredItem) SetMonitoringMode(mode ua.MonitoringMode) {
	mi.Lock()
	if mi.deleted {
		mi.Unlock()
		return
	}
	if mi.monitoringMode == mode {
		mi.Unlock()
		return
	}
	oldMode := mi.monitoringMode
	mi.stopMonitoring()
	mi.sampleGen++
	mi.monitoringMode = mode
	if mode == ua.MonitoringModeDisabled {
		mi.queue.Clear()
		mi.previousQueuedValue = ua.NewDataValue(nil, ua.BadWaitingForInitialData, time.Time{}, 0, time.Time{}, 0)
		atomic.AddUint32(&mi.sub.disabledMonitoredItemCount, 1)
	} else if oldMode == ua.MonitoringModeDisabled {
		atomic.AddUint32(&mi.sub.disabledMonitoredItemCount, ^uint32(0))
	}
	needInitialRead := mi.startMonitoringLocked()
	gen := mi.sampleGen
	srv, session, itemToMonitor := mi.srv, mi.session, mi.itemToMonitor
	mi.Unlock()
	if needInitialRead {
		mi.sampleInitial(srv, session, itemToMonitor, gen)
	}
}

func (mi *DataChangeMonitoredItem) setQueueSize(queueSize uint32) {
	if queueSize > maxQueueSize {
		queueSize = maxQueueSize
	}
	if queueSize < 1 {
		queueSize = 1
	}
	mi.queueSize = queueSize

	// trim to size
	overflow := false
	if mi.discardOldest {
		for mi.queue.Len() > int(mi.queueSize) {
			mi.queue.PopFront()
			overflow = true
		}
		if overflow && mi.queue.Len() > 1 {
			// set overflow bit of statuscode
			v := mi.queue.Front()
			v.StatusCode = ua.StatusCode(uint32(v.StatusCode) | ua.InfoTypeDataValue | ua.Overflow)
			mi.queue.Set(0, v)
		}
	} else {
		for mi.queue.Len() > int(mi.queueSize) {
			mi.queue.PopBack()
			overflow = true
		}
		if overflow && mi.queue.Len() > 1 {
			// set overflow bit of statuscode
			v := mi.queue.Back()
			v.StatusCode = ua.StatusCode(uint32(v.StatusCode) | ua.InfoTypeDataValue | ua.Overflow)
			mi.queue.Set(mi.queue.Len()-1, v)
		}
	}
}

func (mi *DataChangeMonitoredItem) setSamplingInterval(samplingInterval float64) {
	if math.IsNaN(samplingInterval) || math.IsInf(samplingInterval, 0) {
		samplingInterval = mi.subscriptionPublishingInterval
	}
	switch mi.itemToMonitor.AttributeID {
	case ua.AttributeIDValue:
		if samplingInterval < 0 {
			samplingInterval = mi.subscriptionPublishingInterval
		}
		if samplingInterval < mi.minSamplingInterval {
			samplingInterval = mi.minSamplingInterval
		}
		if samplingInterval > maxSamplingInterval {
			samplingInterval = maxSamplingInterval
		}
		if v, ok := mi.node.(*VariableNode); ok {
			if min := v.MinimumSamplingInterval(); !math.IsNaN(min) && !math.IsInf(min, 0) && samplingInterval < min {
				samplingInterval = min
			}
		}
	default:
		if samplingInterval < 0 {
			samplingInterval = mi.subscriptionPublishingInterval
		}
		if samplingInterval < mi.minSamplingInterval {
			samplingInterval = mi.minSamplingInterval
		}
		if samplingInterval > maxSamplingInterval {
			samplingInterval = maxSamplingInterval
		}
	}
	if math.IsNaN(samplingInterval) || math.IsInf(samplingInterval, 0) || samplingInterval < 0 {
		samplingInterval = maxSamplingInterval
	}
	mi.samplingInterval = samplingInterval
	mi.ti = time.Duration(mi.samplingInterval) * time.Millisecond
}

func (mi *DataChangeMonitoredItem) setFilter(filter any) {
	if dcf, ok := filter.(ua.DataChangeFilter); ok {
		mi.dataChangeFilter = dcf
	} else {
		mi.dataChangeFilter = ua.DataChangeFilter{Trigger: ua.DataChangeTriggerStatusValue}
	}
}

func (mi *DataChangeMonitoredItem) startMonitoringLocked() bool {
	mi.ts = time.Now()
	if mi.monitoringMode == ua.MonitoringModeDisabled {
		return false
	}
	if mi.srv != nil && mi.srv.Scheduler() != nil {
		mi.srv.Scheduler().Subscribe(time.Duration(mi.samplingInterval)*time.Millisecond, mi)
	}
	return mi.srv != nil
}

func (mi *DataChangeMonitoredItem) maxPrequeueLen() int {
	limit := int(mi.queueSize) * 4
	if limit < 1024 {
		limit = 1024
	}
	return limit
}

func (mi *DataChangeMonitoredItem) pushPrequeueLocked(v ua.DataValue) {
	limit := mi.maxPrequeueLen()
	for mi.prequeue.Len() >= limit {
		mi.prequeue.PopFront()
	}
	mi.prequeue.PushBack(v)
}

func (mi *DataChangeMonitoredItem) sampleInitial(srv *Server, session *Session, itemToMonitor ua.ReadValueID, gen uint64) {
	if srv == nil {
		return
	}
	v := srv.readValue(session, itemToMonitor)
	mi.Lock()
	if !mi.deleted && mi.monitoringMode != ua.MonitoringModeDisabled && mi.sampleGen == gen {
		mi.pushPrequeueLocked(v)
	}
	mi.Unlock()
}

func (mi *DataChangeMonitoredItem) stopMonitoring() {
	if mi.monitoringMode == ua.MonitoringModeDisabled || mi.srv == nil || mi.srv.Scheduler() == nil {
		return
	}
	mi.srv.Scheduler().Unsubscribe(time.Duration(mi.samplingInterval)*time.Millisecond, mi)
}

// Poll reads the value of the itemToMonitor.
func (mi *DataChangeMonitoredItem) Poll() {
	mi.RLock()
	if mi.deleted || mi.monitoringMode == ua.MonitoringModeDisabled {
		mi.RUnlock()
		return
	}
	gen := mi.sampleGen
	srv := mi.srv
	session := mi.session
	itemToMonitor := mi.itemToMonitor
	mi.RUnlock()

	if srv == nil {
		return
	}
	v := srv.readValue(session, itemToMonitor)

	mi.Lock()
	if !mi.deleted && mi.monitoringMode != ua.MonitoringModeDisabled && mi.sampleGen == gen {
		mi.pushPrequeueLocked(v)
	}
	mi.Unlock()
}

// ForceSample immediately reads the session-aware value into this monitored
// item's queues. Reporting items are enqueued unconditionally so a route
// change is observable even when the newly selected source has the same value,
// status, and timestamps as the previously selected source. Publishing still
// follows the subscription's normal cadence and notification limits.
func (mi *DataChangeMonitoredItem) ForceSample() {
	mi.Lock()
	if mi.deleted {
		mi.Unlock()
		return
	}
	// A forced resample represents a route boundary. Advance sampleGen so any
	// concurrent Poll/sampleInitial read from the previous route is discarded.
	mi.sampleGen++
	gen := mi.sampleGen
	mi.prequeue.Clear()
	mi.queue.Clear()
	if mi.monitoringMode == ua.MonitoringModeDisabled {
		mi.Unlock()
		return
	}
	srv := mi.srv
	session := mi.session
	itemToMonitor := mi.itemToMonitor
	mi.Unlock()

	if srv == nil {
		return
	}
	v := srv.readValue(session, itemToMonitor)

	mi.Lock()
	if mi.deleted || mi.monitoringMode == ua.MonitoringModeDisabled || mi.sampleGen != gen {
		mi.Unlock()
		return
	}
	mi.prequeue.Clear()
	mi.queue.Clear()
	var triggered []MonitoredItem
	if mi.monitoringMode == ua.MonitoringModeReporting {
		triggered = mi.enqueue(withTimestamps(v, mi.timestampsToReturn))
		mi.previousQueuedValue = v
	} else {
		// Sampling items retain the new source's value without bypassing
		// their OPC UA monitoring-mode semantics.
		mi.pushPrequeueLocked(v)
	}
	mi.Unlock()
	notifyTriggeredItems(triggered)
}

// QueueValue publishes a captured command result, including an equal-valued
// result of a different command. Unlike a route refresh it preserves already
// queued results. Normal client queue limits and publishing cadence still apply.
func (mi *DataChangeMonitoredItem) QueueValue(value ua.DataValue) {
	mi.Lock()
	if mi.deleted || mi.monitoringMode == ua.MonitoringModeDisabled {
		mi.Unlock()
		return
	}
	// Advance sampleGen so any in-flight Poll/sampleInitial read that captured
	// an older value before taking this lock is discarded instead of regressing
	// the explicit terminal result on the next publish pass.
	mi.sampleGen++
	mi.prequeue.Clear()
	triggered := mi.enqueue(withTimestamps(value, mi.timestampsToReturn))
	mi.previousQueuedValue = value
	mi.Unlock()
	notifyTriggeredItems(triggered)
}

// AddTriggeredItem adds a item to be triggered by this item.
func (mi *DataChangeMonitoredItem) AddTriggeredItem(item MonitoredItem) bool {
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
func (mi *DataChangeMonitoredItem) RemoveTriggeredItem(item MonitoredItem) bool {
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

func notifyTriggeredItems(items []MonitoredItem) {
	for _, item := range items {
		item.SetTriggered(true)
	}
}

func (mi *DataChangeMonitoredItem) enqueue(item ua.DataValue) []MonitoredItem {
	overflow := false
	if mi.discardOldest {
		for mi.queue.Len() >= int(mi.queueSize) {
			mi.queue.PopFront() // discard oldest
			overflow = true
		}
		mi.queue.PushBack(item)
		if overflow && mi.queueSize > 1 {
			// set overflow bit of statuscode
			v := mi.queue.Front()
			v.StatusCode = ua.StatusCode(uint32(v.StatusCode) | ua.InfoTypeDataValue | ua.Overflow)
			mi.queue.Set(0, v)
			if mi.sub != nil {
				atomic.AddUint32(&mi.sub.monitoringQueueOverflowCount, 1)
			}
		}
	} else {
		for mi.queue.Len() >= int(mi.queueSize) {
			mi.queue.PopBack() // discard newest
			overflow = true
		}
		mi.queue.PushBack(item)
		if overflow && mi.queueSize > 1 {
			// set overflow bit of statuscode
			v := mi.queue.Back()
			v.StatusCode = ua.StatusCode(uint32(v.StatusCode) | ua.InfoTypeDataValue | ua.Overflow)
			mi.queue.Set(mi.queue.Len()-1, v)
			if mi.sub != nil {
				atomic.AddUint32(&mi.sub.monitoringQueueOverflowCount, 1)
			}
		}
	}
	if len(mi.triggeredItems) == 0 {
		return nil
	}
	return append([]MonitoredItem(nil), mi.triggeredItems...)
}

func (mi *DataChangeMonitoredItem) resendTarget() (*Server, *Session, ua.ReadValueID, uint64, bool) {
	mi.RLock()
	defer mi.RUnlock()
	if mi.deleted || mi.monitoringMode != ua.MonitoringModeReporting || mi.queue.Len() > 0 || mi.srv == nil {
		return nil, nil, ua.ReadValueID{}, 0, false
	}
	return mi.srv, mi.session, mi.itemToMonitor, mi.sampleGen, true
}

func (mi *DataChangeMonitoredItem) applyResendValue(v ua.DataValue, gen uint64) bool {
	mi.Lock()
	if mi.deleted || mi.monitoringMode != ua.MonitoringModeReporting || mi.sampleGen != gen {
		mi.Unlock()
		return false
	}
	var triggered []MonitoredItem
	if mi.queue.Len() == 0 {
		triggered = mi.enqueue(withTimestamps(v, mi.timestampsToReturn))
		mi.previousQueuedValue = v
	}
	available := mi.queue.Len() > 0 && (mi.monitoringMode == ua.MonitoringModeReporting || mi.triggered)
	mi.Unlock()
	notifyTriggeredItems(triggered)
	return available
}

func (mi *DataChangeMonitoredItem) notifications(max int) (notifications []any, more bool) {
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

func (mi *DataChangeMonitoredItem) notificationsAvailable(tn time.Time, late bool, resend bool) bool {
	_ = late
	mi.Lock()
	if mi.deleted {
		mi.Unlock()
		return false
	}
	// if disabled, then report false.
	if mi.monitoringMode == ua.MonitoringModeDisabled {
		mi.ts = tn
		mi.Unlock()
		return false
	}
	var triggered []MonitoredItem
	// update queue and report if queue has notifications available.
	// if in sampling interval mode, queue the last value of each sampling interval
	if mi.ti > 0 {
		if mi.ts.IsZero() {
			mi.ts = tn
		} else {
			wallDiff := tn.Round(0).Sub(mi.ts.Round(0))
			monoDiff := tn.Sub(mi.ts)
			wallDrift := wallDiff - monoDiff
			if wallDiff < -mi.ti || wallDiff > 10*mi.ti || wallDrift < -mi.ti || wallDrift > mi.ti || monoDiff < -mi.ti {
				// Wall clock jumped (NTP step) or clock moved backward; re-anchor to tn.
				mi.ts = tn
			} else if monoDiff > 10*mi.ti {
				// Long stall without wall-clock jump; clamp so sampling loop stays bounded.
				mi.ts = tn.Add(-10 * mi.ti)
			}
		}
		// log.Printf("Sample from %s to %s", mi.ts.Add(-mi.ti).Format(time.StampMilli), tn.Format(time.StampMilli))
		v := mi.previousQueuedValue
		// for each interval
		for ; !mi.ts.After(tn); mi.ts = mi.ts.Add(mi.ti) {
			// for each value in prequeue
			for mi.prequeue.Len() > 0 {
				// peek
				peek := mi.prequeue.Front()
				// if timestamp is within sampling interval
				if !peek.ServerTimestamp.After(mi.ts) {
					v = peek
					mi.prequeue.PopFront()
					// log.Printf("Peek at %s take %s", mi.ts.Format(time.StampMilli), peek.ServerTimestamp.Format(time.StampMilli))
				} else {
					// log.Printf("Peek at %s leave %s", mi.ts.Format(time.StampMilli), peek.ServerTimestamp.Format(time.StampMilli))
					break
				}
			}
			// holding latest sample in v, enqueue it
			// v.ServerTimestamp = mi.ts
			// v.ServerPicoseconds = 0
			if mi.isDataChange(v, mi.previousQueuedValue) {
				if t := mi.enqueue(withTimestamps(v, mi.timestampsToReturn)); t != nil {
					triggered = t
				}
				mi.previousQueuedValue = v
			}
		}
	} else {
		// for each value in prequeue
		for mi.prequeue.Len() > 0 {
			v := mi.prequeue.PopFront()
			if mi.isDataChange(v, mi.previousQueuedValue) {
				if t := mi.enqueue(withTimestamps(v, mi.timestampsToReturn)); t != nil {
					triggered = t
				}
				mi.previousQueuedValue = v
			}
		}
	}
	var (
		needResend    bool
		srv           *Server
		session       *Session
		itemToMonitor ua.ReadValueID
		resendGen     uint64
	)
	if resend && mi.monitoringMode == ua.MonitoringModeReporting && mi.queue.Len() == 0 && mi.srv != nil {
		needResend = true
		srv = mi.srv
		session = mi.session
		itemToMonitor = mi.itemToMonitor
		resendGen = mi.sampleGen
	}
	available := mi.queue.Len() > 0 && (mi.monitoringMode == ua.MonitoringModeReporting || mi.triggered)
	mi.Unlock()

	notifyTriggeredItems(triggered)
	if needResend {
		v := srv.readValue(session, itemToMonitor)
		available = mi.applyResendValue(v, resendGen)
	}
	return available
}

func (mi *DataChangeMonitoredItem) isDataChange(current, previous ua.DataValue) bool {
	dcf := mi.dataChangeFilter
	switch dcf.Trigger {
	case ua.DataChangeTriggerStatus:
		return (current.StatusCode&0xFFFFF000 != previous.StatusCode&0xFFFFF000)
	case ua.DataChangeTriggerStatusValue:
		if current.StatusCode&0xFFFFF000 != previous.StatusCode&0xFFFFF000 {
			return true
		}
		switch ua.DeadbandType(dcf.DeadbandType) {
		case ua.DeadbandTypeNone:
			return !reflect.DeepEqual(current.Value, previous.Value)
		case ua.DeadbandTypeAbsolute:
			return !equalDeadbandAbsolute(current.Value, previous.Value, dcf.DeadbandValue)
		case ua.DeadbandTypePercent:
			return true
		}
	case ua.DataChangeTriggerStatusValueTimestamp:
		if current.StatusCode&0xFFFFF000 != previous.StatusCode&0xFFFFF000 {
			return true
		}
		if current.SourceTimestamp != previous.SourceTimestamp {
			return true
		}
		switch ua.DeadbandType(dcf.DeadbandType) {
		case ua.DeadbandTypeNone:
			return !reflect.DeepEqual(current.Value, previous.Value)
		case ua.DeadbandTypeAbsolute:
			return !equalDeadbandAbsolute(current.Value, previous.Value, dcf.DeadbandValue)
		case ua.DeadbandTypePercent:
			return true
		}
	}
	return true
}

func equalDeadbandAbsolute(current, previous ua.Variant, deadband float64) bool {
	if math.IsNaN(deadband) || deadband < 0 {
		return false
	}
	if current == nil || previous == nil {
		return current == previous
	}
	vc := reflect.ValueOf(current)
	vp := reflect.ValueOf(previous)
	if vc.Type() != vp.Type() {
		return false
	}
	switch vc.Kind() {
	case reflect.Array:
		for i := 0; i < vc.Len(); i++ {
			elemC, elemP := vc.Index(i), vp.Index(i)
			if !elemC.CanInterface() || !elemP.CanInterface() {
				return false
			}
			if !equalDeadbandAbsolute(elemC.Interface(), elemP.Interface(), deadband) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if vc.IsNil() != vp.IsNil() {
			return false
		}
		if vc.Len() != vp.Len() {
			return false
		}
		if vc.Len() == 0 {
			return true
		}
		// special case for []byte with zero deadband, which is common.
		if deadband == 0 && vc.Type().Elem().Kind() == reflect.Uint8 {
			return bytes.Equal(vc.Bytes(), vp.Bytes())
		}
		for i := 0; i < vc.Len(); i++ {
			elemC, elemP := vc.Index(i), vp.Index(i)
			if !elemC.CanInterface() || !elemP.CanInterface() {
				return false
			}
			if !equalDeadbandAbsolute(elemC.Interface(), elemP.Interface(), deadband) {
				return false
			}
		}
		return true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		a, b := vc.Int(), vp.Int()
		var diff uint64
		if a >= b {
			diff = uint64(a) - uint64(b)
		} else {
			diff = uint64(b) - uint64(a)
		}
		return float64(diff) <= deadband
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		a, b := vc.Uint(), vp.Uint()
		var diff uint64
		if a >= b {
			diff = a - b
		} else {
			diff = b - a
		}
		return float64(diff) <= deadband
	case reflect.Float32, reflect.Float64:
		return math.Abs(vc.Float()-vp.Float()) <= deadband
	}
	return false
}

// withTimestamps returns a new instance of DataValue with only the selected timestamps.
func withTimestamps(value ua.DataValue, timestampsToReturn ua.TimestampsToReturn) ua.DataValue {
	switch timestampsToReturn {
	case ua.TimestampsToReturnSource:
		return ua.NewDataValue(value.Value, value.StatusCode, value.SourceTimestamp, 0, time.Time{}, 0)
	case ua.TimestampsToReturnServer:
		return ua.NewDataValue(value.Value, value.StatusCode, time.Time{}, 0, value.ServerTimestamp, 0)
	case ua.TimestampsToReturnNeither:
		return ua.NewDataValue(value.Value, value.StatusCode, time.Time{}, 0, time.Time{}, 0)
	default:
		return value
	}
}
