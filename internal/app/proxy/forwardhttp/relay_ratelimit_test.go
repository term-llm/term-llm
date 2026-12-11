package forwardhttp

import (
	"testing"
	"time"
)

func TestRelayRateLimitWindow(t *testing.T) {
	var limiter RelayRateLimits
	start := time.Unix(1, 0)
	if limiter.RetryAfter("caller", "route", 1, start) != 0 || limiter.RetryAfter("caller", "other", 1, start) != 0 {
		t.Fatal("new buckets did not admit")
	}
	if got := limiter.RetryAfter("caller", "route", 1, start.Add(time.Second)); got != 59*time.Second {
		t.Fatalf("retry delay = %s", got)
	}
	if limiter.RetryAfter("caller", "route", 1, start.Add(time.Minute)) != 0 {
		t.Fatal("window did not reset")
	}
}
