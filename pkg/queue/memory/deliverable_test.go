package memory

import (
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Deliverable must equal the number of messages that can be dequeued before any
// is acked.
func TestDeliverableMatchesDequeue(t *testing.T) {
	groups := []string{"a", "a.b", "a.b.c", "d", "d.e", "f"}
	queues := map[string]func(limit int) MemoryQueue{
		"weighted":    func(l int) MemoryQueue { return NewFairWeightedQueue(l) },
		"round robin": func(l int) MemoryQueue { return NewFairRoundRobinQueue(l) },
		"delayed":     func(int) MemoryQueue { return NewDelayedQueue(true) },
	}
	for name, newQueue := range queues {
		t.Run(name, func(t *testing.T) {
			for seed := int64(0); seed < 500; seed++ {
				r := rand.New(rand.NewSource(seed))
				limit := []int{0, 1, 3, 20, 100}[r.Intn(5)]
				q := newQueue(limit)
				now := time.Now()
				groupOf := map[uint64]string{}
				for id := uint64(1); id <= uint64(r.Intn(400)); id++ {
					priority := int64(r.Intn(10))
					if name == "delayed" && r.Intn(2) == 0 {
						priority = now.Unix() + 3600
					}
					groupOf[id] = groups[r.Intn(len(groups))]
					q.Enqueue(groupOf[id], &Item{ID: id, Priority: priority})
				}
				var unacked []string
				for i := r.Intn(150); i > 0; i-- {
					if item := q.Dequeue(false, r.Uint64(), now); item != nil {
						unacked = append(unacked, groupOf[item.ID])
					}
				}
				for _, group := range unacked[:r.Intn(len(unacked)+1)] {
					require.NoError(t, q.UpdateWeights(group, 0))
				}
				if r.Intn(4) == 0 {
					for id := uint64(1); id <= 400; id += uint64(1 + r.Intn(20)) {
						q.Delete(groupOf[id], id)
					}
				}
				want := q.Deliverable()
				if limit == 0 && name != "delayed" {
					require.Equal(t, q.Len(), want)
				}
				var got uint64
				for q.Dequeue(false, r.Uint64(), now) != nil {
					got++
				}
				require.Equal(t, want, got, "seed %d limit %d", seed, limit)
				require.Zero(t, q.Deliverable())
				left := q.Len()
				require.NoError(t, q.UpdateMaxUnacked(0))
				if name != "delayed" {
					require.Equal(t, left, q.Deliverable())
				}
			}
		})
	}
}

func TestFairWeightedQueueLimitIsExact(t *testing.T) {
	for _, limit := range []int{1, 10, 16, 20, 30, 100} {
		q := NewFairWeightedQueue(limit)
		for id := uint64(1); id <= 200; id++ {
			q.Enqueue("a", &Item{ID: id})
		}
		n := 0
		for q.Dequeue(false, uint64(n), time.Now()) != nil {
			n++
		}
		assert.Equal(t, limit, n)

		// Raising the limit makes the blocked group deliverable at once.
		require.NoError(t, q.UpdateMaxUnacked(limit+5))
		assert.Equal(t, uint64(5), q.Deliverable())
		assert.Equal(t, uint64(5), drain(q))
	}
}

func drain(q MemoryQueue) uint64 {
	var dequeued uint64
	for q.Dequeue(false, dequeued, time.Now()) != nil {
		dequeued++
	}
	return dequeued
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
