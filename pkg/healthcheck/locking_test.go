package healthcheck

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIndependentEvaluationsDoNotWaitForSlowQueries(t *testing.T) {
	check := testCheck()
	check.Timeout = 5 * time.Second
	g, _, _, first := engineFixture(t, check)
	second := first
	second.WorkloadUID, second.TargetName = "workload-2", "other"
	slow := &blockingEvaluation{started: make(chan struct{}), release: make(chan struct{})}
	var calls atomic.Int32
	g.evaluator.factory = func(string) (Querier, error) {
		if calls.Add(1) == 1 {
			return slow, nil
		}
		return &fakeQuerier{sequence: sequence(1, 1, 1)}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstDone, secondDone := make(chan Decision, 1), make(chan Decision, 1)
	go func() { firstDone <- g.Evaluate(ctx, first) }()
	select {
	case <-slow.started:
	case <-time.After(time.Second):
		t.Fatal("first query did not start")
	}
	go func() { secondDone <- g.Evaluate(ctx, second) }()
	select {
	case decision := <-secondDone:
		require.False(t, decision.ShouldPause)
	case <-time.After(time.Second):
		t.Fatal("an unrelated evaluation waited for the slow query")
	}
	close(slow.release)
	require.False(t, (<-firstDone).ShouldPause)
	g.Forget(first)
	g.Forget(second)
	require.Empty(t, g.states)
}

func TestEvaluationLockRetainedForWaitersAndReleasedAfterUse(t *testing.T) {
	g, _, _, req := engineFixture(t, testCheck())
	key := requestStateKey(req)
	first, releaseFirst := g.acquireState(key)
	first.policy = "obsolete-policy"
	acquired := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		second, releaseSecond := g.acquireState(key)
		if first != second {
			t.Error("queued callers must retain the same record")
		}
		if second.policy != "" {
			t.Error("queued callers must see the reset")
		}
		close(acquired)
		<-finish
		releaseSecond()
		close(done)
	}()
	// Register the waiter before releasing the first holder.
	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.states[key].users == 2
	}, time.Second, time.Millisecond)
	select {
	case <-acquired:
		t.Error("same-identity evaluations overlapped")
	default:
	}
	first.reset() // The same reset used by Forget, while a caller is queued.
	releaseFirst()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire the released lock")
	}
	g.mu.Lock()
	users := g.states[key].users
	g.mu.Unlock()
	require.Equal(t, 1, users)
	close(finish)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waiter did not finish")
	}
	g.mu.Lock()
	remaining := len(g.states)
	g.mu.Unlock()
	require.Zero(t, remaining, "empty records must disappear after the last caller leaves")
}
