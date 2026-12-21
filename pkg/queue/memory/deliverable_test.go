package memory

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEffectiveMaxUnacked(t *testing.T) {
	tests := []struct {
		maxUnacked int
		expected   int
	}{
		{maxUnacked: 0, expected: math.MaxInt64},
		{maxUnacked: math.MaxInt64, expected: math.MaxInt64},
		{maxUnacked: 1, expected: 1},
		{maxUnacked: 18, expected: 18},
		{maxUnacked: 19, expected: 18},
		{maxUnacked: 20, expected: 19},
		{maxUnacked: 30, expected: 28},
		{maxUnacked: 100, expected: 91},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("max_unacked_%d", tt.maxUnacked), func(t *testing.T) {
			assert.Equal(t, tt.expected, effectiveMaxUnacked(tt.maxUnacked))
		})
	}
}

// TestFairWeightedQueueEffectiveMaxUnackedMatchesDequeue checks the computed
// limit against what Dequeue actually allows: a single group with plenty of
// messages, dequeued without acks until Dequeue stops handing them out.
func TestFairWeightedQueueEffectiveMaxUnackedMatchesDequeue(t *testing.T) {
	for maxUnacked := 1; maxUnacked <= 120; maxUnacked++ {
		q := NewFairWeightedQueue(maxUnacked)
		for i := 0; i < maxUnacked+1; i++ {
			q.Enqueue("group", &Item{ID: uint64(i + 1), Priority: 1})
		}

		dequeued := 0
		for q.Dequeue(false, uint64(dequeued), time.Now()) != nil {
			dequeued++
		}

		assert.Equal(t, effectiveMaxUnacked(maxUnacked), dequeued, "max_unacked %d", maxUnacked)
	}
}

func TestFairWeightedQueueDeliverable(t *testing.T) {
	q := NewFairWeightedQueue(2)
	assert.Equal(t, uint64(0), q.Deliverable())
	assert.Equal(t, uint64(0), q.Groups())

	for i := 1; i <= 5; i++ {
		q.Enqueue("a", &Item{ID: uint64(i), Priority: 1})
	}

	// 5 queued, room for 2.
	assert.Equal(t, uint64(2), q.Deliverable())
	assert.Equal(t, uint64(1), q.Groups())

	// a is the only group, so both dequeues take from it and fill its limit.
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))
	assert.Equal(t, uint64(0), q.Deliverable())

	q.Enqueue("b", &Item{ID: 6, Priority: 1})
	assert.Equal(t, uint64(1), q.Deliverable())
	assert.Equal(t, uint64(2), q.Groups())

	// Acking one of a's messages frees one slot.
	require.NoError(t, q.UpdateWeights("a", 1))
	assert.Equal(t, uint64(2), q.Deliverable())

	// Raising the limit lets all of a's 3 queued messages through, plus b's.
	require.NoError(t, q.UpdateMaxUnacked(10))
	assert.Equal(t, uint64(4), q.Deliverable())

	// 0 means no limit.
	require.NoError(t, q.UpdateMaxUnacked(0))
	assert.Equal(t, uint64(4), q.Deliverable())

	// Deleting a queued message removes it from the count.
	require.NotNil(t, q.Delete("b", 6))
	assert.Equal(t, uint64(3), q.Deliverable())
	assert.Equal(t, uint64(1), q.Groups())
}

func TestFairRoundRobinQueueDeliverable(t *testing.T) {
	q := NewFairRoundRobinQueue(2)
	assert.Equal(t, uint64(0), q.Deliverable())
	assert.Equal(t, uint64(0), q.Groups())

	for i := 1; i <= 5; i++ {
		q.Enqueue("a", &Item{ID: uint64(i), Priority: 1})
	}
	q.Enqueue("b", &Item{ID: 6, Priority: 1})

	// a: 5 queued, room for 2; b: 1 queued.
	assert.Equal(t, uint64(3), q.Deliverable())
	assert.Equal(t, uint64(2), q.Groups())

	// a, b, a: a reaches its limit and b is empty but has one unacked message.
	for i := 0; i < 3; i++ {
		require.NotNil(t, q.Dequeue(false, 0, time.Now()))
	}
	assert.Equal(t, uint64(0), q.Deliverable())
	assert.Equal(t, uint64(2), q.Groups())

	// Acking b's message empties b.
	require.NoError(t, q.UpdateWeights("b", 6))
	assert.Equal(t, uint64(0), q.Deliverable())
	assert.Equal(t, uint64(1), q.Groups())

	// Acking one of a's messages frees one slot.
	require.NoError(t, q.UpdateWeights("a", 1))
	assert.Equal(t, uint64(1), q.Deliverable())

	// Raising the limit lets all of a's queued messages through.
	require.NoError(t, q.UpdateMaxUnacked(10))
	assert.Equal(t, uint64(3), q.Deliverable())

	// Deleting a queued message removes it from the count.
	require.NotNil(t, q.Delete("a", 5))
	assert.Equal(t, uint64(2), q.Deliverable())
}

// deliverableOracle recounts Deliverable and Groups from a queue's internal
// state, independently of the incrementally maintained counters.
type deliverableOracle func() (deliverable int, groups int)

func weightedOracle(q *FairWeightedQueue) deliverableOracle {
	return func() (int, int) {
		active := map[string]bool{}
		deliverable := 0
		for group, queue := range q.queues {
			deliverable += min(queue.Len(), max(0, q.effectiveMaxUnacked-q.unackedByGroup[group]))
			if queue.Len() > 0 {
				active[group] = true
			}
		}
		for group, unacked := range q.unackedByGroup {
			if unacked > 0 {
				active[group] = true
			}
		}
		return deliverable, len(active)
	}
}

// roundRobinOracle recounts from the tree what dequeueFromNode can reach: a node
// other than the root is entered only while its group is under the limit, and a
// node's own messages (a group that is a prefix of another) only once every
// child has drained completely.
func roundRobinOracle(q *FairRoundRobinQueue) deliverableOracle {
	return func() (int, int) {
		active := map[string]bool{}
		var count func(node *GroupNode) (deliverable int, total int)
		count = func(node *GroupNode) (int, int) {
			if node.queue.Len() > 0 {
				active[node.groupKey] = true
			}
			deliverable, total, drains := 0, node.queue.Len(), true
			for _, child := range node.children {
				d, n := count(child)
				deliverable += d
				total += n
				drains = drains && d == n
			}
			unacked := q.unackedByGroup[node.groupKey]
			if node != q.root && unacked >= q.maxUnacked {
				return 0, total
			}
			if drains {
				deliverable += min(node.queue.Len(), max(0, q.maxUnacked-unacked))
			}
			return deliverable, total
		}
		deliverable, _ := count(q.root)
		for group, unacked := range q.unackedByGroup {
			if unacked > 0 {
				active[group] = true
			}
		}
		return deliverable, len(active)
	}
}

// randomGroup returns a group path of depth 1 to 3 over a few names, so some
// groups are prefixes of others ("c1" and "c1.g0").
func randomGroup(rng *rand.Rand) string {
	group := fmt.Sprintf("c%d", rng.Intn(3))
	for depth := rng.Intn(3); depth > 0; depth-- {
		group += fmt.Sprintf(".g%d", rng.Intn(3))
	}
	return group
}

// runRandomOps applies random enqueues, dequeues (with and without ack), acks,
// deletes and unacked restores to q, checking after every step that Deliverable
// and Groups match oracle. With reshape it also changes the unacked limit every
// 500 steps. Acks only go to groups with unacked messages, as Queue.Ack does:
// the weighted queue does not guard against acking a group with none.
func runRandomOps(
	t *testing.T, q MemoryQueue, oracle deliverableOracle, rng *rand.Rand, steps int, reshape bool,
) {
	t.Helper()

	type live struct {
		id    uint64
		group string
	}
	var items []live
	var nextID uint64
	var unacked []string

	group := func() string {
		return randomGroup(rng)
	}

	for step := 0; step < steps; step++ {
		switch rng.Intn(7) {
		case 0, 1:
			g := group()
			nextID++
			q.Enqueue(g, &Item{ID: nextID, Group: g, Priority: int64(rng.Intn(100))})
			items = append(items, live{id: nextID, group: g})
		case 2, 3:
			ack := rng.Intn(3) == 0
			if item := q.Dequeue(ack, uint64(step), time.Now()); item != nil && !ack {
				unacked = append(unacked, item.Group)
			}
		case 4:
			if len(unacked) > 0 {
				idx := rng.Intn(len(unacked))
				require.NoError(t, q.UpdateWeights(unacked[idx], 0))
				unacked[idx] = unacked[len(unacked)-1]
				unacked = unacked[:len(unacked)-1]
			}
		case 5:
			if len(items) > 0 {
				idx := rng.Intn(len(items))
				q.Delete(items[idx].group, items[idx].id)
				items[idx] = items[len(items)-1]
				items = items[:len(items)-1]
			}
		case 6:
			if rng.Intn(10) == 0 {
				g := group()
				q.MarkUnacked(g)
				unacked = append(unacked, g)
			}
		}

		if reshape && step%500 == 499 {
			require.NoError(t, q.UpdateMaxUnacked(rng.Intn(6)))
		}

		deliverable, groups := oracle()
		require.Equal(t, uint64(deliverable), q.Deliverable(), "deliverable drifted at step %d", step)
		require.Equal(t, uint64(groups), q.Groups(), "groups drifted at step %d", step)
	}
}

// drain dequeues without acks until Dequeue returns nil and reports how many
// messages it handed out.
func drain(q MemoryQueue) uint64 {
	var dequeued uint64
	for q.Dequeue(false, dequeued, time.Now()) != nil {
		dequeued++
	}
	return dequeued
}

func TestFairQueuesDeliverableCounterInvariant(t *testing.T) {
	tests := []struct {
		name string
		new  func() (MemoryQueue, deliverableOracle)
	}{
		{
			name: "weighted",
			new: func() (MemoryQueue, deliverableOracle) {
				q := NewFairWeightedQueue(3)
				return q, weightedOracle(q)
			},
		},
		{
			name: "round_robin",
			new: func() (MemoryQueue, deliverableOracle) {
				q := NewFairRoundRobinQueue(3)
				return q, roundRobinOracle(q)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, oracle := tt.new()
			runRandomOps(t, q, oracle, rand.New(rand.NewSource(42)), 20000, true)
		})
	}
}

// TestFairQueuesDeliverableMatchesDrain checks that Deliverable is exactly the
// number of messages Dequeue hands out before any ack. Each run ends right after
// a limit change, so it also checks that UpdateMaxUnacked brings what Dequeue
// does up to date, not just the counter.
func TestFairQueuesDeliverableMatchesDrain(t *testing.T) {
	tests := []struct {
		name string
		new  func(maxUnacked int) (MemoryQueue, deliverableOracle)
	}{
		{
			name: "weighted",
			new: func(maxUnacked int) (MemoryQueue, deliverableOracle) {
				q := NewFairWeightedQueue(maxUnacked)
				return q, weightedOracle(q)
			},
		},
		{
			name: "round_robin",
			new: func(maxUnacked int) (MemoryQueue, deliverableOracle) {
				q := NewFairRoundRobinQueue(maxUnacked)
				return q, roundRobinOracle(q)
			},
		},
	}

	for _, tt := range tests {
		for _, maxUnacked := range []int{0, 1, 3, 25} {
			for seed := int64(0); seed < 20; seed++ {
				name := fmt.Sprintf("%s/max_unacked_%d/seed_%d", tt.name, maxUnacked, seed)
				t.Run(name, func(t *testing.T) {
					q, oracle := tt.new(maxUnacked)
					runRandomOps(t, q, oracle, rand.New(rand.NewSource(seed)), 500, true)

					deliverable := q.Deliverable()
					assert.Equal(t, deliverable, drain(q))
					assert.Equal(t, uint64(0), q.Deliverable())
				})
			}
		}
	}
}

// TestFairWeightedQueueUpdateMaxUnackedRecomputesWeights checks that changing the
// limit leaves every group with the weight a queue built with the new limit
// would give it, as a replica restored from a snapshot is, so Dequeue and
// PeekReady agree with Deliverable.
func TestFairWeightedQueueUpdateMaxUnackedRecomputesWeights(t *testing.T) {
	q := NewFairWeightedQueue(2)
	for i := uint64(1); i <= 5; i++ {
		q.Enqueue("g1", &Item{ID: i, Group: "g1", Priority: 1})
	}
	q.Enqueue("g2", &Item{ID: 6, Group: "g2", Priority: 1})
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))

	for _, maxUnacked := range []int{10, 1, 0, 25, 2} {
		require.NoError(t, q.UpdateMaxUnacked(maxUnacked))

		fresh := NewFairWeightedQueue(maxUnacked)
		for group, queue := range q.queues {
			for _, item := range queue.items {
				fresh.Enqueue(group, &Item{ID: item.ID, Group: group, Priority: item.Priority})
			}
			for i := 0; i < q.unackedByGroup[group]; i++ {
				fresh.MarkUnacked(group)
			}
		}
		assert.Equal(t, fresh.weights.Items(), q.weights.Items(), "max_unacked %d", maxUnacked)
		assert.Equal(t, fresh.Deliverable(), q.Deliverable(), "max_unacked %d", maxUnacked)

		ready, _ := q.PeekReady()
		assert.Equal(t, q.Deliverable() > 0, ready, "max_unacked %d", maxUnacked)
	}
}

// TestFairWeightedQueueDuplicateReleaseKeepsCount checks that releasing an
// unacked slot the group does not hold is a no-op: the count must not go
// negative, which with no limit would overflow the deliverable count to 0.
func TestFairWeightedQueueDuplicateReleaseKeepsCount(t *testing.T) {
	q := NewFairWeightedQueue(0)
	q.Enqueue("g", &Item{ID: 1, Group: "g", Priority: 1})
	q.Enqueue("g", &Item{ID: 2, Group: "g", Priority: 1})
	require.NotNil(t, q.Dequeue(false, 0, time.Now()))

	require.NoError(t, q.UpdateWeights("g", 1))
	require.NoError(t, q.UpdateWeights("g", 1))

	assert.Equal(t, 0, q.unackedByGroup["g"])
	assert.Equal(t, uint64(1), q.Deliverable())
	assert.Equal(t, uint64(1), drain(q))
}

// TestFairRoundRobinQueueGroupsAfterPrefixGroupPruned covers a group that is a
// prefix of another: its node outlives its own messages while the subgroup has
// some, and is pruned along with the subgroup's leaf. Groups must not keep
// counting it.
// TestFairRoundRobinQueueDeliverablePrefixGroups covers groups that are prefixes
// of others: a prefix group's own messages are reached once its subgroups drain,
// and its unacked limit gates its subgroups too.
func TestFairRoundRobinQueueDeliverablePrefixGroups(t *testing.T) {
	t.Run("reached_after_subgroup_drains", func(t *testing.T) {
		q := NewFairRoundRobinQueue(2)
		q.Enqueue("a", &Item{ID: 1, Priority: 1})
		q.Enqueue("a.b", &Item{ID: 2, Priority: 1})
		assert.Equal(t, uint64(2), q.Deliverable())
		assert.Equal(t, uint64(2), drain(q))
	})

	t.Run("stranded_behind_blocked_subgroup", func(t *testing.T) {
		q := NewFairRoundRobinQueue(1)
		q.Enqueue("a", &Item{ID: 1, Priority: 1})
		q.Enqueue("a.b", &Item{ID: 2, Priority: 1})
		q.Enqueue("a.b", &Item{ID: 3, Priority: 1})
		// a.b hands out one message and is then at its limit, so it never
		// drains and a's message stays out of reach.
		assert.Equal(t, uint64(1), q.Deliverable())
		assert.Equal(t, uint64(1), drain(q))
	})

	t.Run("gated_by_prefix_limit", func(t *testing.T) {
		q := NewFairRoundRobinQueue(1)
		q.Enqueue("a", &Item{ID: 1, Priority: 1})
		require.NotNil(t, q.Dequeue(false, 0, time.Now()))
		q.Enqueue("a.b", &Item{ID: 2, Priority: 1})
		assert.Equal(t, uint64(0), q.Deliverable())
		ready, _ := q.PeekReady()
		assert.False(t, ready)
		assert.Nil(t, q.Dequeue(false, 0, time.Now()))

		// Acking a's message opens the gate for a.b.
		require.NoError(t, q.UpdateWeights("a", 1))
		assert.Equal(t, uint64(1), q.Deliverable())
		assert.Equal(t, uint64(1), drain(q))
	})
}

func TestFairRoundRobinQueueGroupsAfterPrefixGroupPruned(t *testing.T) {
	q := NewFairRoundRobinQueue(0)
	q.Enqueue("a", &Item{ID: 1, Priority: 1})
	q.Enqueue("a.b", &Item{ID: 2, Priority: 1})
	assert.Equal(t, uint64(2), q.Groups())

	require.NotNil(t, q.Delete("a", 1))
	assert.Equal(t, uint64(1), q.Groups())

	item := q.Dequeue(true, 0, time.Now())
	require.NotNil(t, item)
	assert.Equal(t, "a.b", item.Group)
	assert.Equal(t, uint64(0), q.Len())
	assert.Equal(t, uint64(0), q.Groups())
}

func TestDelayedQueueDeliverable(t *testing.T) {
	q := NewDelayedQueue(true)
	now := time.Now().Unix()

	q.Enqueue("", &Item{ID: 1, Priority: now - 10})
	q.Enqueue("", &Item{ID: 2, Priority: now + 3600})
	q.Enqueue("", &Item{ID: 3, Priority: now - 5})
	q.Enqueue("", &Item{ID: 4, Priority: now + 7200})
	assert.Equal(t, uint64(2), q.Deliverable())

	// Mutations after the count was taken keep it current.
	q.Enqueue("", &Item{ID: 5, Priority: now - 1})
	q.Enqueue("", &Item{ID: 6, Priority: now + 60})
	assert.Equal(t, uint64(3), q.Deliverable())

	q.UpdatePriority("", 2, now-20)
	assert.Equal(t, uint64(4), q.Deliverable())
	q.UpdatePriority("", 1, now+60)
	assert.Equal(t, uint64(3), q.Deliverable())

	require.NotNil(t, q.Delete("", 3))
	assert.Equal(t, uint64(2), q.Deliverable())
	require.Nil(t, q.Delete("", 3))
	assert.Equal(t, uint64(2), q.Deliverable())

	require.NotNil(t, q.Dequeue(true, 0, time.Now()))
	assert.Equal(t, uint64(1), q.Deliverable())

	// 6 enqueued, 1 deleted, 1 dequeued; 3 of the rest are not due yet.
	assert.Equal(t, uint64(4), q.Len())
	assert.Equal(t, q.Deliverable(), drain(q))
	assert.Equal(t, uint64(0), q.Deliverable())
}

// TestDelayedQueueDeliverableMatchesHeap checks the due count and the per-second
// buckets against a full scan after random mutations and Deliverable calls,
// with the clock moving forward, standing still and stepping back.
func TestDelayedQueueDeliverableMatchesHeap(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	q := NewDelayedQueue(true)
	var ids []uint64
	base := time.Now().Unix()

	for step := 0; step < 20000; step++ {
		switch rng.Intn(5) {
		case 0, 1:
			id := uint64(step + 1)
			q.Enqueue("", &Item{ID: id, Priority: base + int64(rng.Intn(120)) - 60})
			ids = append(ids, id)
		case 2:
			if len(ids) > 0 {
				q.UpdatePriority("", ids[rng.Intn(len(ids))], base+int64(rng.Intn(120))-60)
			}
		case 3:
			if len(ids) > 0 {
				idx := rng.Intn(len(ids))
				q.Delete("", ids[idx])
				ids[idx] = ids[len(ids)-1]
				ids = ids[:len(ids)-1]
			}
		case 4:
			// Mostly forward, sometimes back past the frontier.
			now := base + int64(rng.Intn(120)) - 60
			q.mu.Lock()
			got := q.deliverableAt(now)
			q.mu.Unlock()

			expected := 0
			for _, item := range q.queue.items {
				if item.Priority <= now {
					expected++
				}
			}
			require.Equal(t, expected, got, "step %d now %d", step, now)
		}

		requireDueBucketsConsistent(t, q, step)
	}
}

// requireDueBucketsConsistent checks a delayed queue's counting state against
// its messages: due holds those up to the frontier, and future and seconds hold
// the same non-empty bucket for each later second, with no empty ones left.
func requireDueBucketsConsistent(t *testing.T, q *DelayedQueue, step int) {
	t.Helper()

	q.mu.Lock()
	defer q.mu.Unlock()

	due := 0
	future := map[int64]int{}
	for _, item := range q.queue.items {
		if item.Priority <= q.frontier {
			due++
		} else {
			future[item.Priority]++
		}
	}
	require.Equal(t, due, q.due, "due at step %d", step)

	require.Len(t, q.future, len(future), "buckets at step %d", step)
	require.Len(t, q.seconds, len(future), "heap at step %d", step)
	for i, bucket := range q.seconds {
		require.Equal(t, i, bucket.index, "bucket %d index at step %d", bucket.second, step)
		require.Same(t, q.future[bucket.second], bucket, "bucket %d at step %d", bucket.second, step)
		require.Equal(t, future[bucket.second], bucket.count, "bucket %d at step %d", bucket.second, step)
	}
}

// TestDelayedQueueCancelledMessagesLeaveNoBuckets checks that scheduling and
// then deleting or rescheduling messages at many distinct future seconds leaves
// no buckets behind: their memory follows the live messages, not the history.
func TestDelayedQueueCancelledMessagesLeaveNoBuckets(t *testing.T) {
	q := NewDelayedQueue(true)
	now := time.Now().Unix()

	for i := 0; i < 1000; i++ {
		id := uint64(i + 1)
		q.Enqueue("", &Item{ID: id, Priority: now + 3600 + int64(i)})
		if i%2 == 0 {
			require.NotNil(t, q.Delete("", id))
		} else {
			// Due now: the message stays, its future bucket must go.
			q.UpdatePriority("", id, now-1)
		}
	}

	assert.Empty(t, q.future)
	assert.Empty(t, q.seconds)
	assert.Equal(t, uint64(500), q.Deliverable())
}

// TestDelayedQueueDeliverableClockSteps checks Deliverable when the clock moves
// forward past scheduled messages and when it steps back.
func TestDelayedQueueDeliverableClockSteps(t *testing.T) {
	q := NewDelayedQueue(true)
	now := time.Now().Unix()
	q.Enqueue("", &Item{ID: 1, Priority: now - 5})
	q.Enqueue("", &Item{ID: 2, Priority: now + 100})
	q.Enqueue("", &Item{ID: 3, Priority: now + 100})
	q.Enqueue("", &Item{ID: 4, Priority: now + 200})

	at := func(now int64) int {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.deliverableAt(now)
	}

	assert.Equal(t, 1, at(now))
	assert.Equal(t, 1, at(now+99))
	assert.Equal(t, 3, at(now+100))
	assert.Equal(t, 4, at(now+300))
	assert.Empty(t, q.future)
	assert.Empty(t, q.seconds)

	// The clock steps back: messages after the new time are no longer due.
	assert.Equal(t, 3, at(now+150))
	assert.Equal(t, 1, at(now))
	requireDueBucketsConsistent(t, q, 0)

	assert.Equal(t, 4, at(now+200))
}

// TestDelayedQueueBucketsDrainWithoutDeliverable checks that buckets do not pile
// up on a queue whose Deliverable is never called (Prometheus off and no stats
// requests): mutations advance the frontier too.
func TestDelayedQueueBucketsDrainWithoutDeliverable(t *testing.T) {
	q := NewDelayedQueue(true)
	now := time.Now().Unix()
	for i := 0; i < 100; i++ {
		q.Enqueue("", &Item{ID: uint64(i + 1), Priority: now - int64(i) - 1})
	}
	assert.Empty(t, q.future)
	assert.Equal(t, 100, q.due)
}

// TestDelayedQueueAckQueueDoesNotCount checks that a max-first queue, used for
// unacked messages, keeps no counting state and reports every message.
func TestDelayedQueueAckQueueDoesNotCount(t *testing.T) {
	q := NewDelayedQueue(false)
	now := time.Now().Unix()
	q.Enqueue("", &Item{ID: 1, Priority: now + 3600})
	q.Enqueue("", &Item{ID: 2, Priority: now - 3600})

	assert.Equal(t, uint64(2), q.Deliverable())
	assert.Empty(t, q.future)
	assert.Empty(t, q.seconds)
}

// BenchmarkDelayedQueueDeliverable measures an enqueue, a dequeue and a
// Deliverable call (what updatePrometheusQueueSizes does after every operation)
// on a delayed queue holding a large backlog of due messages, plus some
// scheduled for later.
func BenchmarkDelayedQueueDeliverable(b *testing.B) {
	const backlog = 1_000_000

	q := NewDelayedQueue(true)
	now := time.Now().Unix()
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < backlog; i++ {
		q.Enqueue("", &Item{ID: uint64(i + 1), Priority: now - int64(rng.Intn(3600)) + int64(rng.Intn(600))})
	}
	q.Deliverable()

	// The slowest Deliverable call shows a stall that the average hides.
	var slowest time.Duration

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := uint64(backlog + i + 1)
		q.Enqueue("", &Item{ID: id, Priority: time.Now().Unix() - 1})
		q.Dequeue(true, 0, time.Now())

		start := time.Now()
		q.Deliverable()
		slowest = max(slowest, time.Since(start))
	}
	b.ReportMetric(float64(slowest.Microseconds()), "max-deliverable-µs")
}

// TestDelayedQueueEnqueueDuplicateIDDeliverable checks that re-enqueueing a
// waiting message moves it to the bucket of its new time.
func TestDelayedQueueEnqueueDuplicateIDDeliverable(t *testing.T) {
	q := NewDelayedQueue(true)
	now := time.Now().Unix()

	q.Enqueue("", &Item{ID: 1, Priority: now + 3600})
	assert.Equal(t, uint64(0), q.Deliverable())

	q.Enqueue("", &Item{ID: 1, Priority: now - 1})
	assert.Equal(t, uint64(1), q.Deliverable())
	assert.Empty(t, q.future)

	q.Enqueue("", &Item{ID: 1, Priority: now + 60})
	assert.Equal(t, uint64(0), q.Deliverable())

	assert.Equal(t, uint64(1), q.Len())
	require.NotNil(t, q.Delete("", 1))
	assert.Empty(t, q.future)
	assert.Empty(t, q.seconds)
}
