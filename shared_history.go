package main

import (
	"context"
	"sync"
	"time"
)

const historyReadTimeout = 15 * time.Second

type historyRead struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	page    historySnapshot
	err     error
}

type historyReads struct {
	mu      sync.Mutex
	reads   map[string]*historyRead
	timeout time.Duration
}

// Peers observing the same immutable revision share one daemon request. Each
// caller can disconnect independently without cancelling the other readers.
func (h *historyReads) get(ctx context.Context, chat string, read func(context.Context) (historySnapshot, error)) (historySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return historySnapshot{}, err
	}
	h.mu.Lock()
	if h.reads == nil {
		h.reads = make(map[string]*historyRead)
	}
	entry := h.reads[chat]
	if entry == nil {
		timeout := h.timeout
		if timeout <= 0 {
			timeout = historyReadTimeout
		}
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		entry = &historyRead{done: make(chan struct{}), cancel: cancel}
		h.reads[chat] = entry
		go h.read(readCtx, chat, entry, read)
	}
	entry.waiters++
	h.mu.Unlock()
	defer h.release(chat, entry)
	select {
	case <-ctx.Done():
		return historySnapshot{}, ctx.Err()
	case <-entry.done:
		return entry.page, entry.err
	}
}

func (h *historyReads) read(ctx context.Context, chat string, entry *historyRead, read func(context.Context) (historySnapshot, error)) {
	defer entry.cancel()
	page, err := read(ctx)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	entry.page, entry.err = page, err
	if h.reads[chat] == entry {
		if err != nil {
			delete(h.reads, chat)
		} else {
			time.AfterFunc(200*time.Millisecond, func() {
				h.mu.Lock()
				h.removeLocked(chat, entry)
				h.mu.Unlock()
			})
		}
	}
	close(entry.done)
}

func (h *historyReads) release(chat string, entry *historyRead) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry.waiters--
	if entry.waiters == 0 {
		select {
		case <-entry.done:
		default:
			h.removeLocked(chat, entry)
			entry.cancel()
		}
	}
}

func (h *historyReads) removeLocked(chat string, entry *historyRead) {
	if h.reads[chat] == entry {
		delete(h.reads, chat)
	}
}

func (h *historyReads) invalidate(chat string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if chat == "" {
		clear(h.reads)
	} else {
		delete(h.reads, chat)
	}
}
