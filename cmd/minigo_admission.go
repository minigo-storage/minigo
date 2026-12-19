// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"context"
	"net/http"
	"time"
)

// Small bursts can wait briefly. Bound both waiting requests and active
// handlers, keeping some capacity for mutations even during a GET storm.
const admissionWait = 50 * time.Millisecond

type requestPool struct {
	shared, reserved       chan struct{}
	waiting, waitingWrites chan struct{}
}

func newRequestPool(limit int) *requestPool {
	p := &requestPool{}
	reserve := 0
	if limit >= 4 {
		reserve = min(32, max(1, limit/16))
		p.reserved = make(chan struct{}, reserve)
		p.waitingWrites = make(chan struct{}, reserve)
	}
	p.shared = make(chan struct{}, limit-reserve)
	p.waiting = make(chan struct{}, min(64, cap(p.shared)))
	return p
}

func (p *requestPool) capacity() int {
	if p == nil {
		return 0
	}
	return cap(p.shared) + cap(p.reserved)
}

func (p *requestPool) writeSlots(method string) chan struct{} {
	switch method {
	case http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch:
		return p.reserved
	}
	return nil
}

// acquire returns the exact slot to release, even across config reloads.
// The uncontended path needs no timer or waiter.
func (p *requestPool) acquire(ctx context.Context, writes chan struct{}, wait time.Duration) chan struct{} {
	if ctx.Err() != nil {
		return nil
	}
	if writes != nil {
		select {
		case writes <- struct{}{}:
			return writes
		default:
		}
	}
	select {
	case p.shared <- struct{}{}:
		return p.shared
	default:
	}
	queue := p.waiting
	if writes != nil {
		queue = p.waitingWrites
	}
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	default:
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case writes <- struct{}{}:
		return writes
	case p.shared <- struct{}{}:
		return p.shared
	case <-ctx.Done():
		return nil
	case <-timer.C:
		return nil
	}
}
