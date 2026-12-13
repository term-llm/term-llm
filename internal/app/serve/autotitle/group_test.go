package autotitle

import (
	"context"
	"testing"
)

func TestAutoTitleSlotCancellation(t *testing.T) {
	for _, response := range []string{"", "resp_1"} {
		var g Group
		parent, cancel := context.WithCancel(context.Background())
		ctx, done := g.begin(parent, "chat", response)
		for range concurrency {
			g.slots <- struct{}{}
		}
		cancel()
		if release := g.Acquire(ctx, "chat", 10, response); release != nil {
			t.Fatal("cancelled caller acquired slot")
		}
		done()
		for range concurrency {
			<-g.slots
		}
		ctx, done = g.begin(context.Background(), "chat", response)
		if done == nil {
			t.Fatal("cancelled waiter consumed the response")
		}
		release := g.Acquire(ctx, "chat", 10, response)
		if release == nil {
			t.Fatal("cancelled waiter consumed an attempt")
		}
		release()
		done()
		g.Stop()
	}
}

func TestAutoTitleEligibilityBeforeDeduplication(t *testing.T) {
	var g Group
	ctx := context.Background()
	// The first tab is still reading the transcript under a stricter policy.
	first, finish := g.begin(ctx, "chat", "resp_1")
	defer finish()
	second, done := g.begin(ctx, "chat", "resp_1")
	if done == nil {
		t.Fatal("second tab was excluded before either checked eligibility")
	}
	defer done()
	release := g.Acquire(second, "chat", 10, "resp_1")
	if release == nil {
		t.Fatal("eligible caller lost the refresh")
	}
	defer release()
	if duplicate := g.Acquire(first, "chat", 10, "resp_1"); duplicate != nil {
		t.Fatal("same response admitted twice")
	}
}
