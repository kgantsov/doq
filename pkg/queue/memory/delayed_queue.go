package memory

import (
	"container/heap"
	"math"
	"sync"
	"time"
)

type DelayedQueue struct {
	queue *PriorityMemoryQueue
	mu    sync.RWMutex

	// A min-first queue counts its due messages for Deliverable without walking
	// the heap: due counts the messages with Priority <= frontier (a Unix
	// second), and future holds a bucket per later second that has messages,
	// with seconds a min-heap of the same buckets. As time passes, advance moves
	// the buckets that came due into due, so each message moves once. A bucket
	// that empties leaves both at once, so their size follows the live messages.
	due      int
	frontier int64
	future   map[int64]*dueBucket
	seconds  bucketHeap
}

// dueBucket counts a delayed queue's messages scheduled for one second.
type dueBucket struct {
	second int64
	count  int
	index  int // position in bucketHeap, for heap.Remove
}

func NewDelayedQueue(minFirst bool) *DelayedQueue {
	return &DelayedQueue{
		queue:    NewPriorityMemoryQueue(minFirst),
		frontier: math.MinInt64,
		future:   make(map[int64]*dueBucket),
	}
}

func (pq *DelayedQueue) UpdateMaxUnacked(maxUnacked int) error {
	return nil
}

// Enqueue adds item, or, when an item with its ID is already queued, moves that
// item to item's priority. The id index holds one position per ID, so a second
// entry for an ID could never be reached by Get, Delete or UpdatePriority.
func (pq *DelayedQueue) Enqueue(group string, item *Item) {
	pq.mu.Lock()
	defer pq.mu.Unlock()

	if existing := pq.queue.Get(item.ID); existing != nil {
		pq.track(existing.Priority, -1)
		pq.queue.UpdatePriority(item.ID, item.Priority)
		pq.track(item.Priority, 1)
		return
	}

	heap.Push(pq.queue, item)
	pq.track(item.Priority, 1)
}

// track counts delta messages with priority entering (1) or leaving (-1) the
// queue, in due or in their second's bucket. It also advances the frontier to
// now, so buckets are drained even when nothing calls Deliverable. A max-first
// queue (the ack queue) does not count. Must be called under the write lock.
func (pq *DelayedQueue) track(priority int64, delta int) {
	if !pq.queue.minFirst {
		return
	}
	pq.advance(time.Now().UTC().Unix())

	if priority <= pq.frontier {
		pq.due += delta
		return
	}
	pq.addFuture(priority, delta)
}

// addFuture adds delta to the bucket of second, creating it, or dropping it once
// it is empty. Must be called under the write lock.
func (pq *DelayedQueue) addFuture(second int64, delta int) {
	bucket, ok := pq.future[second]
	if !ok {
		bucket = &dueBucket{second: second}
		pq.future[second] = bucket
		heap.Push(&pq.seconds, bucket)
	}
	bucket.count += delta
	if bucket.count == 0 {
		heap.Remove(&pq.seconds, bucket.index)
		delete(pq.future, second)
	}
}

// advance moves the buckets of every second up to now into due and moves the
// frontier to now. It never moves the frontier back; see deliverableAt for a
// clock that does. Must be called under the write lock.
func (pq *DelayedQueue) advance(now int64) {
	for len(pq.seconds) > 0 && pq.seconds[0].second <= now {
		bucket := heap.Pop(&pq.seconds).(*dueBucket)
		pq.due += bucket.count
		delete(pq.future, bucket.second)
	}
	pq.frontier = max(pq.frontier, now)
}

// recount rebuilds due and the buckets from every message, with the frontier at
// now. Must be called under the write lock.
func (pq *DelayedQueue) recount(now int64) {
	pq.due = 0
	pq.frontier = now
	pq.future = make(map[int64]*dueBucket)
	pq.seconds = nil
	for _, item := range pq.queue.items {
		if item.Priority <= now {
			pq.due++
			continue
		}
		pq.addFuture(item.Priority, 1)
	}
}

func (pq *DelayedQueue) Dequeue(ack bool, seed uint64, now time.Time) *Item {
	pq.mu.Lock()
	defer pq.mu.Unlock()

	if pq.queue.Len() == 0 {
		return nil
	}

	queueItem := pq.queue.Peek().(*Item)

	if int64(queueItem.Priority) > now.UTC().Unix() {
		// Delayed message handling
		// If a priority is in the future, return nil
		return nil
	}

	item := heap.Pop(pq.queue).(*Item)
	pq.track(item.Priority, -1)
	return item
}

// PeekReady reports whether the head message is deliverable now, using the same
// scheduled-time gating as Dequeue but without popping. When the head is
// scheduled in the future, nextReadyIn is the time until it matures.
func (pq *DelayedQueue) PeekReady() (bool, time.Duration) {
	pq.mu.RLock()
	defer pq.mu.RUnlock()

	if pq.queue.Len() == 0 {
		return false, 0
	}

	head := pq.queue.Peek().(*Item)
	now := time.Now().UTC().Unix()
	if head.Priority > now {
		return false, time.Duration(head.Priority-now) * time.Second
	}
	return true, 0
}

// PeekReadyItem returns the head item if it is deliverable now, without popping
// it. It returns nil when the queue is empty or the head is scheduled in the
// future.
func (pq *DelayedQueue) PeekReadyItem() *Item {
	pq.mu.RLock()
	defer pq.mu.RUnlock()

	if pq.queue.Len() == 0 {
		return nil
	}

	head := pq.queue.Peek().(*Item)
	if head.Priority > time.Now().UTC().Unix() {
		return nil
	}
	return head
}

func (pq *DelayedQueue) Get(group string, id uint64) *Item {
	pq.mu.RLock()
	defer pq.mu.RUnlock()

	return pq.queue.Get(id)
}

func (pq *DelayedQueue) Delete(group string, id uint64) *Item {
	pq.mu.Lock()
	defer pq.mu.Unlock()

	item := pq.queue.Delete(id)
	if item != nil {
		pq.track(item.Priority, -1)
	}
	return item
}

func (pq *DelayedQueue) UpdatePriority(group string, id uint64, priority int64) {
	pq.mu.Lock()
	defer pq.mu.Unlock()

	item := pq.queue.Get(id)
	if item == nil {
		return
	}
	pq.track(item.Priority, -1)
	pq.queue.UpdatePriority(id, priority)
	pq.track(priority, 1)
}

func (pq *DelayedQueue) Len() uint64 {
	pq.mu.RLock()
	defer pq.mu.RUnlock()

	return uint64(pq.queue.Len())
}

// Deliverable counts the messages that are due now, the ones Dequeue can hand
// out. Messages scheduled in the future are left out. A max-first queue (the
// ack queue) does not gate on time, so all of its messages count.
func (pq *DelayedQueue) Deliverable() uint64 {
	pq.mu.Lock()
	defer pq.mu.Unlock()

	if !pq.queue.minFirst {
		return uint64(pq.queue.Len())
	}
	return uint64(pq.deliverableAt(time.Now().UTC().Unix()))
}

// deliverableAt counts the messages due at now. If the clock went back past the
// frontier, due would still count messages that are no longer due, so it
// recounts from scratch; that costs O(n log n) but only happens on a clock
// step. Must be called under the write lock.
func (pq *DelayedQueue) deliverableAt(now int64) int {
	if now < pq.frontier {
		pq.recount(now)
	} else {
		pq.advance(now)
	}
	return pq.due
}

// bucketHeap is a min-heap of buckets by second, for container/heap. It keeps
// each bucket's index current so a bucket can be removed from the middle.
type bucketHeap []*dueBucket

func (h bucketHeap) Len() int           { return len(h) }
func (h bucketHeap) Less(i, j int) bool { return h[i].second < h[j].second }
func (h bucketHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *bucketHeap) Push(x any) {
	bucket := x.(*dueBucket)
	bucket.index = len(*h)
	*h = append(*h, bucket)
}

func (h *bucketHeap) Pop() any {
	old := *h
	bucket := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return bucket
}

// Groups is always 0: delayed queues do not group messages.
func (pq *DelayedQueue) Groups() uint64 {
	return 0
}

func (pq *DelayedQueue) UpdateWeights(group string, id uint64) error {

	return nil
}

func (pq *DelayedQueue) MarkUnacked(group string) {}

// Items returns a copy of every item in the queue, in no particular order.
func (pq *DelayedQueue) Items() []Item {
	pq.mu.RLock()
	defer pq.mu.RUnlock()

	items := make([]Item, 0, len(pq.queue.items))
	for _, item := range pq.queue.items {
		items = append(items, *item)
	}
	return items
}
