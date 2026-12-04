package limiter_test

import (
	"context"
	"testing"
	"time"

	"launchpad/internal/limiter"
	"launchpad/internal/testenv"
)

var ctx = context.Background()

func take(t *testing.T, env *testenv.Env, name string, per int64, n int) int {
	t.Helper()
	got := 0
	for range n {
		ok, err := limiter.Take(ctx, env.Services, name, per)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			got++
		}
	}
	return got
}

func TestEachBudgetIsItsOwnItemWithItsOwnLimit(t *testing.T) {
	env := testenv.New(t)
	if got := take(t, env, "approval-sms", 3, 10); got != 3 {
		t.Fatalf("%d uses of the first budget", got)
	}
	if got := take(t, env, "email", 60, 100); got != 60 {
		t.Fatalf("%d uses of the second, which the first did not touch", got)
	}
	for _, key := range []string{"LIMIT#approval-sms", "LIMIT#email"} {
		if item, _ := env.Table.Get(ctx, key, "LIMIT"); item == nil {
			t.Errorf("no item %s", key)
		}
	}
}

func TestABudgetRenewsInTheWindowAfterTheFirstUseOfThePreviousOne(t *testing.T) {
	env := testenv.New(t)
	take(t, env, "email", 2, 1)
	env.Advance(59*time.Minute + 59*time.Second)
	if got := take(t, env, "email", 2, 5); got != 1 {
		t.Fatalf("%d uses at the end of the window, want the 1 that was left", got)
	}
	env.Advance(time.Second)
	if got := take(t, env, "email", 2, 5); got != 2 {
		t.Fatalf("%d uses in the next window, want 2", got)
	}
}

func TestParallelUsesCannotExceedTheLimit(t *testing.T) {
	env := testenv.New(t)
	const workers, per = 40, 7
	results := make(chan bool, workers)
	for range workers {
		go func() {
			ok, err := limiter.Take(ctx, env.Services, "email", per)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	taken := 0
	for range workers {
		if <-results {
			taken++
		}
	}
	if taken != per {
		t.Fatalf("%d uses at the same moment, want %d", taken, per)
	}
}
