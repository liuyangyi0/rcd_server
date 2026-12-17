package app

import "testing"

func TestAckObservationSourceAndEpochIsolation(t *testing.T) {
	var acks ackObservations
	if acks.observe("a", "p", 12) != 1 || acks.observe("a", "p", 13) != 2 ||
		acks.observe("a", "other", 13) != 1 || acks.observe("ab", "p", 12) != 1 {
		t.Fatal("ACK notification sequence crossed a port or source")
	}
	if acks["a"]["p"].epoch != 13 || acks["ab"]["p"].epoch != 12 {
		t.Fatal("old connection epoch leaked")
	}
	delete(acks, "a")
	if acks["ab"]["p"].sequence != 1 || acks.observe("a", "p", 15) != 1 {
		t.Fatal("removing a source affected another source or retained old ACKs")
	}
}
