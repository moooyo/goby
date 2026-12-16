package main

import (
	"reflect"
	"sync"
)

type liveSessionsChangedEvent struct{}
type jobsChangedEvent struct{}

// eventBus is a lightweight, typed, pure-stdlib in-process pub/sub bus used by
// cmd/goby to wire domain notifications top-down without forward-declared
// handler closure pointers.
type eventBus struct {
	mu   sync.RWMutex
	subs map[reflect.Type][]any
}

func newEventBus() *eventBus {
	return &eventBus{subs: make(map[reflect.Type][]any)}
}

func subscribe[T any](b *eventBus, fn func(T)) {
	if b == nil || fn == nil {
		return
	}
	t := reflect.TypeOf((*T)(nil)).Elem()
	b.mu.Lock()
	b.subs[t] = append(b.subs[t], fn)
	b.mu.Unlock()
}

func publish[T any](b *eventBus, ev T) {
	if b == nil {
		return
	}
	t := reflect.TypeOf((*T)(nil)).Elem()
	b.mu.RLock()
	raw := append([]any(nil), b.subs[t]...)
	b.mu.RUnlock()
	for _, s := range raw {
		s.(func(T))(ev)
	}
}

// pressureRegistry aggregates runtime playback/IO backpressure predicates registered
// as components come online, avoiding forward-declared service pointers in NewNode.
type pressureRegistry struct {
	mu     sync.RWMutex
	checks []func() bool
}

func (p *pressureRegistry) add(fn func() bool) {
	if p == nil || fn == nil {
		return
	}
	p.mu.Lock()
	p.checks = append(p.checks, fn)
	p.mu.Unlock()
}

func (p *pressureRegistry) active() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	checks := p.checks
	p.mu.RUnlock()
	for _, fn := range checks {
		if fn() {
			return true
		}
	}
	return false
}
