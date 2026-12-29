package limiter

import (
	"testing"
	"time"
)

func TestRateStateNextAllowed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 12, 0, 0, 0, time.UTC)

	t.Run("respects blocked until", func(t *testing.T) {
		t.Parallel()

		state := rateState{blockedUntil: now.Add(2 * time.Second)}
		if got, want := state.nextAllowed(now, "", 1, false), now.Add(2*time.Second); !got.Equal(want) {
			t.Fatalf("nextAllowed() = %v, want %v", got, want)
		}
	})

	t.Run("paces when last grant exists", func(t *testing.T) {
		t.Parallel()

		state := rateState{
			windows: []limitWindow{
				{limit: 4, used: 1, window: 4 * time.Second, resetAt: now.Add(4 * time.Second)},
			},
			defaultPacing: pacingState{
				lastGranted: now,
				windows: map[time.Duration]*pacingWindow{
					4 * time.Second: {used: 1, resetAt: now.Add(4 * time.Second)},
				},
			},
		}
		if got, want := state.nextAllowed(now, "", 1, false), now.Add(time.Second); !got.Equal(want) {
			t.Fatalf("nextAllowed() = %v, want %v", got, want)
		}
		if got, want := state.nextAllowed(now, "", 1, true), now; !got.Equal(want) {
			t.Fatalf("nextAllowed() with bypass = %v, want %v", got, want)
		}
	})

	t.Run("paces all budgets against imported usage", func(t *testing.T) {
		t.Parallel()

		state := rateState{}
		state.apply([]parsedWindow{{limit: 10, count: 8, window: 12 * time.Second}}, nil, false, now, 0)

		// Two grants remain, so leave three gaps between the observation and reset.
		want := now.Add(4 * time.Second)
		if got := state.nextAllowed(now, "", 1, false); !got.Equal(want) {
			t.Fatalf("default nextAllowed() = %v, want %v", got, want)
		}
		if got := state.nextAllowed(now, "worker", 0.5, false); !got.Equal(want) {
			t.Fatalf("worker nextAllowed() = %v, want %v", got, want)
		}
		if got := state.nextAllowed(now, "worker", 0.5, true); !got.Equal(now) {
			t.Fatalf("nextAllowed() with bypass = %v, want %v", got, now)
		}
	})

	t.Run("budget share uses full limit, not shared used", func(t *testing.T) {
		t.Parallel()

		state := rateState{
			windows: []limitWindow{
				{limit: 100, used: 10, window: 120 * time.Second, resetAt: now.Add(120 * time.Second)},
			},
			pacing: map[string]*pacingState{
				"worker": {
					lastGranted: now,
					windows: map[time.Duration]*pacingWindow{
						120 * time.Second: {used: 0, resetAt: now.Add(120 * time.Second)},
					},
				},
			},
		}

		want := now.Add(120 * time.Second / 81)
		if got := state.nextAllowed(now, "worker", 0.8, false); !got.Equal(want) {
			t.Fatalf("nextAllowed() = %v, want %v", got, want)
		}
	})
}

func TestRateStateConsumeAndApply(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 12, 0, 0, 0, time.UTC)

	t.Run("consume increments all windows until exhausted", func(t *testing.T) {
		t.Parallel()

		state := rateState{
			windows: []limitWindow{
				{limit: 2, window: time.Second, resetAt: now.Add(time.Second)},
				{limit: 2, window: 2 * time.Second, resetAt: now.Add(2 * time.Second)},
			},
		}
		if !state.consume(now, "") {
			t.Fatal("first consume() = false, want true")
		}
		if !state.consume(now, "") {
			t.Fatal("second consume() = false, want true")
		}
		if state.consume(now, "") {
			t.Fatal("third consume() = true, want false")
		}
		if got, want := state.windows[0].used, 2; got != want {
			t.Fatalf("used = %d, want %d", got, want)
		}
		if len(state.pacing) != 0 {
			t.Fatalf("budget pacing map len = %d, want 0 for default traffic", len(state.pacing))
		}
	})

	t.Run("apply sets windows and blocked until", func(t *testing.T) {
		t.Parallel()

		state := rateState{}
		retryAfter := now.Add(5 * time.Second)
		state.apply(
			[]parsedWindow{{limit: 10, count: 3, window: 2 * time.Second}},
			&retryAfter,
			true,
			now,
			150*time.Millisecond,
		)

		if got, want := len(state.windows), 1; got != want {
			t.Fatalf("len(windows) = %d, want %d", got, want)
		}
		if got, want := state.windows[0].window, 2150*time.Millisecond; got != want {
			t.Fatalf("window = %v, want %v", got, want)
		}
		if got, want := state.windows[0].used, 3; got != want {
			t.Fatalf("used = %d, want %d", got, want)
		}
		if !state.blockedUntil.Equal(retryAfter) {
			t.Fatalf("blockedUntil = %v, want %v", state.blockedUntil, retryAfter)
		}
		if state.defaultPacing.lastGranted.IsZero() {
			t.Fatal("default lastGranted = zero, want anchored timestamp")
		}
	})

	t.Run("consume updates only request budget pacing", func(t *testing.T) {
		t.Parallel()

		state := rateState{
			windows: []limitWindow{
				{limit: 10, window: time.Second, resetAt: now.Add(time.Second)},
			},
		}

		if !state.consume(now, "worker") {
			t.Fatal("consume() = false, want true")
		}
		if got, want := state.pacing["worker"].windows[time.Second].used, 1; got != want {
			t.Fatalf("worker pacing used = %d, want %d", got, want)
		}
		if !state.defaultPacing.lastGranted.IsZero() {
			t.Fatal("default lastGranted is set, want only worker pacing updated")
		}
		if got, want := state.nextAllowed(now, "", 1, false), now.Add(100*time.Millisecond); !got.Equal(want) {
			t.Fatalf("default nextAllowed() after worker grant = %v, want %v", got, want)
		}
	})

	t.Run("active local window ignores count from differently aligned upstream window", func(t *testing.T) {
		t.Parallel()

		additionalWindow := 150 * time.Millisecond
		state := rateState{}
		state.apply(
			[]parsedWindow{{limit: 1500, count: 1, window: 10 * time.Second}},
			nil,
			false,
			now,
			additionalWindow,
		)

		resetAt := now.Add(10*time.Second + additionalWindow)
		nowAfterReset := resetAt.Add(time.Millisecond)
		if !state.consume(nowAfterReset, "") {
			t.Fatal("consume() after local reset = false, want true")
		}

		state.apply(
			[]parsedWindow{{limit: 1500, count: 23, window: 10 * time.Second}},
			nil,
			false,
			nowAfterReset,
			additionalWindow,
		)

		if got, want := state.windows[0].used, 1; got != want {
			t.Fatalf("used after apply = %d, want locally consumed %d", got, want)
		}
	})

	t.Run("observation rolls expired window without importing upstream count", func(t *testing.T) {
		t.Parallel()

		additionalWindow := 150 * time.Millisecond
		state := rateState{}
		state.apply(
			[]parsedWindow{{limit: 1500, count: 1, window: 10 * time.Second}},
			nil,
			false,
			now,
			additionalWindow,
		)

		nowAfterReset := now.Add(10*time.Second + additionalWindow + time.Millisecond)
		state.apply(
			[]parsedWindow{{limit: 1500, count: 23, window: 10 * time.Second}},
			nil,
			false,
			nowAfterReset,
			additionalWindow,
		)

		if got := state.windows[0].used; got != 0 {
			t.Fatalf("used after rollover = %d, want 0", got)
		}
		if !state.windows[0].locallyReset {
			t.Fatal("locallyReset after rollover = false, want true")
		}
	})
}
