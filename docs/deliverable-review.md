# Deliverable and groups counts: review findings

## Context

BE-5422 caps transcode jobs per domain with fair queues and `max_unacked`. To
see how much work is held back by that cap, each queue reports two new numbers,
in `GetStats` (HTTP and gRPC) and as Prometheus gauges:

- **deliverable**: ready messages a dequeue can hand out now. Fair queues leave
  out messages held back by their group's unacked limit; delayed queues leave
  out messages scheduled for later.
- **groups**: groups with queued or unacked messages.

Both are kept up to date by every mutation so reading them is O(1) (or close
to it), since `updatePrometheusQueueSizes` reads them after every enqueue,
dequeue, ack and nack.

A code review of the change found nine issues. Eight are fixed; one (the weight
truncation) is left for a separate ticket. Review of the PR found six more,
all fixed; see [PR review](#pr-review).

## Findings

| # | Finding | Where | Status |
|---|---------|-------|--------|
| 1 | `UpdateMaxUnacked` recomputed the deliverable total but left every group's stored weight as it was, so `Dequeue` and `PeekReady` disagreed with `Deliverable` until each group next changed. | `FairWeightedQueue.UpdateMaxUnacked` | Fixed |
| 2 | Round-robin `activeGroups` never went back down when a prefix group's node (`a` for `a.b`) was pruned, so `Groups` stayed above 0 on an empty queue. | `FairRoundRobinQueue.groupActive` | Fixed |
| 3 | `UpdateQueue` changed the unacked limit, and with it the deliverable count, without refreshing the gauges. | `Queue.UpdateQueue` | Fixed |
| 4 | The delayed queue's `Deliverable` returned `Len()`, counting messages scheduled for later. | `DelayedQueue.Deliverable` | Fixed |
| 5 | With no limit, a negative unacked count (a duplicate release) overflowed `MaxInt64 - unacked`, making the group's deliverable count 0. | `FairWeightedQueue.UpdateWeights` | Fixed |
| 6 | `GetStats` read its counts under separate locks (and `Len()` twice), so `Total` could differ from `Ready + Unacked` and `Deliverable` could exceed `Ready`. | `Queue.GetStats` | Fixed |
| 7 | A deleted queue's Prometheus series were never removed, so its gauges kept exporting their last values. | `Queue.DeleteQueue`, `QueueManager.Reset` | Fixed |
| 8 | `CalculateWeight` truncates `weight * 10`, so a weighted group stops being picked below its limit (100 allows 91). `effectiveMaxUnacked` models this instead of fixing it. | `CalculateWeight` | Open, separate ticket |
| 9 | Six mutators repeated the same before/after bookkeeping for the deliverable total. | `FairWeightedQueue` | Fixed |

### 1. Stale weights after a limit change

`UpdateMaxUnacked` now recomputes every group's weight along with the total.

The old code skipped this on purpose, to avoid changing which group `Dequeue`
picks for a given seed. That reasoning was backwards: a replica restored from a
snapshot rebuilds every weight with the current limit, so a live replica that
kept the old weights could pick a different group for the same seed. Recomputing
keeps them in step. `WeightedAVL.Sample` depends only on each key's weight, in
key order, and not on the tree's shape, so the order the groups are updated in
does not matter.

`TestFSMDeterminism` now changes the limit in about 3% of its operations (fair
queues only). It rarely catches this bug, because both replicas apply each change
the same way and only differ if a restore lands before the stale groups are
touched again. `TestFairWeightedQueueUpdateMaxUnackedRecomputesWeights` checks it
directly by comparing the weights with a queue built from scratch.

### 2. Groups count stuck after pruning

`groupActive` now checks that the group's own node has messages queued, not that
the node exists. A node outlives its own messages while a subgroup still has
some, and `removeEmptyChild` prunes it later without tracking its group. With the
new check the group is already inactive by then, so pruning cannot leave the
count behind.

### 5. Negative unacked count

`UpdateWeights` returns early when the group's count is already 0. The key
outlives the group's last unacked message while it still has queued ones, so
checking that the key exists was not enough.

### 6. Inconsistent stats

`GetStats` reads `Ready` once, derives `Total` from it, and caps `Deliverable` at
`Ready`. The gauge is capped the same way. The counts still come from separate
locks; one snapshot under a single lock would need a new method on
`MemoryQueue` and was not worth it.

### 7. Series left after delete

`PrometheusMetrics.DeleteQueue` removes every series of a queue: counters and
gauges. It runs from `Queue.DeleteQueue` and from `QueueManager.Reset`, which
drops all queues before a snapshot restore. A queue that comes back starts its
counters from 0, which `rate()` treats as a counter reset.

### 9. Repeated bookkeeping

Each mutator now starts with `defer q.trackDeliverable(group)()`, like the
round-robin queue's `trackActive`.

## Delayed queues

A delayed queue's messages become due as time passes, with no mutation, so a
plain counter updated by mutations is not enough. Three ways to count them were
considered.

**First fix: walk the heap once a second.** Cache the count for the current
second and walk the due part of the heap when the second changes. A min-heap's
children are never due before their parent, so the walk visits O(due) items.
It is correct, but the walk holds the queue's lock, and with a large backlog
(when the metric matters most) it stalls one operation a second.

**Option 1: per-second buckets (chosen).** Keep `due` (messages with
`Priority <= frontier`), a map of message counts per future second, and a
min-heap of those seconds. A mutation adds to or subtracts from `due` or its
second's bucket. As time passes, `advance` moves each bucket that came due into
`due` and moves the frontier forward. Each message moves once.

**Option 2: an order-statistics tree.** Replace the heap with a balanced tree
keyed by `(priority, id)` that tracks subtree sizes, and answer "how many are
due" with a rank query.

### Time

n = messages in the queue, F = distinct future seconds among them (F ≤ n, and F
is at most the scheduling horizon in seconds).

| Operation | Heap walk | Option 1: buckets | Option 2: tree |
|-----------|-----------|-------------------|----------------|
| Enqueue | O(log n) | O(log n) + O(log F) for a new second | O(log n) |
| Dequeue | O(log n) | O(log n) + O(1) | O(log n) |
| Delete | O(log n) | O(log n) + O(1) | O(log n) |
| UpdatePriority | O(log n) | O(log n) + O(1), or O(log F) for a new second | O(log n) |
| Peek / PeekReady | O(1) | O(1) | O(log n), or O(1) with a cached minimum |
| `Deliverable` | O(due) once a second | amortized O(log F) | O(log n) |

Option 1's bucket work is amortized over the enqueues that created the buckets.
A single call can cost O(F log F) after a long quiet period, but mutations also
advance the frontier, so that only happens when nothing touches the queue.

### Memory

| | Option 1 | Option 2 |
|-|----------|----------|
| Per message | Unchanged: a slice slot and an `idToIndex` entry | A tree node of about 48–56 bytes plus an id-to-node map entry |
| Extra | O(F): one map entry and one heap slot per future second | None |
| 1M messages | At most about 4 MB with delays up to a day (F ≤ 86,400), independent of n | About 40–50 MB more, plus a million objects for the GC to scan |

### Correctness and scope

| | Option 1 | Option 2 |
|-|----------|----------|
| Clock steps back | Recount from scratch, O(n log F), only on a clock step | Always exact for any `now` |
| What changes | `DelayedQueue` only | The data structure behind every `DelayedQueue` operation; its tie-break must match `PriorityMemoryQueue.Less` or dequeue order changes and replicas diverge |
| Ack queue | Not affected: max-first queues do not count | Pays the extra memory unless it keeps the heap |

Option 2 would only be worth it for questions option 1 cannot answer, such as
"how many are due within 5 minutes".

### Implementation notes

- `track` handles every mutation. It also calls `advance` with the current time,
  so buckets drain even when nothing calls `Deliverable` (Prometheus off, no
  stats requests); otherwise the map would grow with uptime.
- A bucket that empties (its messages deleted or rescheduled) leaves the map
  and the heap at once; each bucket keeps its heap index for `heap.Remove`. So
  the buckets follow the live messages, not past cancellations.
- `DelayedQueue.UpdatePriority` needs the message's old priority to move it
  between counts, so `Queue.UpdatePriority` must not change the item first.
- The clock is `time.Now()`, as in `PeekReady`. The count is for reporting
  only, so it does not need the Raft log's time.
- The ack queue (`NewDelayedQueue(false)`) keeps no counting state and reports
  `Len()`.

### Benchmark

`BenchmarkDelayedQueueDeliverable`: 1M messages, about 860k of them due; each
operation is an enqueue, a dequeue and a `Deliverable` call, as
`updatePrometheusQueueSizes` does. Apple M2 Pro, 3 runs of 3s each.

| | ns/op | Slowest `Deliverable` | allocs/op |
|-|-------|-----------------------|-----------|
| Heap walk | 1,961–2,020 | 8.6–9.4 ms | 1 |
| Option 1 | 2,219–2,277 | 30–46 µs | 1 |

Option 1 removes the once-a-second stall for about 10% on the average operation,
spent on reading the clock and updating the buckets. (The first version, which
kept emptied buckets, measured 2,084–2,093 ns/op; the loop does not empty
buckets, so part of the difference may be noise.)

## PR review

Six findings from review on [PR #6](https://github.com/kgantsov/doq/pull/6),
all fixed.

| Finding | Fix |
|---------|-----|
| Empty future buckets stayed until their second passed, so scheduling and cancelling messages at many distinct future seconds grew memory with history, not live messages. | A bucket leaves the map and the heap as soon as it empties (`addFuture`, indexed `bucketHeap`). `TestDelayedQueueCancelledMessagesLeaveNoBuckets`. |
| `Queue.UpdatePriority` changed the item's priority through the shared pointer before calling the in-memory queue, so the delayed queue took the new priority for the old one and moved the wrong count. | `Queue.UpdatePriority` no longer changes the item; the ready queue updates its own. `TestQueueUpdatePriorityDelayedDeliverable`. |
| The deliverable gauge stayed stale as delayed messages came due, since nothing refreshed it without an operation. | The ack monitor's tick (`acknowledgement_check_interval`, 1s by default) refreshes the gauges, so they lag by at most one tick. `TestQueuePrometheusRefresh/coming_due`. |
| `Queue.Delete` and `Queue.UpdatePriority` did not refresh the gauges. | Both call `updatePrometheusQueueSizes`. `TestQueuePrometheusRefresh/delete`. |
| Round-robin: counting only leaves missed a prefix group's own messages. With `a` and `a.b` queued, `Deliverable` said 1, but two dequeues succeed, since draining `a.b` prunes it and makes `a` a leaf. | Each node now caches what its subtree can hand out; see below. `TestFairRoundRobinQueueDeliverablePrefixGroups/reached_after_subgroup_drains`. |
| Round-robin: the count ignored a prefix group's unacked limit, which `dequeueFromNode` also applies to internal nodes. With `a` unacked at limit 1 and `a.b` queued, `Deliverable` said 1 and `Dequeue` returned nil. | Same change. `TestFairRoundRobinQueueDeliverablePrefixGroups/gated_by_prefix_limit`. |

Two related fixes came out of these:

- **In-flight priority changes overwrote the ack deadline.** For an unacked
  message the item `Queue.UpdatePriority` changed was the ack queue's, whose
  priority is the ack deadline, and it did so without fixing the heap. The
  message timed out at the wrong time and could break the ack queue's order.
  Dropping the line fixes it; the new priority applies when the message is
  redelivered, which reads it from storage.
  `TestQueueUpdatePriorityInFlightKeepsAckDeadline`.
- **The tick could export a deleted queue's series again.** `DeleteQueue`
  closes the monitor's channel without waiting for the goroutine, so a tick in
  progress could set the gauges after their series were removed. The refresh
  takes `q.mu` and skips a stopped queue, and `QueueManager.Reset` now stops
  each queue under `q.mu` too (`Queue.shutdown`).

### Round-robin prefix groups

A group can be a prefix of another (`a` and `a.b`). `dequeueFromNode` enters a
node other than the root only while the node's group is under its limit, and
reaches a node's own messages only after every child drains completely and is
pruned. Each node now caches its subtree's deliverable count and whether that
leaves messages behind (`blocked`). Its parent keeps the sum of those counts and
the number of blocked children, so a node is recomputed in O(1)
(`refreshNode`):

- not the root and its group at the limit: 0;
- otherwise: its children's sum, plus, if no child is blocked, its own messages
  up to the room left in its group.

A mutation recomputes the path from its node to the root (`refreshPath`), which
costs O(depth). An ack or `MarkUnacked` looks the group's node up by path, since
a prefix node may hold no messages of its own and so have no `groupKeyToLeaf`
entry. `PeekReady` now reads `deliverable > 0`, replacing the `readyLeaves`
counter, so it no longer reports ready when a prefix limit blocks every path.

The random-operation tests now use groups of depth 1 to 3, so prefixes occur,
and check against an oracle that recounts the tree from scratch, and against
draining the queue. Enqueue, dequeue and `PeekReady` benchmarks did not change
beyond noise.

### Rollout

The ack-deadline fix changes what an `UpdatePriority` Raft command does to an
in-flight message, so replicas running old and new code, or replaying old log
entries, can disagree on its ack deadline. Their messages do not diverge: only
the leader's ack sweep reads deadlines, and what it expires is replicated as an
`AckTimeout` command, which applies without checking the deadline. A leader with
a different deadline redelivers the message earlier or later. Roll it out to the
whole cluster before relying on it.

On a weighted queue, an `UpdateQueue` command that changes `max_unacked` now
recomputes every group's weight at once, while old code waits until each group
next changes. `Dequeue` commands do not record the message they picked, so
replaying an old `UpdateQueue` entry the new way would pick different messages
than the first time: one acked on dequeue could come back, and one never
delivered could be dropped. New commands therefore set
`RaftCommand.recomputeWeights`, and entries without it replay the old way.

Old code ignores that field, so in a half-upgraded cluster the replicas would
still diverge. Do not change `max_unacked` on a weighted queue until every node
runs the new code.

## Behavior changes

- On a weighted queue, `Dequeue` follows a new `max_unacked` as soon as it is
  set, rather than as each group next changes.
- Deleting a queue or restoring a snapshot removes the queue's counters as well
  as its gauges.
- A delayed queue's `deliverable` no longer counts messages scheduled for later.
- The queue gauges also refresh on every ack monitor tick.
- On a round-robin queue with prefix groups, `deliverable` counts the prefix
  group's messages that become reachable as its subgroups drain, and leaves out
  subgroups blocked by the prefix group's limit. `PeekReady` follows the same
  gating.
- Changing an in-flight message's priority no longer touches its ack deadline;
  the priority applies when it is redelivered.

## Open

- **Weight truncation (#8).** Fixing `CalculateWeight` so a group's weight is 0
  only at its limit (for example a minimum weight of 1 below the limit) would
  make `effectiveMaxUnacked` equal `max_unacked` and remove the binary search.
  It changes how often each group is picked on every weighted queue, and the
  expected values in `TestCalculateWeight`, so it needs its own ticket.
