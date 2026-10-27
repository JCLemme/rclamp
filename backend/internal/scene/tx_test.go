package scene

import (
	"testing"
	"time"
)

// withTestNode appends a plain JS node (id 7) and its mailbox, for tests
// that mutate the scene without starting workers.
func withTestNode(m *Manager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
}

// TestTransactAppliesBatch: mutations through Tx land exactly as their
// public Manager counterparts do.
func TestTransactAppliesBatch(t *testing.T) {
	m := sceneTestManager(t)
	withTestNode(m)

	m.Transact(func(tx *Tx) {
		if tx.Len() != 2 {
			t.Fatalf("Len = %d, want 2", tx.Len())
		}
		if !tx.SetMuted(7, true) {
			t.Fatal("mute 7: false")
		}
		if !tx.SetMask(7, []int{1}) {
			t.Fatal("mask 7: false")
		}
		if tx.SetMuted(99, true) {
			t.Fatal("mute unknown id: true")
		}
	})

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.nodes[1].muted.Load() {
		t.Fatal("node not muted after batch")
	}
	if m.nodes[1].mask.Load() == nil {
		t.Fatal("node mask not set after batch")
	}
}

// TestTransactExcludesPumpTick is the atomicity contract scheduled API
// batches rely on: the pump ticks under the same lock Transact holds, so a
// tick cannot interleave inside a batch. Stall a batch between two
// mutations; a tick issued mid-batch must wait it out.
func TestTransactExcludesPumpTick(t *testing.T) {
	m := sceneTestManager(t)
	withTestNode(m)

	inBatch := make(chan struct{})
	finish := make(chan struct{})
	batchDone := make(chan struct{})
	go func() {
		m.Transact(func(tx *Tx) {
			tx.SetMuted(7, true)
			close(inBatch)
			<-finish
			tx.SetMuted(7, false)
		})
		close(batchDone)
	}()
	<-inBatch

	var lastSeq uint64
	ticked := make(chan struct{})
	go func() {
		m.roomTick(time.Now(), &lastSeq)
		close(ticked)
	}()
	select {
	case <-ticked:
		t.Fatal("pump tick ran mid-batch: no batch/tick exclusivity")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	<-batchDone
	select {
	case <-ticked:
	case <-time.After(2 * time.Second):
		t.Fatal("pump tick never ran after the batch ended")
	}
}
