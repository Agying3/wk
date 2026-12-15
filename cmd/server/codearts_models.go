package main

import (
	"context"
	"time"
)

type codeArtsModelRefresher interface {
	RefreshDueModels(context.Context) error
}

// Only the active background owner starts this loop. Runtime admission is
// checked separately for each account so a paused owner starts no new refresh.
// Failed refreshes remain visible in account metadata and have bounded backoff.
func runCodeArtsModelRefresh(ctx context.Context, rt codeArtsModelRefresher, ticks <-chan time.Time) {
	for {
		if ctx.Err() != nil {
			return
		}
		_ = rt.RefreshDueModels(ctx)
		if ctx.Err() != nil {
			return
		}
		if collector, ok := rt.(interface{ RefreshDueEntitlements(context.Context) error }); ok {
			_ = collector.RefreshDueEntitlements(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
		}
	}
}
