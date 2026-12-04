package main

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestHistoryDigestMatchesUTF8WireVector(t *testing.T) {
	page := historySnapshot{
		Project: "p/目录",
		More:    true,
		Messages: []historyMessage{
			{Seq: 9, ID: "m1", Role: "user", Text: "进度🙂\n"},
			{Seq: 10, ID: "m2", Role: "tool", Text: "a\x00b", Tool: "read", Error: "错误", Status: "done"},
		},
		Approvals: []proposal{{ID: "a1", Command: "echo 测试", Directory: "/tmp/工程"}},
	}
	const want = "2ed4a6439970683f0db43062aff225112a10a202cfb547f58d8bcacb119d2a03"
	if digest := page.digest(); digest != want {
		t.Fatalf("history digest %s, want %s", digest, want)
	}
}

func TestSharedHistoryCancelsWhenLastWaiterLeaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	second, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	var reads historyReads
	started := make(chan context.Context, 2)
	finishRead := make(chan struct{})
	defer close(finishRead)
	read := func(ctx context.Context) (historySnapshot, error) {
		started <- ctx
		<-ctx.Done()
		<-finishRead
		return historySnapshot{}, ctx.Err()
	}
	results := make(chan error, 2)
	wait := func(ctx context.Context) {
		_, err := reads.get(ctx, "chat", read)
		results <- err
	}
	go wait(first)
	var readCtx context.Context
	select {
	case readCtx = <-started:
	case <-ctx.Done():
		t.Fatal("shared read did not start")
	}
	go wait(second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		reads.mu.Lock()
		entry := reads.reads["chat"]
		joined := entry != nil && entry.waiters == 2
		reads.mu.Unlock()
		if joined {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("both callers did not join the shared read")
		}
	}
	cancelWaiter := func(stop context.CancelFunc) {
		t.Helper()
		stop()
		select {
		case err := <-results:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled history result: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("history waiter did not cancel")
		}
	}
	cancelWaiter(cancelFirst)
	if readCtx.Err() != nil {
		t.Fatal("the first disconnect cancelled a read with another subscriber")
	}
	cancelWaiter(cancelSecond)
	if !errors.Is(readCtx.Err(), context.Canceled) {
		t.Fatal("the last disconnect did not cancel the shared read")
	}
	page, err := reads.get(ctx, "chat", func(context.Context) (historySnapshot, error) {
		return historySnapshot{Project: "fresh"}, nil
	})
	if err != nil || page.Project != "fresh" {
		t.Fatalf("reconnect did not start a fresh read: %+v, %v", page, err)
	}
}

func TestSharedHistoryReadTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	reads := historyReads{timeout: 30 * time.Millisecond}
	_, err := reads.get(ctx, "chat", func(ctx context.Context) (historySnapshot, error) {
		<-ctx.Done()
		return historySnapshot{}, ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("shared read exceeded its own deadline: %v (caller: %v)", err, ctx.Err())
	}
	reads.mu.Lock()
	pending := len(reads.reads)
	reads.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d history reads remained after timeout", pending)
	}
}

func TestHistoryUpdateSendsOnlyAppendedText(t *testing.T) {
	view := historyWatch{
		subscription: "watch",
		snapshot: historySnapshot{
			Messages: []historyMessage{
				{Seq: 10, ID: "10", Role: "user", Text: "先前已经显示过的整条提问"},
				{Seq: 11, ID: "11", Role: "assistant", Text: "我先检查", Status: "streaming"},
			},
			Busy: true,
		},
	}
	next := view.snapshot
	next.Messages = append([]historyMessage(nil), next.Messages...)
	next.Messages[1].Text += "连接状态"
	update, changed := view.update(next)
	if !changed || update.Revision != 1 || len(update.Messages) != 1 || update.Digest != "" {
		t.Fatalf("unexpected update: %#v", update)
	}
	edit := update.Messages[0]
	if edit.Seq != 11 || edit.Append != "连接状态" || edit.Message != nil {
		t.Fatalf("expected only the new text, got %#v", edit)
	}
	packet, err := pack(update)
	if err != nil {
		t.Fatal(err)
	}
	for _, previous := range []string{"先前已经显示过的整条提问", "我先检查"} {
		if bytes.Contains(packet, []byte(previous)) {
			t.Fatalf("previous text included in update: %q", previous)
		}
	}
}

func TestHistoryUpdateReconcilesCompletedMessageAndApprovals(t *testing.T) {
	prior := historySnapshot{
		Messages: []historyMessage{
			{Seq: 3, ID: "old", Role: "user", Text: "older window"},
			{Seq: 4, ID: "streaming", Role: "assistant", Text: "已检查"},
		},
		Approvals: []proposal{{ID: "approved"}},
		Busy:      true,
	}
	next := historySnapshot{
		Messages: []historyMessage{
			{Seq: 4, ID: "final", Role: "assistant", Text: "已检查", Status: "done"},
			{Seq: 5, ID: "result", Role: "tool", Text: "ok"},
		},
		Approvals: []proposal{},
		More:      true,
	}
	view := historyWatch{snapshot: prior, revision: 6}
	change, changed := view.update(next)
	if !changed || change.Revision != 7 || len(change.Removed) != 1 || change.Removed[0] != 3 || len(change.Messages) != 2 {
		t.Fatalf("unexpected history changes: %#v", change)
	}
	edit := change.Messages[0]
	if edit.Message == nil || !edit.KeepText || edit.Message.Text != "" || edit.Message.ID != "final" {
		t.Fatalf("completing a message should retain its existing text: %#v", edit)
	}
	if change.Approvals == nil || len(*change.Approvals) != 0 || change.Busy == nil || *change.Busy || change.More == nil || !*change.More {
		t.Fatalf("missing explicit approval or status changes: %#v", change)
	}
	if change.Digest != next.digest() {
		t.Fatalf("completed revision has digest %q", change.Digest)
	}
	published := newHistoryWatch("", "", change.Revision, next, change.Digest)
	if noChange, changed := published.update(next); changed {
		t.Fatalf("unchanged history should not produce a frame: %#v", noChange)
	}
}

func TestHistoryCheckQueuesReconciliationAndRejectsStaleWatch(t *testing.T) {
	p := &peer{updates: make(chan struct{}, 1)}
	page := historySnapshot{Project: "local"}
	p.startHistoryWatch("chat", historyWatchResponse{Subscription: "first", History: page, Digest: page.digest()})
	<-p.updates
	response := p.checkHistory("chat", "first")
	if response["revision"] != 0 || response["digest"] != page.digest() || response["subscription"] != "first" {
		t.Fatalf("unexpected check response: %#v", response)
	}
	select {
	case <-p.updates:
	default:
		t.Fatal("history.check must reconcile against local history")
	}
	for _, pair := range [][2]string{{"chat", "stale"}, {"other", "first"}} {
		stale := p.checkHistory(pair[0], pair[1])
		if len(stale) != 2 || stale["reset"] != true || stale["subscription"] != pair[1] {
			t.Fatalf("stale watch returned %#v", stale)
		}
	}
}

func TestConcurrentChecksUseOnePublishedRevision(t *testing.T) {
	const revisions = 60
	views := make([]*historyWatch, revisions)
	expected := make([]string, revisions)
	for revision := range views {
		page := historySnapshot{Busy: true, Messages: []historyMessage{{Seq: 1, Text: strconv.Itoa(revision)}}}
		views[revision] = newHistoryWatch("chat", "watch", revision, page, "")
		expected[revision] = page.digest()
	}
	p := &peer{history: views[0], updates: make(chan struct{}, 1)}
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range revisions {
				result := p.checkHistory("chat", "watch")
				revision := result["revision"].(int)
				if result["digest"] != expected[revision] {
					t.Errorf("checksum does not correspond to revision %d", revision)
					return
				}
			}
		}()
	}
	close(start)
	for _, published := range views[1:] {
		p.mu.Lock()
		p.history = published
		p.mu.Unlock()
	}
	readers.Wait()
}

func TestHistoryReplySourceDigestAndMetadataOnlyUpdate(t *testing.T) {
	duration, input, output := int64(725), int64(0), int64(9)
	source := historyReplySource{
		Model: "model-one", GroupID: "3", GroupName: "研究分组", API: "openai-responses", Provider: "openai",
		DurationMs: &duration, InputTokens: &input, OutputTokens: &output, FinishReason: "stop", Status: "done",
	}
	message := historyMessage{Seq: 10, ID: "m2", Role: "assistant", Text: "你好🙂", Status: "done", Source: &source}
	page := historySnapshot{DigestVersion: 2, Project: "p/目录", Messages: []historyMessage{message}}
	if got := page.digest(); got != "862200648c17a98429eb7505161856338a6cbdc0015fb2723342ed0cae04aeed" {
		t.Fatalf("reply metadata digest = %s", got)
	}
	view := historyWatch{snapshot: page}
	independentlyRead := message
	sameSource := source
	independentlyRead.Source = &sameSource
	next := historySnapshot{Project: page.Project, Messages: []historyMessage{independentlyRead}}
	if _, changed := view.update(next); changed {
		t.Fatal("equal metadata published a redundant edit")
	}

	sameSource.GroupName = "重命名"
	update, changed := view.update(next)
	if !changed || len(update.Messages) != 1 || !update.Messages[0].KeepText || update.Messages[0].Message.Source.GroupName != sameSource.GroupName {
		t.Fatalf("metadata update = %#v", update)
	}
	next.DigestVersion = 2
	if update.Digest != next.digest() || update.Digest == page.digest() {
		t.Fatal("metadata was omitted from the checksum")
	}
	page.DigestVersion, next.DigestVersion = 0, 0
	if next.digest() != page.digest() {
		t.Fatal("legacy checksum changed")
	}
}
