package server

import (
	"container/list"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/google/uuid"
)

const (
	minPublishingInterval        = 50.0
	maxPublishingInterval        = 60 * 1000.0
	minLifetime                  = 10 * 1000.0
	maxLifetime                  = 60 * 60 * 1000.0
	maxRetransmissionQueueLength = 128
)

var (
	subscriptionID = uint32(0)
)

// Subscription organizes MonitoredItems.
type Subscription struct {
	sync.RWMutex
	id                           uint32
	publishingInterval           float64
	maxLifetimeCount             uint32
	maxKeepAliveCount            uint32
	maxNotificationsPerPublish   uint32
	publishingEnabled            bool
	priority                     byte
	nextSequenceNumber           uint32
	cancelPublishing             chan struct{}
	items                        map[uint32]MonitoredItem
	keepAliveCount               uint32
	lifetimeCount                uint32
	moreNotifications            bool
	isLate                       bool
	resend                       bool
	session                      *Session
	manager                      *SubscriptionManager
	retransmissionQueue          *list.List
	diagnosticsNodeId            ua.NodeID
	sessionId                    ua.NodeID
	modifyCount                  uint32
	republishRequestCount        uint32
	republishMessageRequestCount uint32
	republishMessageCount        uint32
	publishRequestCount          uint32
	notificationsCount           uint32
	dataChangeNotificationsCount uint32
	eventNotificationsCount      uint32
	unacknowledgedMessageCount   uint32
	latePublishRequestCount      uint32
	monitoredItemCount           uint32
	disabledMonitoredItemCount   uint32
	monitoringQueueOverflowCount uint32
	deleted                      bool
}

// NewSubscription instantiates a new Subscription.
func NewSubscription(manager *SubscriptionManager, session *Session, publishingInterval float64, lifetimeCount uint32, maxKeepAliveCount uint32, maxNotificationsPerPublish uint32, publishingEnabled bool, priority byte) *Subscription {
	s := &Subscription{
		manager:             manager,
		session:             session,
		id:                  atomic.AddUint32(&subscriptionID, 1),
		publishingEnabled:   publishingEnabled,
		priority:            priority,
		nextSequenceNumber:  1,
		items:               make(map[uint32]MonitoredItem),
		retransmissionQueue: list.New(),
		diagnosticsNodeId:   ua.NewNodeIDGUID(1, uuid.New()),
		sessionId:           session.SessionId(),
	}
	s.setPublishingInterval(publishingInterval)
	s.setMaxKeepAliveCount(maxKeepAliveCount)
	s.setLifetimeCount(lifetimeCount)
	s.setMaxNotificationsPerPublish(maxNotificationsPerPublish)
	// s.startPublishing()
	return s
}

func (s *Subscription) IsExpired() bool {
	s.RLock()
	defer s.RUnlock()
	return s.lifetimeCount >= s.maxLifetimeCount
}

func (s *Subscription) Delete() {
	s.Lock()
	defer s.Unlock()
	s.deleteImpl()
}

func (s *Subscription) deleteImpl() {
	if s.deleted {
		return
	}
	s.deleted = true
	s.stopPublishingLocked()
	removed := int64(len(s.items))
	for id, item := range s.items {
		delete(s.items, id)
		item.Delete()
	}
	if removed > 0 && s.manager != nil {
		s.manager.releaseMonitoredItems(removed)
	}
	q := s.retransmissionQueue
	if q != nil {
		// log.Printf("Empty retransmissionQueue len: %d\n", q.Len())
		for e := q.Front(); e != nil; {
			next := e.Next()
			q.Remove(e)
			e.Value = nil
			e = next
		}
	}
	// Keep the maps and immutable owner references allocated. Service handlers
	// may already hold a Subscription pointer when deletion wins the race; the
	// deleted flag rejects their mutation without exposing a nil map/pointer.
}

func (s *Subscription) Items() []MonitoredItem {
	s.RLock()
	defer s.RUnlock()
	ret := []MonitoredItem{}
	for _, v := range s.items {
		ret = append(ret, v)
	}
	return ret
}

func (s *Subscription) ItemCount() int {
	s.RLock()
	defer s.RUnlock()
	return len(s.items)
}

func (s *Subscription) belongsToSession(session *Session) bool {
	s.RLock()
	defer s.RUnlock()
	return s.session == session
}

func (s *Subscription) FindItem(id uint32) (MonitoredItem, bool) {
	s.RLock()
	defer s.RUnlock()
	item, ok := s.items[id]
	return item, ok
}

func (s *Subscription) checkItemCapacity() ua.StatusCode {
	s.RLock()
	defer s.RUnlock()
	if s.deleted {
		return ua.BadSubscriptionIDInvalid
	}
	if s.manager != nil {
		if s.manager.maxMonitoredItemsPerSubscription > 0 && len(s.items) >= s.manager.maxMonitoredItemsPerSubscription {
			return ua.BadTooManyMonitoredItems
		}
		if s.manager.maxMonitoredItems > 0 && s.manager.totalMonitoredItems.Load() >= int64(s.manager.maxMonitoredItems) {
			return ua.BadTooManyMonitoredItems
		}
	}
	return ua.Good
}

func (s *Subscription) appendItemWithStatus(item MonitoredItem) ua.StatusCode {
	s.Lock()
	defer s.Unlock()
	if s.deleted || item == nil {
		return ua.BadSubscriptionIDInvalid
	}
	if _, ok := s.items[item.ID()]; ok {
		return ua.BadInternalError
	}
	if s.manager != nil {
		if s.manager.maxMonitoredItemsPerSubscription > 0 && len(s.items) >= s.manager.maxMonitoredItemsPerSubscription {
			return ua.BadTooManyMonitoredItems
		}
		if !s.manager.reserveMonitoredItem() {
			return ua.BadTooManyMonitoredItems
		}
	}
	s.items[item.ID()] = item
	s.monitoredItemCount++
	if item.MonitoringMode() == ua.MonitoringModeDisabled {
		atomic.AddUint32(&s.disabledMonitoredItemCount, 1)
	}
	return ua.Good
}

func (s *Subscription) AppendItem(item MonitoredItem) bool {
	return s.appendItemWithStatus(item) == ua.Good
}

func (s *Subscription) DeleteItem(id uint32) bool {
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return false
	}
	ret := false
	if item, ok := s.items[id]; ok {
		delete(s.items, id)
		item.Delete()
		s.monitoredItemCount--
		if s.manager != nil {
			s.manager.releaseMonitoredItems(1)
		}
		if item.MonitoringMode() == ua.MonitoringModeDisabled {
			atomic.AddUint32(&s.disabledMonitoredItemCount, ^uint32(0))
		}
		ret = true
	}
	return ret
}

func (s *Subscription) SetPublishingMode(publishingEnabled bool) {
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return
	}
	s.publishingEnabled = publishingEnabled
	s.lifetimeCount = 0
}

// monitoredItemContext snapshots the immutable owner pointers and the mutable
// publishing interval needed while constructing a MonitoredItem. Constructors
// must not read these fields directly because Modify and Delete may run at the
// same time as a service handler which already obtained this Subscription.
func (s *Subscription) monitoredItemContext() (*Server, *Session, float64, bool) {
	s.RLock()
	defer s.RUnlock()
	if s.deleted || s.manager == nil || s.manager.server == nil || s.session == nil {
		return nil, nil, 0, false
	}
	return s.manager.server, s.session, s.publishingInterval, true
}

func (s *Subscription) responseSettings() (float64, uint32, uint32) {
	s.RLock()
	defer s.RUnlock()
	return s.publishingInterval, s.maxLifetimeCount, s.maxKeepAliveCount
}

func (s *Subscription) priorityValue() byte {
	s.RLock()
	defer s.RUnlock()
	return s.priority
}

func (s *Subscription) resetLifetime() bool {
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return false
	}
	s.lifetimeCount = 0
	return true
}

func (s *Subscription) Modify(publishingInterval float64, lifetimeCount uint32, maxKeepAliveCount uint32, maxNotificationsPerPublish uint32, priority byte) {
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return
	}
	s.stopPublishingLocked()
	s.setPublishingInterval(publishingInterval)
	s.setMaxKeepAliveCount(maxKeepAliveCount)
	s.setLifetimeCount(lifetimeCount)
	s.setMaxNotificationsPerPublish(maxNotificationsPerPublish)
	s.priority = priority
	s.lifetimeCount = 0
	s.modifyCount++
	s.startPublishingLocked()
}

func (s *Subscription) setPublishingInterval(publishingInterval float64) {
	if math.IsNaN(publishingInterval) {
		publishingInterval = minPublishingInterval
	}
	if publishingInterval < minPublishingInterval {
		publishingInterval = minPublishingInterval
	}
	if publishingInterval > maxPublishingInterval {
		publishingInterval = maxPublishingInterval
	}
	s.publishingInterval = publishingInterval
}

func (s *Subscription) setMaxKeepAliveCount(maxKeepAliveCount uint32) {
	if maxKeepAliveCount == 0 {
		maxKeepAliveCount = 3
	}
	keepAliveInterval := float64(maxKeepAliveCount) * s.publishingInterval
	// keep alive interval cannot be longer than the max subscription lifetime.
	if keepAliveInterval > maxLifetime {
		maxKeepAliveCount = uint32(maxLifetime / s.publishingInterval)
		if maxKeepAliveCount < math.MaxUint32 {
			if math.Mod(maxLifetime, s.publishingInterval) != 0 {
				maxKeepAliveCount++
			}
		}
		keepAliveInterval = float64(maxKeepAliveCount) * s.publishingInterval
	}
	// the time between publishes cannot exceed the max publishing interval.
	if keepAliveInterval > maxPublishingInterval {
		maxKeepAliveCount = uint32(maxPublishingInterval / s.publishingInterval)
		if maxKeepAliveCount < math.MaxUint32 {
			if math.Mod(maxPublishingInterval, s.publishingInterval) != 0 {
				maxKeepAliveCount++
			}
		}
	}
	s.maxKeepAliveCount = maxKeepAliveCount
}

func (s *Subscription) setLifetimeCount(lifetimeCount uint32) {
	lifetimeInterval := float64(lifetimeCount) * s.publishingInterval
	// lifetime cannot be longer than the max subscription lifetime.
	if lifetimeInterval > maxLifetime {
		lifetimeCount = uint32(maxLifetime / s.publishingInterval)
		if lifetimeCount < math.MaxUint32 {
			if math.Mod(maxLifetime, s.publishingInterval) != 0 {
				lifetimeCount++
			}
		}
	}
	// the lifetime must be greater than the keepalive.
	if s.maxKeepAliveCount < math.MaxUint32/3 {
		if s.maxKeepAliveCount*3 > lifetimeCount {
			lifetimeCount = s.maxKeepAliveCount * 3
		}
		lifetimeInterval = float64(lifetimeCount) * s.publishingInterval
	} else {
		lifetimeCount = math.MaxUint32
		lifetimeInterval = math.MaxFloat64
	}
	// apply the minimum.
	if minLifetime > s.publishingInterval && minLifetime > lifetimeInterval {
		lifetimeCount = uint32(minLifetime / s.publishingInterval)

		if lifetimeCount < math.MaxUint32 {
			if math.Mod(minLifetime, s.publishingInterval) != 0 {
				lifetimeCount++
			}
		}
	}
	s.maxLifetimeCount = lifetimeCount
}

func (s *Subscription) setMaxNotificationsPerPublish(maxNotificationsPerPublish uint32) {
	if maxNotificationsPerPublish > 0 {
		s.maxNotificationsPerPublish = maxNotificationsPerPublish
		return
	}
	s.maxNotificationsPerPublish = math.MaxInt32
}

func (s *Subscription) acknowledge(seqNum uint32) bool {
	s.Lock()
	defer s.Unlock()
	if s.deleted || s.retransmissionQueue == nil {
		return false
	}
	q := s.retransmissionQueue
	for e := q.Front(); e != nil; e = e.Next() {
		if nm, ok := e.Value.(ua.NotificationMessage); ok && nm.SequenceNumber == seqNum {
			q.Remove(e)
			e.Value = nil
			return true
		}
	}
	return false
}

// republish serializes retransmission queue lookup with Publish,
// acknowledgements, and Delete, then releases the Subscription lock before
// invoking write so slow/blocked socket I/O cannot stall Server.Close() or
// subscription deletion. Retaining the entry until a later PublishRequest ACK
// or normal queue eviction preserves OPC UA retransmission semantics.
func (s *Subscription) republish(seqNum uint32, write func(ua.NotificationMessage) error) (bool, error) {
	s.Lock()
	atomic.AddUint32(&s.republishRequestCount, 1)
	atomic.AddUint32(&s.republishMessageRequestCount, 1)
	if s.deleted || s.retransmissionQueue == nil {
		s.Unlock()
		return false, nil
	}
	s.lifetimeCount = 0
	var matched ua.NotificationMessage
	found := false
	q := s.retransmissionQueue
	for e := q.Front(); e != nil; e = e.Next() {
		nm, ok := e.Value.(ua.NotificationMessage)
		if !ok || nm.SequenceNumber != seqNum {
			continue
		}
		matched = nm
		found = true
		break
	}
	s.Unlock()
	if !found {
		return false, nil
	}
	if err := write(matched); err != nil {
		return true, err
	}
	atomic.AddUint32(&s.republishMessageCount, 1)
	return true, nil
}

func (s *Subscription) startPublishing() {
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return
	}
	s.startPublishingLocked()
}

func (s *Subscription) startPublishingLocked() {
	// log.Printf("startPublishing %d \n", s.id)
	if s.cancelPublishing != nil {
		return
	}
	s.cancelPublishing = make(chan struct{})

	go func(done chan struct{}, interval time.Duration, f func(time.Time) error) {
		ticker := time.NewTicker(interval)
		for {
			select {
			case <-done:
				ticker.Stop()
				return
			case t := <-ticker.C:
				f(t.UTC())
			}
		}
	}(s.cancelPublishing, time.Duration(int64(s.publishingInterval))*time.Millisecond, s.publish)
}

func (s *Subscription) stopPublishing() {
	s.Lock()
	defer s.Unlock()
	s.stopPublishingLocked()
}

func (s *Subscription) stopPublishingLocked() {
	// log.Printf("stopPublishing %d \n", s.id)
	if s.cancelPublishing == nil {
		return
	}
	close(s.cancelPublishing)
	s.cancelPublishing = nil
}

// diagnosticsSnapshot returns a coherent view without exposing Subscription
// fields while publishing, modification, or deletion mutates them.
func (s *Subscription) DiagnosticsSnapshot() ua.SubscriptionDiagnosticsDataType {
	return s.diagnosticsSnapshot()
}

func (s *Subscription) diagnosticsSnapshot() ua.SubscriptionDiagnosticsDataType {
	s.RLock()
	defer s.RUnlock()
	return ua.SubscriptionDiagnosticsDataType{
		SessionID:                    s.sessionId,
		SubscriptionID:               s.id,
		Priority:                     s.priority,
		PublishingInterval:           s.publishingInterval,
		MaxKeepAliveCount:            s.maxKeepAliveCount,
		MaxLifetimeCount:             s.maxLifetimeCount,
		MaxNotificationsPerPublish:   s.maxNotificationsPerPublish,
		PublishingEnabled:            s.publishingEnabled,
		ModifyCount:                  s.modifyCount,
		RepublishRequestCount:        atomic.LoadUint32(&s.republishRequestCount),
		RepublishMessageRequestCount: atomic.LoadUint32(&s.republishMessageRequestCount),
		RepublishMessageCount:        atomic.LoadUint32(&s.republishMessageCount),
		PublishRequestCount:          s.publishRequestCount,
		DataChangeNotificationsCount: s.dataChangeNotificationsCount,
		EventNotificationsCount:      s.eventNotificationsCount,
		NotificationsCount:           s.notificationsCount,
		LatePublishRequestCount:      s.latePublishRequestCount,
		CurrentKeepAliveCount:        s.keepAliveCount,
		CurrentLifetimeCount:         s.lifetimeCount,
		UnacknowledgedMessageCount:   s.unacknowledgedMessageCount,
		MonitoredItemCount:           s.monitoredItemCount,
		DisabledMonitoredItemCount:   atomic.LoadUint32(&s.disabledMonitoredItemCount),
		MonitoringQueueOverflowCount: atomic.LoadUint32(&s.monitoringQueueOverflowCount),
		NextSequenceNumber:           s.nextSequenceNumber,
	}
}

type resendTarget struct {
	mi            *DataChangeMonitoredItem
	srv           *Server
	session       *Session
	itemToMonitor ua.ReadValueID
	gen           uint64
}

func (s *Subscription) advanceSequenceNumberLocked() {
	s.nextSequenceNumber++
	if s.nextSequenceNumber == 0 {
		s.nextSequenceNumber = 1
	}
}

func (s *Subscription) publish(tn time.Time) error {
	// log.Printf("onPublish id: %d, keepAlive: %d, lifetime: %d\n", s.id, s.keepAliveCount, s.lifetimeCount)
	s.Lock()
	if s.deleted {
		s.Unlock()
		return nil
	}
	resend := s.resend
	s.resend = false
	notificationsAvailable := false
	var resendTargets []resendTarget
	for _, item := range s.items {
		if item.notificationsAvailable(tn, false, false) {
			notificationsAvailable = true
		}
		if resend {
			if dc, ok := item.(*DataChangeMonitoredItem); ok {
				if srv, sess, readID, gen, need := dc.resendTarget(); need {
					resendTargets = append(resendTargets, resendTarget{
						mi:            dc,
						srv:           srv,
						session:       sess,
						itemToMonitor: readID,
						gen:           gen,
					})
				}
			}
		}
	}
	if len(resendTargets) > 0 {
		s.Unlock()
		for _, target := range resendTargets {
			v := target.srv.readValue(target.session, target.itemToMonitor)
			if target.mi.applyResendValue(v, target.gen) {
				notificationsAvailable = true
			}
		}
		s.Lock()
		if s.deleted {
			s.Unlock()
			return nil
		}
	}

	switch {
	case notificationsAvailable && s.publishingEnabled:
		sess := s.session
		if sess == nil {
			log.Printf("Subscription '%d' session in nil.\n", s.id)
			s.Unlock()
			return nil
		}
		s.Unlock()

		ch, requestid, req, results, ok, err := sess.removePublishRequest()
		if err != nil {
			return err
		}

		s.Lock()
		if s.deleted {
			s.Unlock()
			if ok {
				_ = sess.addPublishRequest(ch, requestid, req, results)
			}
			return nil
		}
		if ok {
			if status := sess.publishChannelStatus(ch); status != ua.Good {
				s.Unlock()
				return status
			}
			keepAliveDue := s.keepAliveCount+1 >= s.maxKeepAliveCount || s.publishRequestCount == 0
			more := false
			var nd []ua.ExtensionObject
			if !s.publishingEnabled {
				if !keepAliveDue {
					s.keepAliveCount++
					s.Unlock()
					_ = sess.addPublishRequest(ch, requestid, req, results)
					return nil
				}
			} else {
				maxN := int(s.maxNotificationsPerPublish)
				mins := make([]ua.MonitoredItemNotification, 0, 4)
				efls := make([]ua.EventFieldList, 0, 4)
				for _, item := range s.items {
					if item.MonitoringMode() != ua.MonitoringModeReporting && !item.Triggered() {
						continue
					}
					switch mi := item.(type) {
					case *EventMonitoredItem:
						encs, more1 := mi.notifications(maxN)
						for _, enc := range encs {
							if efs, ok := enc.([]ua.Variant); ok {
								efls = append(efls, ua.EventFieldList{ClientHandle: item.ClientHandle(), EventFields: efs})
								s.eventNotificationsCount++
								s.notificationsCount++
							}
						}
						more = more || more1
						maxN = maxN - len(encs)
					case *DataChangeMonitoredItem:
						encs, more1 := mi.notifications(maxN)
						for _, enc := range encs {
							if dv, ok := enc.(ua.DataValue); ok {
								mins = append(mins, ua.MonitoredItemNotification{ClientHandle: item.ClientHandle(), Value: dv})
								s.dataChangeNotificationsCount++
								s.notificationsCount++
							}
						}
						more = more || more1
						maxN = maxN - len(encs)
					}
				}
				nd = make([]ua.ExtensionObject, 0, 2)
				if len(mins) > 0 {
					nd = append(nd, ua.DataChangeNotification{MonitoredItems: mins})
				}
				if len(efls) > 0 {
					nd = append(nd, ua.EventNotificationList{Events: efls})
				}
				if len(nd) == 0 && !keepAliveDue {
					s.keepAliveCount++
					s.Unlock()
					_ = sess.addPublishRequest(ch, requestid, req, results)
					return nil
				}
			}
			var nm ua.NotificationMessage
			q := s.retransmissionQueue
			if len(nd) > 0 {
				nm = ua.NotificationMessage{
					SequenceNumber:   s.nextSequenceNumber,
					PublishTime:      tn,
					NotificationData: nd,
				}
				for e := q.Front(); e != nil && q.Len() >= maxRetransmissionQueueLength; {
					next := e.Next()
					q.Remove(e)
					e.Value = nil
					e = next
				}
				q.PushBack(nm)
				s.advanceSequenceNumberLocked()
			} else {
				nm = ua.NotificationMessage{
					SequenceNumber:   s.nextSequenceNumber,
					PublishTime:      time.Now(),
					NotificationData: nil,
				}
			}
			avail := make([]uint32, 0, 4)
			for e := q.Front(); e != nil; e = e.Next() {
				if msg, ok := e.Value.(ua.NotificationMessage); ok {
					avail = append(avail, msg.SequenceNumber)
				}
			}
			resp := &ua.PublishResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
				},
				SubscriptionID:           s.id,
				AvailableSequenceNumbers: avail,
				MoreNotifications:        more,
				NotificationMessage:      nm,
				Results:                  results,
				DiagnosticInfos:          nil,
			}
			s.unacknowledgedMessageCount = uint32(len(avail))
			s.publishRequestCount++
			s.keepAliveCount = 0
			s.lifetimeCount = 0
			s.isLate = false
			s.moreNotifications = more
			s.Unlock()

			return s.writePublish(ch, resp, requestid)
		}
		// only get here if no publishRequests are queued.
		if !s.publishingEnabled && s.keepAliveCount+1 < s.maxKeepAliveCount && s.publishRequestCount > 0 {
			s.keepAliveCount++
			s.Unlock()
			return nil
		}
		s.isLate = true
		s.lifetimeCount++
		expired := s.lifetimeCount >= s.maxLifetimeCount
		if expired {
			// log.Printf("Subscription '%d' expired.\n", s.id)
			nm := ua.NotificationMessage{
				SequenceNumber:   s.nextSequenceNumber,
				PublishTime:      time.Now(),
				NotificationData: []ua.ExtensionObject{ua.StatusChangeNotification{Status: ua.BadTimeout}},
			}
			select {
			case s.session.stateChanges <- &stateChangeOp{subscriptionId: s.id, message: nm}:
			default:
			}
			s.advanceSequenceNumberLocked()
			s.deleteImpl()
		}
		s.Unlock()
		if expired {
			s.manager.Delete(s)
		}
		return nil

	default:
		s.keepAliveCount++
		if s.keepAliveCount >= s.maxKeepAliveCount || s.publishRequestCount == 0 {
			sess := s.session
			if sess == nil {
				log.Printf("Subscription '%d' session in nil.\n", s.id)
				s.Unlock()
				return nil
			}
			s.Unlock()

			ch, requestid, req, results, ok, err := sess.removePublishRequest()
			if err != nil {
				return err
			}

			s.Lock()
			if s.deleted {
				s.Unlock()
				if ok {
					_ = sess.addPublishRequest(ch, requestid, req, results)
				}
				return nil
			}
			if ok {
				if status := sess.publishChannelStatus(ch); status != ua.Good {
					s.Unlock()
					return status
				}
				avail := make([]uint32, 0, 4)
				q := s.retransmissionQueue
				for e := q.Front(); e != nil; e = e.Next() {
					if nm, ok := e.Value.(ua.NotificationMessage); ok {
						avail = append(avail, nm.SequenceNumber)
					}
				}
				resp := &ua.PublishResponse{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHeader.RequestHandle,
					},
					SubscriptionID:           s.id,
					AvailableSequenceNumbers: avail,
					MoreNotifications:        false,
					NotificationMessage: ua.NotificationMessage{
						SequenceNumber:   s.nextSequenceNumber,
						PublishTime:      time.Now(),
						NotificationData: nil,
					},
					Results:         results,
					DiagnosticInfos: nil,
				}
				s.unacknowledgedMessageCount = uint32(len(avail))
				s.publishRequestCount++
				s.keepAliveCount = 0
				s.lifetimeCount = 0
				s.isLate = false
				s.Unlock()

				return s.writePublish(ch, resp, requestid)
			}
			// only get here if no publishRequests are queued.
			s.isLate = true
			s.lifetimeCount++
			expired := s.lifetimeCount >= s.maxLifetimeCount
			if expired {
				// log.Printf("Subscription '%d' expired.\n", s.id)
				nm := ua.NotificationMessage{
					SequenceNumber:   s.nextSequenceNumber,
					PublishTime:      time.Now(),
					NotificationData: []ua.ExtensionObject{ua.StatusChangeNotification{Status: ua.BadTimeout}},
				}
				select {
				case s.session.stateChanges <- &stateChangeOp{subscriptionId: s.id, message: nm}:
				default:
				}
				s.advanceSequenceNumberLocked()
				s.deleteImpl()
			}
			s.Unlock()
			if expired {
				s.manager.Delete(s)
			}
			return nil
		}
		s.Unlock()
		return nil
	}
}

func (s *Subscription) handleLatePublishRequest(ch *serverSecureChannel, requestid uint32, req *ua.PublishRequest, results []ua.StatusCode) (bool, error) {
	s.Lock()
	if s.deleted || !s.isLate {
		s.Unlock()
		return false, nil
	}
	if status := s.session.publishChannelStatus(ch); status != ua.Good {
		s.Unlock()
		return false, status
	}
	tn := time.Now()
	notificationsAvailable := false
	for _, item := range s.items {
		if item.notificationsAvailable(tn, true, false) {
			notificationsAvailable = true
		}
	}
	switch {
	case notificationsAvailable && s.publishingEnabled:
		// log.Printf("handleLatePublishRequest %d, %d\n", s.id, s.priority)
		more := false
		maxN := int(s.maxNotificationsPerPublish)
		mins := make([]ua.MonitoredItemNotification, 0, 4)
		efls := make([]ua.EventFieldList, 0, 4)
		for _, item := range s.items {
			if item.MonitoringMode() != ua.MonitoringModeReporting && !item.Triggered() {
				continue
			}
			switch mi := item.(type) {
			case *EventMonitoredItem:
				encs, more1 := mi.notifications(maxN)
				for _, enc := range encs {
					if efs, ok := enc.([]ua.Variant); ok {
						efls = append(efls, ua.EventFieldList{ClientHandle: item.ClientHandle(), EventFields: efs})
						s.eventNotificationsCount++
						s.notificationsCount++
					}
				}
				more = more || more1
				maxN = maxN - len(encs)
			case *DataChangeMonitoredItem:
				encs, more1 := mi.notifications(maxN)
				for _, enc := range encs {
					if dv, ok := enc.(ua.DataValue); ok {
						mins = append(mins, ua.MonitoredItemNotification{ClientHandle: item.ClientHandle(), Value: dv})
						s.dataChangeNotificationsCount++
						s.notificationsCount++
					}
				}
				more = more || more1
				maxN = maxN - len(encs)
			}
		}
		nd := make([]ua.ExtensionObject, 0, 2)
		if len(mins) > 0 {
			nd = append(nd, ua.DataChangeNotification{MonitoredItems: mins})
		}
		if len(efls) > 0 {
			nd = append(nd, ua.EventNotificationList{Events: efls})
		}
		var nm ua.NotificationMessage
		q := s.retransmissionQueue
		if len(nd) > 0 {
			nm = ua.NotificationMessage{
				SequenceNumber:   s.nextSequenceNumber,
				PublishTime:      tn,
				NotificationData: nd,
			}
			for e := q.Front(); e != nil && q.Len() >= maxRetransmissionQueueLength; {
				next := e.Next()
				q.Remove(e)
				e.Value = nil
				e = next
			}
			q.PushBack(nm)
			s.advanceSequenceNumberLocked()
		} else {
			nm = ua.NotificationMessage{
				SequenceNumber:   s.nextSequenceNumber,
				PublishTime:      time.Now(),
				NotificationData: nil,
			}
		}
		avail := make([]uint32, 0, 4)
		for e := q.Front(); e != nil; e = e.Next() {
			if msg, ok := e.Value.(ua.NotificationMessage); ok {
				avail = append(avail, msg.SequenceNumber)
			}
		}
		resp := &ua.PublishResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			SubscriptionID:           s.id,
			AvailableSequenceNumbers: avail,
			MoreNotifications:        more,
			NotificationMessage:      nm,
			Results:                  results,
			DiagnosticInfos:          nil,
		}
		s.publishRequestCount++
		s.latePublishRequestCount++
		s.unacknowledgedMessageCount = uint32(len(avail))
		s.keepAliveCount = 0
		s.lifetimeCount = 0
		s.moreNotifications = more
		if !more {
			s.isLate = false
		}
		s.Unlock()

		if err := s.writePublish(ch, resp, requestid); err != nil {
			return true, err
		}
		return true, nil

	default:
		if s.keepAliveCount >= s.maxKeepAliveCount || s.publishRequestCount == 0 {
			avail := make([]uint32, 0, 4)
			q := s.retransmissionQueue
			for e := q.Front(); e != nil; e = e.Next() {
				if nm, ok := e.Value.(ua.NotificationMessage); ok {
					avail = append(avail, nm.SequenceNumber)
				}
			}
			resp := &ua.PublishResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
				},
				SubscriptionID:           s.id,
				AvailableSequenceNumbers: avail,
				MoreNotifications:        false,
				NotificationMessage: ua.NotificationMessage{
					SequenceNumber:   s.nextSequenceNumber,
					PublishTime:      time.Now(),
					NotificationData: nil,
				},
				Results:         results,
				DiagnosticInfos: nil,
			}
			s.publishRequestCount++
			s.latePublishRequestCount++
			s.unacknowledgedMessageCount = uint32(len(avail))
			s.keepAliveCount = 0
			s.lifetimeCount = 0
			s.isLate = false
			s.Unlock()

			if err := s.writePublish(ch, resp, requestid); err != nil {
				return true, err
			}
			return true, nil
		}
		s.Unlock()
	}
	return false, nil
}

func (s *Subscription) resendData() {
	// log.Printf("resendData %d \n", s.id)
	s.Lock()
	defer s.Unlock()
	if s.deleted {
		return
	}
	s.resend = true
}

// A failed transport must leave a keepalive due on the replacement channel.
func (s *Subscription) writePublish(ch *serverSecureChannel, resp *ua.PublishResponse, id uint32) error {
	err := ch.Write(resp, id)
	if err != nil {
		s.Lock()
		if !s.deleted && s.keepAliveCount == 0 {
			s.keepAliveCount = s.maxKeepAliveCount
			s.isLate = true
		}
		s.Unlock()
	}
	return err
}
