// Package forkhang is fork code: it runs work that makes file system calls
// which may never return, such as an open that waits for a macOS privacy
// prompt or a stat on a dead network mount. Such a call cannot be canceled,
// so its goroutine stays until the call returns. The package bounds how long
// a caller waits for it and how many goroutines wait at the same time.
package forkhang

import (
	"context"
	"sync"
	"time"

	"github.com/coder/quartz"
)

const (
	// PassWait bounds how long a caller waits for its pass. A slow pass that
	// takes longer still completes.
	PassWait = 5 * time.Second
	// LeaveGrace is how long a caller whose context ended waits for its work
	// to notice that.
	LeaveGrace = time.Second
)

// Slot runs one piece of work at a time. The zero value is ready to use.
type Slot struct {
	once sync.Once
	sem  chan struct{}
}

// Do waits for the slot and runs fn in it. When ctx ends, Do gives fn
// LeaveGrace to return and then returns the error of ctx without it. fn
// keeps the slot until it returns, so work that hangs keeps one goroutine
// however often it is asked for. fn must not publish anything after its ctx
// ended.
func Do[T any](ctx context.Context, clock quartz.Clock, s *Slot, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	s.once.Do(func() { s.sem = make(chan struct{}, 1) })
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	type result struct {
		val T
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-s.sem }()
		val, err := fn(ctx)
		done <- result{val: val, err: err}
	}()
	select {
	case res := <-done:
		return res.val, res.err
	case <-ctx.Done():
	}
	timer := clock.NewTimer(LeaveGrace, "forkhang", "leave")
	defer timer.Stop()
	select {
	case res := <-done:
		return res.val, res.err
	case <-timer.C:
		return zero, ctx.Err()
	}
}

// Passes runs passes over the same state one after another, on one
// goroutine at a time. A caller that arrives while a pass runs shares the
// next pass with the callers after it, and the newest of them says what that
// pass does. The zero value is ready to use.
type Passes struct {
	mu sync.Mutex
	// cur runs, and next runs after it.
	cur, next *pass
	// overdue is set while callers do not wait: a caller gave up after
	// PassWait and the pass that ran then has not returned.
	overdue bool
}

type pass struct {
	fn   func()
	done chan struct{}
	// left is set when a caller returned before the pass did.
	left bool
}

// Run runs fn as a pass and waits for it, until ctx ends or PassWait went
// by. While an earlier pass is overdue it does not wait at all. onLate, when
// set, runs after an overdue pass returned. It must not wait for a pass.
func (p *Passes) Run(ctx context.Context, clock quartz.Clock, fn, onLate func()) {
	p.mu.Lock()
	mine := p.next
	switch {
	case p.cur == nil:
		mine = &pass{fn: fn, done: make(chan struct{})}
		p.cur = mine
		go p.loop(mine, onLate)
	case mine == nil:
		mine = &pass{fn: fn, done: make(chan struct{})}
		p.next = mine
	default:
		mine.fn = fn
	}
	overdue := p.overdue
	mine.left = mine.left || overdue
	p.mu.Unlock()
	if overdue {
		return
	}
	timer := clock.NewTimer(PassWait, "forkhang", "pass")
	defer timer.Stop()
	timedOut := false
	select {
	case <-mine.done:
		return
	case <-ctx.Done():
	case <-timer.C:
		timedOut = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-mine.done:
	default:
		mine.left = true
		p.overdue = p.overdue || timedOut
	}
}

// Left reports whether a caller of Run returned, for whatever reason, before
// its pass did, and that pass still runs or waits.
func (p *Passes) Left() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return (p.cur != nil && p.cur.left) || (p.next != nil && p.next.left)
}

// Overdue reports whether a pass runs that callers do not wait for.
func (p *Passes) Overdue() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.overdue
}

func (p *Passes) loop(cur *pass, onLate func()) {
	for cur != nil {
		cur.fn()
		p.mu.Lock()
		late := p.overdue
		p.overdue = false
		close(cur.done)
		cur, p.next = p.next, nil
		p.cur = cur
		p.mu.Unlock()
		if late && onLate != nil {
			onLate()
		}
	}
}

// Wait runs fn on its own goroutine and waits for it, at most PassWait.
func Wait(clock quartz.Clock, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	timer := clock.NewTimer(PassWait, "forkhang", "wait")
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}
