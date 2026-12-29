package server

import (
	"github.com/awcullen/opcua/ua"
	"testing"
	"time"
)

func TestCommandNotificationsPreserveEqualResultsAndSessionIsolation(t *testing.T) {
	srv := newForkUnitServer()
	id := ua.NewNodeIDString(2, "COM1_Send")
	node := NewVariableNode(srv, id, ua.NewQualifiedName(2, "COM1_Send"), ua.NewLocalizedText("COM1_Send", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue("3", ua.BadTimeout, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDString, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil)
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}
	sender, observer := newForkSession(srv, "sender"), newForkSession(srv, "observer")
	for _, s := range []*Session{sender, observer} {
		if err := srv.sessionManager.Add(s); err != nil {
			t.Fatal(err)
		}
	}
	first := addDisabledMonitoredItem(t, srv, sender, node)
	second := addDisabledMonitoredItem(t, srv, observer, node)
	first.monitoringMode = ua.MonitoringModeReporting
	first.queueSize = 8
	first.discardOldest = true
	first.prequeue.PushBack(ua.NewDataValue("2", ua.Good, time.Time{}, 0, time.Now(), 0))
	for i := 0; i < 3; i++ {
		v := ua.NewDataValue("3", ua.BadTimeout, time.Unix(int64(i+1), 0), 0, time.Now(), 0)
		if count := srv.QueueSessionNodeValue(sender.SessionId(), id, v); count != 1 {
			t.Fatalf("count=%d", count)
		}
	}
	if first.prequeue.Len() != 0 {
		t.Fatal("stale polling sample retained")
	}
	if second.queue.Len() != 0 || second.prequeue.Len() != 0 {
		t.Fatal("result leaked to observer")
	}
	values, more := first.notifications(8)
	if more || len(values) != 3 {
		t.Fatalf("notifications=%d more=%v", len(values), more)
	}
	for i, value := range values {
		v := value.(ua.DataValue)
		if v.Value != "3" || v.StatusCode != ua.BadTimeout || !v.SourceTimestamp.Equal(time.Unix(int64(i+1), 0)) {
			t.Fatalf("notification=%+v", v)
		}
	}
	first.monitoringMode = ua.MonitoringModeDisabled
	srv.QueueSessionNodeValue(sender.SessionId(), id, ua.NewDataValue("1", ua.Good, time.Now(), 0, time.Now(), 0))
	if first.queue.Len() != 0 {
		t.Fatal("disabled monitor received command")
	}
}

func TestQueueValueAdvancesSampleGenAndNotifiesTriggeredItems(t *testing.T) {
	srv := newForkUnitServer()
	id := ua.NewNodeIDString(2, "COM1_Send")
	trigID := ua.NewNodeIDString(2, "COM1_TriggerTarget")
	pollEntered := make(chan struct{})
	pollRelease := make(chan struct{})

	node := NewVariableNode(srv, id, ua.NewQualifiedName(2, "COM1_Send"), ua.NewLocalizedText("COM1_Send", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue("2", ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDString, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil)
	node.SetReadValueHandler(func(_ *Session, _ ua.ReadValueID) ua.DataValue {
		close(pollEntered)
		<-pollRelease
		return ua.NewDataValue("2", ua.Good, time.Unix(1, 0), 0, time.Now(), 0)
	})
	trigNode := NewVariableNode(srv, trigID, ua.NewQualifiedName(2, "COM1_TriggerTarget"), ua.NewLocalizedText("COM1_TriggerTarget", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue("0", ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDString, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil)
	if err := srv.namespaceManager.AddNodes(node, trigNode); err != nil {
		t.Fatal(err)
	}
	sess := newForkSession(srv, "sender")
	if err := srv.sessionManager.Add(sess); err != nil {
		t.Fatal(err)
	}

	mi := addDisabledMonitoredItem(t, srv, sess, node)
	mi.monitoringMode = ua.MonitoringModeReporting
	mi.queueSize = 4
	mi.discardOldest = true

	linked := addDisabledMonitoredItem(t, srv, sess, trigNode)
	linked.monitoringMode = ua.MonitoringModeSampling
	if !mi.AddTriggeredItem(linked) {
		t.Fatal("failed to add triggered item")
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		mi.Poll()
	}()
	<-pollEntered

	// Terminal command result arrives while Poll() holds an older read in flight.
	mi.QueueValue(ua.NewDataValue("3", ua.BadTimeout, time.Unix(2, 0), 0, time.Now(), 0))
	close(pollRelease)
	<-pollDone

	if mi.prequeue.Len() != 0 {
		t.Fatalf("in-flight Poll wrote stale sample into prequeue after QueueValue: len=%d", mi.prequeue.Len())
	}
	if !linked.Triggered() {
		t.Fatal("QueueValue did not notify linked triggered item")
	}
	values, more := mi.notifications(4)
	if more || len(values) != 1 {
		t.Fatalf("notifications = %d (more=%v), want 1", len(values), more)
	}
	got := values[0].(ua.DataValue)
	if got.Value != "3" || got.StatusCode != ua.BadTimeout {
		t.Fatalf("notification = %+v, want 3/BadTimeout", got)
	}
}
