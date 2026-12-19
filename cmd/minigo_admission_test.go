// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestMinigoRequestAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newRequestPool(4)
		ctx := t.Context()
		for i := 0; i < 3; i++ {
			if p.acquire(ctx, p.writeSlots(http.MethodGet), admissionWait) != p.shared {
				t.Fatal("missing shared slot")
			}
		}
		ch := make(chan chan struct{}, 1)
		go func() { ch <- p.acquire(ctx, nil, admissionWait) }()
		synctest.Wait()
		if len(p.waiting) != 1 {
			t.Fatal("read did not queue")
		}
		write := p.acquire(ctx, p.writeSlots(http.MethodPost), admissionWait)
		if write == nil || write != p.reserved {
			t.Fatal("multipart completion starved by reads")
		}
		if got := p.acquire(ctx, p.writeSlots(http.MethodPut), admissionWait); got != nil {
			t.Fatal("exceeded hard cap")
		}
		if got := <-ch; got != nil {
			t.Fatal("queue timeout ignored")
		}
		<-write
		cancelCtx, cancel := context.WithCancel(ctx)
		go func() { ch <- p.acquire(cancelCtx, nil, admissionWait) }()
		synctest.Wait()
		cancel()
		if got := <-ch; got != nil || len(p.waiting) != 0 {
			t.Fatal("cancelled waiter leaked")
		}
		go func() { ch <- p.acquire(ctx, nil, admissionWait) }()
		synctest.Wait()
		<-p.shared
		if got := <-ch; got != p.shared {
			t.Fatal("failed to admit queued read")
		}
	})
}

func TestMinigoRequestQueueBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newRequestPool(1)
		ctx := t.Context()
		slot := p.acquire(ctx, nil, admissionWait)
		if slot == nil {
			t.Fatal("single slot unavailable")
		}
		ch := make(chan chan struct{}, 1)
		go func() { ch <- p.acquire(ctx, nil, admissionWait) }()
		synctest.Wait()
		start := time.Now()
		if p.acquire(ctx, nil, admissionWait) != nil || time.Since(start) > 0 {
			t.Fatal("queue overflow should fail immediately")
		}
		<-slot
		if <-ch == nil {
			t.Fatal("first waiter timed out")
		}
	})
}
