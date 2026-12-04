package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompetingApprovalReceipts(t *testing.T) {
	a := &agent{}
	item := &proposal{ID: "id", Chat: "chat"}
	done := make(chan error, 1)
	go func() { done <- a.awaitApproval(t.Context(), item) }()
	for len(a.pendingCommands("chat")) == 0 {
		select {
		case <-t.Context().Done():
			t.Fatal("no proposal")
		case <-time.After(time.Millisecond):
		}
	}
	results := make(chan approvalReceipt, 2)
	var concurrent sync.WaitGroup
	for _, status := range []string{"denied", "allowed"} {
		concurrent.Go(func() {
			outcome, err := a.decide("id", "chat", status)
			if err != nil {
				t.Error(err)
			}
			results <- outcome
		})
	}
	concurrent.Wait()
	first, second := <-results, <-results
	if first != second || first.Revision != 1 {
		t.Fatalf("competing approvals diverged: %+v %+v", first, second)
	}
	if err := <-done; (first.Status == "allowed") != (err == nil) {
		t.Fatalf("tool did not honor decision: %v", err)
	}
	if err := a.awaitApproval(t.Context(), item); err == nil {
		t.Fatal("duplicate tool request must not execute")
	}
	if _, err := a.decide("id", "other", "allowed"); err == nil {
		t.Fatal("cross-chat receipt")
	}
}

func TestSharedHistoryReadAndInvalidation(t *testing.T) {
	var reads historyReads
	var count atomic.Int32
	read := func(context.Context) (historySnapshot, error) {
		count.Add(1)
		return historySnapshot{Project: "one"}, nil
	}
	if _, err := reads.get(t.Context(), "chat", read); err != nil {
		t.Fatal(err)
	}
	page, err := reads.get(t.Context(), "chat", read)
	if page.Project != "one" || err != nil || count.Load() != 1 {
		t.Fatalf("second reader refetched: %+v %v %d", page, err, count.Load())
	}
	reads.invalidate("chat")
	_, _ = reads.get(t.Context(), "chat", read)
	if count.Load() != 2 {
		t.Fatal("invalidation retained old page")
	}
}
