package memory

import (
	"container/heap"
	"math"
	"sort"
	"sync"
	"time"

	avl "github.com/kgantsov/doq/pkg/weighted_avl"
	"github.com/rs/zerolog/log"
)

type FairWeightedQueue struct {
	maxUnacked int
	// effectiveMaxUnacked is the unacked count at which a group's weight drops to
	// 0 and Dequeue stops picking it; see effectiveMaxUnacked.
	effectiveMaxUnacked int
	// deliverable is the sum of groupDeliverable over all groups, kept up to date
	// by trackDeliverable around every mutation so Deliverable is O(1).
	deliverable int

	weights        *avl.WeightedAVL
	unackedByGroup map[string]int
	queues         map[string]*PriorityMemoryQueue
	mu             sync.RWMutex
}

// CalculateWeight calculates the weight for a group based on unacked items and queue size.
func CalculateWeight(maxUnacked int, unacked int, queueSize int) int {
	if queueSize == 0 {
		return 0
	}

	if maxUnacked == 0 {
		// default to max int
		maxUnacked = math.MaxInt64
	}

	if unacked >= maxUnacked {
		return 0
	}
	unackedFactor := 1 - float64(unacked)/float64(maxUnacked+1)
	queueSizeFactor := float64(1)
	// queueSizeFactor := float64(queueSize) / float64(queueSize+unacked) // Optional: normalizes queue size impact
	weight := unackedFactor * queueSizeFactor * 10
	return int(weight)
}

// effectiveMaxUnacked returns the unacked count at which CalculateWeight first
// returns 0 for a non-empty group. CalculateWeight truncates, so above a limit
// of 18 a group stops being picked below maxUnacked (100 allows 91). The weight
// never grows with unacked, so a binary search finds it.
func effectiveMaxUnacked(maxUnacked int) int {
	if maxUnacked == 0 || maxUnacked == math.MaxInt64 {
		return math.MaxInt64
	}
	return sort.Search(maxUnacked, func(unacked int) bool {
		return CalculateWeight(maxUnacked, unacked, 1) == 0
	})
}

func NewFairWeightedQueue(maxUnacked int) *FairWeightedQueue {
	return &FairWeightedQueue{
		weights:             avl.NewWeightedAVL(),
		queues:              make(map[string]*PriorityMemoryQueue),
		unackedByGroup:      make(map[string]int),
		maxUnacked:          maxUnacked,
		effectiveMaxUnacked: effectiveMaxUnacked(maxUnacked),
	}
}

// groupDeliverable is how many of group's queued messages Dequeue can still hand
// out before the group reaches its effective unacked limit. Must be called under
// the lock.
func (q *FairWeightedQueue) groupDeliverable(group string) int {
	queue, ok := q.queues[group]
	if !ok {
		return 0
	}
	return min(queue.Len(), max(0, q.effectiveMaxUnacked-q.unackedByGroup[group]))
}

// trackDeliverable records group's deliverable count and returns a func that
// applies the change since then to the total, for a mutator to defer:
//
//	defer q.trackDeliverable(group)()
//
// Must be called under the lock.
func (q *FairWeightedQueue) trackDeliverable(group string) func() {
	before := q.groupDeliverable(group)
	return func() {
		q.deliverable += q.groupDeliverable(group) - before
	}
}

func (q *FairWeightedQueue) UpdateMaxUnacked(maxUnacked int) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.setMaxUnacked(maxUnacked)

	// The limit applies to every group, so recompute every weight. A replica
	// restored from a snapshot computes its weights with the new limit, so a
	// live one must too or the two would pick different groups for the same
	// seed. Sample depends only on each key's weight, not on the order the keys
	// are updated in.
	for group, queue := range q.queues {
		q.weights.Update(
			group, CalculateWeight(q.maxUnacked, q.unackedByGroup[group], queue.Len()),
		)
	}
	return nil
}

// UpdateMaxUnackedKeepWeights changes the limit but leaves each group's weight
// as it is until the group next changes. Raft commands from before
// RaftCommand.recomputeWeights were applied this way, and replaying them must
// lead to the same dequeues.
func (q *FairWeightedQueue) UpdateMaxUnackedKeepWeights(maxUnacked int) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.setMaxUnacked(maxUnacked)
}

// setMaxUnacked sets the limit and recounts the deliverable total, but leaves
// the weights alone. Must be called under the lock.
func (q *FairWeightedQueue) setMaxUnacked(maxUnacked int) {
	if maxUnacked == 0 {
		// default to max int
		maxUnacked = math.MaxInt64
	}
	q.maxUnacked = maxUnacked
	q.effectiveMaxUnacked = effectiveMaxUnacked(maxUnacked)

	q.deliverable = 0
	for group := range q.queues {
		q.deliverable += q.groupDeliverable(group)
	}
}

func (q *FairWeightedQueue) Enqueue(group string, item *Item) {
	q.mu.Lock()
	defer q.mu.Unlock()

	defer q.trackDeliverable(group)()

	if _, ok := q.queues[group]; !ok {
		q.queues[group] = NewPriorityMemoryQueue(true)
	}

	heap.Push(q.queues[group], item)

	q.weights.Update(
		group,
		CalculateWeight(q.maxUnacked, q.unackedByGroup[group], q.queues[group].Len()),
	)
}

func (q *FairWeightedQueue) Dequeue(ack bool, seed uint64, now time.Time) *Item {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.queues) == 0 {
		return nil
	}

	var selectedGroup string

	selectedGroup = q.weights.Sample(seed)
	if selectedGroup == "" {
		log.Debug().Msgf("No group selected")
		return nil
	}

	defer q.trackDeliverable(selectedGroup)()

	item := heap.Pop(q.queues[selectedGroup]).(*Item)
	if item == nil {
		log.Debug().Msgf("No item in queue for group %s", selectedGroup)
		return nil
	}

	if !ack {
		q.unackedByGroup[selectedGroup]++
	}
	if q.unackedByGroup[selectedGroup] == 0 && q.queues[selectedGroup].Len() == 0 {
		delete(q.queues, selectedGroup)
		delete(q.unackedByGroup, selectedGroup)
		q.weights.Remove(selectedGroup)
	} else {
		q.weights.Update(
			selectedGroup,
			CalculateWeight(
				q.maxUnacked, q.unackedByGroup[selectedGroup], q.queues[selectedGroup].Len(),
			),
		)
	}

	return item
}

// PeekReady reports whether Dequeue would currently return a message: some group
// must hold messages and sit under the unacked limit (i.e. carry a non-zero
// weight). Readiness is event-based (an ack frees an unacked slot), so
// nextReadyIn is always 0.
func (q *FairWeightedQueue) PeekReady() (bool, time.Duration) {
	q.mu.RLock()
	defer q.mu.RUnlock()

	// Each group's stored weight is CalculateWeight(...), which is always >= 0
	// and is > 0 exactly when that group has a deliverable message under the
	// unacked limit. The AVL keeps a running root sum, so a positive total means
	// at least one group is ready — an O(1) check instead of scanning every group.
	return q.weights.Sum() > 0, 0
}

func (q *FairWeightedQueue) Get(group string, id uint64) *Item {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, ok := q.queues[group]; !ok {
		return nil
	}

	return q.queues[group].Get(id)
}

func (q *FairWeightedQueue) Delete(group string, id uint64) *Item {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, ok := q.queues[group]; !ok {
		return nil
	}

	defer q.trackDeliverable(group)()

	item := q.queues[group].Delete(id)
	if item == nil {
		return nil
	}

	// Like Dequeue, only drop the group once it has neither ready nor unacked
	// messages; dropping it earlier would forget its in-flight messages and let
	// it exceed its unacked limit.
	if q.queues[group].Len() == 0 && q.unackedByGroup[group] == 0 {
		delete(q.queues, group)
		delete(q.unackedByGroup, group)
		q.weights.Remove(group)
	} else {
		q.weights.Update(
			group,
			CalculateWeight(q.maxUnacked, q.unackedByGroup[group], q.queues[group].Len()),
		)
	}

	return item
}

func (q *FairWeightedQueue) UpdatePriority(group string, id uint64, priority int64) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, ok := q.queues[group]; !ok {
		return
	}

	q.queues[group].UpdatePriority(id, priority)
}

func (q *FairWeightedQueue) Len() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()

	var total uint64
	for _, queue := range q.queues {
		total += uint64(queue.Len())
	}
	return total
}

func (q *FairWeightedQueue) Deliverable() uint64 {
	q.mu.RLock()
	defer q.mu.RUnlock()

	return uint64(q.deliverable)
}

// Groups counts the groups in queues, which holds a group exactly while it has
// queued or unacked messages.
func (q *FairWeightedQueue) Groups() uint64 {
	q.mu.RLock()
	defer q.mu.RUnlock()

	return uint64(len(q.queues))
}

func (q *FairWeightedQueue) UpdateWeights(group string, id uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	// The key outlives its last unacked message while the group still holds
	// queued ones, so check the count too: a release with nothing in flight
	// (a duplicate) must not drive it negative.
	if q.unackedByGroup[group] <= 0 {
		return nil
	}

	defer q.trackDeliverable(group)()

	q.unackedByGroup[group]--

	q.weights.Update(
		group,
		CalculateWeight(
			q.maxUnacked, q.unackedByGroup[group], q.queues[group].Len(),
		),
	)

	if q.queues[group].Len() == 0 && q.unackedByGroup[group] <= 0 {
		// if q.unackedByGroup[group] <= 0 {
		delete(q.unackedByGroup, group)
		delete(q.queues, group)
		q.weights.Remove(group)
	}

	return nil
}

func (q *FairWeightedQueue) MarkUnacked(group string) {
	q.mu.Lock()
	defer q.mu.Unlock()

	defer q.trackDeliverable(group)()

	// Dequeue(ack=false) keeps an emptied group's queue while it has unacked
	// messages, and UpdateWeights relies on it existing; do the same here.
	if _, ok := q.queues[group]; !ok {
		q.queues[group] = NewPriorityMemoryQueue(true)
	}

	q.unackedByGroup[group]++
	q.weights.Update(
		group,
		CalculateWeight(q.maxUnacked, q.unackedByGroup[group], q.queues[group].Len()),
	)
}
