package healthcheck

import (
	"fmt"
	"hash/fnv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEvaluationLocksDoNotShareFormerHashSlots(t *testing.T) {
	// Find two distinct identities that would share a lock in the old 64-slot scheme.
	slots := map[uint32]string{}
	var first, second string
	for i := 0; i <= 64; i++ {
		key := fmt.Sprintf("workload-%d/revision-1/step-1", i)
		h := fnv.New32a()
		_, _ = h.Write([]byte(key))
		slot := h.Sum32() % 64
		if previous, ok := slots[slot]; ok {
			first, second = previous, key
			break
		}
		slots[slot] = key
	}
	require.NotEmpty(t, second)
	g, _, _, _ := engineFixture(t, testCheck())
	releaseFirst := g.lockEvaluation(first)
	defer releaseFirst()
	done := make(chan struct{})
	go func() { releaseSecond := g.lockEvaluation(second); releaseSecond(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("an unrelated rollout waited for the first rollout's lock")
	}
}

func TestEvaluationLockRetainedForWaitersAndReleasedAfterUse(t *testing.T) {
	g, _, _, req := engineFixture(t, testCheck())
	key := requestStateKey(req)
	releaseFirst := g.lockEvaluation(key)
	acquired := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		releaseSecond := g.lockEvaluation(key)
		close(acquired)
		<-finish
		releaseSecond()
		close(done)
	}()
	// Register the waiter before releasing the first holder.
	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.evaluationLocks[key].users == 2
	}, time.Second, time.Millisecond)
	select {
	case <-acquired:
		t.Error("same-identity evaluations overlapped")
	default:
	}
	releaseFirst()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire the released lock")
	}
	g.mu.Lock()
	users := g.evaluationLocks[key].users
	g.mu.Unlock()
	require.Equal(t, 1, users)
	close(finish)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waiter did not finish")
	}
	g.mu.Lock()
	remaining := len(g.evaluationLocks)
	g.mu.Unlock()
	require.Zero(t, remaining, "completed evaluations must not retain locks indefinitely")
}
