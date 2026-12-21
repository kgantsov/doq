package memory

import (
	"container/heap"
	"math"
	"strings"
	"sync"
	"time"
)

// GroupNode represents a node in the hierarchical group tree
type GroupNode struct {
	name         string
	children     map[string]*GroupNode
	childrenList *LinkedList
	currentChild *LinkedListNode
	queue        *PriorityMemoryQueue
	parent       *GroupNode
	messageCount uint64
	// groupKey is the dot-joined path from the root's child down to this node,
	// computed once at insert time so readiness/dequeue checks don't rebuild
	// (and allocate) it on every visit. The root's groupKey is "".
	groupKey string
	// deliverable caches how many messages a run of dequeues without acks can
	// hand out from this node's subtree, and blocked whether that leaves some of
	// them behind. childDeliverable and blockedChildren aggregate the same over
	// the node's children, so refreshNode recomputes a node in O(1) and a
	// mutation only updates the path from its node to the root.
	deliverable      int
	blocked          bool
	childDeliverable int
	blockedChildren  int
}

func NewGroupNode(name string, parent *GroupNode) *GroupNode {
	return &GroupNode{
		name:         name,
		children:     make(map[string]*GroupNode),
		childrenList: &LinkedList{},
		queue:        NewPriorityMemoryQueue(true),
		parent:       parent,
		messageCount: 0,
	}
}

// FairRoundRobinQueue is a fair queue that balances between different groups
type FairRoundRobinQueue struct {
	root           *GroupNode
	mu             sync.RWMutex
	maxUnacked     int
	unackedByGroup map[string]int
	totalMessages  uint64
	groupKeyToLeaf map[string]*GroupNode
	// deliverable is the root's deliverable count: how many messages Dequeue
	// hands out before any ack. PeekReady and Deliverable read it in O(1). It is
	// maintained by refreshPath at every mutation point.
	deliverable int
	// activeGroups counts the groups that hold queued or unacked messages,
	// maintained by trackActive around every mutation of a group.
	activeGroups int
}

// NewFairRoundRobinQueue creates a new FairQueue
func NewFairRoundRobinQueue(maxUnacked int) *FairRoundRobinQueue {
	if maxUnacked == 0 {
		maxUnacked = math.MaxInt64
	}
	return &FairRoundRobinQueue{
		root:           NewGroupNode("root", nil),
		unackedByGroup: make(map[string]int),
		maxUnacked:     maxUnacked,
		groupKeyToLeaf: make(map[string]*GroupNode),
	}
}

func (fq *FairRoundRobinQueue) UpdateMaxUnacked(maxUnacked int) error {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	if maxUnacked == 0 {
		maxUnacked = math.MaxInt64
	}
	fq.maxUnacked = maxUnacked

	// The limit gates every node, so recompute them all, children first.
	var walk func(node *GroupNode)
	walk = func(node *GroupNode) {
		for _, child := range node.children {
			walk(child)
		}
		fq.refreshNode(node)
	}
	walk(fq.root)
	return nil
}

// groupKey maps a message's group to its key in the tree. A message enqueued
// without a group is stored with an empty one but lives under "default", so
// every lookup by the stored group has to go through here.
func groupKey(group string) string {
	if group == "" {
		return "default"
	}
	return group
}

// Enqueue adds a message to the queue
func (fq *FairRoundRobinQueue) Enqueue(group string, item *Item) {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	group = groupKey(group)

	wasActive := fq.groupActive(group)
	defer fq.trackActive(group, wasActive)

	groups := strings.Split(group, ".")

	item.Group = group

	// Navigate/create the tree structure
	current := fq.root
	for _, groupName := range groups {
		if _, exists := current.children[groupName]; !exists {
			// Create new child node
			child := NewGroupNode(groupName, current)
			// Cache the full path key once; the root has an empty groupKey so
			// its direct children key on just their own name.
			if current.groupKey == "" {
				child.groupKey = groupName
			} else {
				child.groupKey = current.groupKey + "." + groupName
			}
			current.children[groupName] = child

			// Add to linked list for round-robin
			node := NewLinkedListNode(groupName, nil)
			node.queue = nil // This is not a leaf node initially
			current.childrenList.Append(node)
		}
		current = current.children[groupName]
	}

	// Current is now the leaf node - add message to its queue
	heap.Push(current.queue, item)

	// Update message counts up the tree
	node := current
	for node != nil {
		node.messageCount++
		node = node.parent
	}

	fq.groupKeyToLeaf[group] = current
	fq.totalMessages++

	// The destination node's queue just grew, and any node created on the way
	// gained a child; both are on the path to the root.
	fq.refreshPath(current)
}

// dequeueFromNode recursively dequeues from a node using round-robin
func (fq *FairRoundRobinQueue) dequeueFromNode(node *GroupNode) *Item {
	// Base case: leaf node with messages
	if len(node.children) == 0 {
		if node.queue.Len() > 0 {
			return heap.Pop(node.queue).(*Item)
		}
		return nil
	}

	// Recursive case: internal node - do round-robin on children
	if node.childrenList.Len() == 0 {
		return nil
	}

	// Initialize current child if needed
	if node.currentChild == nil {
		node.currentChild = node.childrenList.head
	}

	startNode := node.currentChild
	visited := 0
	maxVisits := int(node.childrenList.Len())

	for visited < maxVisits {
		childName := node.currentChild.group
		childNode := node.children[childName]

		// Check unacked limit for this group
		groupKey := fq.getGroupKeyForNode(childNode)
		if fq.unackedByGroup[groupKey] < fq.maxUnacked {
			// Try to dequeue from this child
			item := fq.dequeueFromNode(childNode)
			if item != nil {
				// Move to next child for next dequeue
				node.currentChild = node.currentChild.next
				if node.currentChild == nil {
					node.currentChild = node.childrenList.head
				}

				return item
			}
		}

		// Move to next child
		node.currentChild = node.currentChild.next
		if node.currentChild == nil {
			node.currentChild = node.childrenList.head
		}

		visited++
		if node.currentChild == startNode {
			break
		}
	}

	return nil
}

// getGroupKeyForNode returns the node's precomputed dot-joined path key. The key
// is populated at insert time (see Enqueue), so this is an O(1) field read.
func (fq *FairRoundRobinQueue) getGroupKeyForNode(node *GroupNode) string {
	return node.groupKey
}

// refreshNode recomputes node's deliverable count and blocked flag from its own
// queue and its children's cached values, and passes the change on to its
// parent's aggregates (or to the queue's total for the root). It mirrors
// dequeueFromNode:
//
//   - A node other than the root is only entered while its group is under the
//     unacked limit. Dequeues from its subtree raise its descendants' counts,
//     not its own, so an entered node can hand out what its children can.
//   - A node's own messages (group "a" when "a.b" also has messages) are only
//     reached once its children are pruned, which needs every child to drain
//     completely; it can then hand them out up to the room left in its group.
//
// Call it after any change to the node's queue, its group's unacked count, or
// its children's values. Must be called under the write lock.
func (fq *FairRoundRobinQueue) refreshNode(node *GroupNode) {
	deliverable := 0
	unacked := fq.unackedByGroup[node.groupKey]
	if node.parent == nil || unacked < fq.maxUnacked {
		deliverable = node.childDeliverable
		if node.blockedChildren == 0 {
			deliverable += min(node.queue.Len(), max(0, fq.maxUnacked-unacked))
		}
	}
	blocked := uint64(deliverable) < node.messageCount

	if node.parent == nil {
		fq.deliverable = deliverable
	} else {
		node.parent.childDeliverable += deliverable - node.deliverable
		if blocked != node.blocked {
			if blocked {
				node.parent.blockedChildren++
			} else {
				node.parent.blockedChildren--
			}
		}
	}
	node.deliverable = deliverable
	node.blocked = blocked
}

// refreshPath recomputes node and every ancestor up to the root. A mutation
// changes the message counts along that whole path, so it cannot stop early.
// Must be called under the write lock.
func (fq *FairRoundRobinQueue) refreshPath(node *GroupNode) {
	for ; node != nil; node = node.parent {
		fq.refreshNode(node)
	}
}

// refreshGroup recomputes the node of group, if the tree has one, after its
// unacked count changed. The node may be a prefix of another group's path
// without holding messages of its own, so it is looked up by path rather than
// in groupKeyToLeaf. Must be called under the write lock.
func (fq *FairRoundRobinQueue) refreshGroup(group string) {
	node := fq.root
	for rest, more := group, true; more; {
		var name string
		name, rest, more = strings.Cut(rest, ".")
		if node = node.children[name]; node == nil {
			return
		}
	}
	fq.refreshPath(node)
}

// groupActive reports whether group holds queued or unacked messages. A group's
// node can outlive its own messages while a subgroup (group "a" for "a.b") still
// has some, and removeEmptyChild later prunes it without tracking group, so
// check the node's own queue rather than whether the node exists.
func (fq *FairRoundRobinQueue) groupActive(group string) bool {
	node, ok := fq.groupKeyToLeaf[group]
	return (ok && node.queue.Len() > 0) || fq.unackedByGroup[group] > 0
}

// trackActive keeps activeGroups in sync after a mutation of group, which was
// active before it iff wasActive. Must be called under the write lock.
func (fq *FairRoundRobinQueue) trackActive(group string, wasActive bool) {
	active := fq.groupActive(group)
	if active == wasActive {
		return
	}
	if active {
		fq.activeGroups++
	} else {
		fq.activeGroups--
	}
}

func (fq *FairRoundRobinQueue) removeEmptyChild(parent *GroupNode, childName string) {
	child := parent.children[childName]

	// Drop the child's contributions to its parent before it leaves the tree.
	parent.childDeliverable -= child.deliverable
	if child.blocked {
		parent.blockedChildren--
	}
	child.deliverable = 0
	child.blocked = false

	// Remove from linked list
	current := parent.childrenList.head
	for current != nil {
		if current.group == childName {
			parent.childrenList.Remove(current)
			break
		}
		current = current.next
	}

	// Remove from maps
	delete(parent.children, childName)

	// remove leaf reference
	groupKey := fq.getGroupKeyForNode(child)
	delete(fq.groupKeyToLeaf, groupKey)

	// Reset RR pointer
	if parent.currentChild != nil && parent.currentChild.group == childName {
		parent.currentChild = parent.childrenList.head
	}

	// recursively clean empty parents
	if parent != fq.root && parent.messageCount == 0 {
		fq.removeEmptyChild(parent.parent, parent.name)
	} else {
		// parent kept (root, or still holds messages); if it just lost its last
		// child its own messages are reachable again.
		fq.refreshPath(parent)
	}
}

// Dequeue removes and returns the next message in a fair way
func (fq *FairRoundRobinQueue) Dequeue(ack bool, seed uint64, now time.Time) *Item {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	item := fq.dequeueFromNode(fq.root)
	if item == nil {
		return nil
	}
	// The group held the message just popped, so it was active.
	defer fq.trackActive(item.Group, true)

	// Account for the new unacked slot first so the refresh below sees the
	// up-to-date count (a group that just hit its limit is no longer ready).
	if !ack {
		fq.unackedByGroup[item.Group]++
	}

	// Update message counts up the tree
	if leaf, exists := fq.groupKeyToLeaf[item.Group]; exists {
		node := leaf
		for node != nil {
			node.messageCount--
			node = node.parent
		}

		if leaf.messageCount == 0 {
			// Emptied leaf leaves the tree; removeEmptyChild drops its counts.
			fq.removeEmptyChild(leaf.parent, leaf.name)
		} else {
			fq.refreshPath(leaf)
		}
	}

	fq.totalMessages--
	return item
}

// hasReadyNode reports whether any leaf reachable from node holds a message
// whose group is under the unacked limit. It mirrors the gating in
// dequeueFromNode but visits every child (order-independent) and mutates no
// round-robin state. PeekReady no longer uses it (deliverable answers in O(1));
// it is retained as an independent oracle for tests.
func (fq *FairRoundRobinQueue) hasReadyNode(node *GroupNode) bool {
	if len(node.children) == 0 {
		return node.queue.Len() > 0
	}

	for _, childNode := range node.children {
		groupKey := fq.getGroupKeyForNode(childNode)
		if fq.unackedByGroup[groupKey] < fq.maxUnacked && fq.hasReadyNode(childNode) {
			return true
		}
	}
	return false
}

// PeekReady reports whether Dequeue would currently return a message. Readiness
// is event-based (an ack frees an unacked slot), so nextReadyIn is always 0.
// Backed by the incrementally maintained deliverable count, so it is O(1)
// regardless of how many groups the tree holds.
func (fq *FairRoundRobinQueue) PeekReady() (bool, time.Duration) {
	fq.mu.RLock()
	defer fq.mu.RUnlock()

	return fq.deliverable > 0, 0
}

func (fq *FairRoundRobinQueue) Get(group string, id uint64) *Item {
	fq.mu.RLock()
	defer fq.mu.RUnlock()

	group = groupKey(group)

	if leaf, exists := fq.groupKeyToLeaf[group]; exists {
		return leaf.queue.Get(id)
	}
	return nil
}

func (fq *FairRoundRobinQueue) Delete(group string, id uint64) *Item {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	group = groupKey(group)
	defer fq.trackActive(group, fq.groupActive(group))

	if leaf, exists := fq.groupKeyToLeaf[group]; exists {
		item := leaf.queue.Delete(id)
		if item != nil {
			// Update message counts up the tree
			node := leaf
			for node != nil {
				node.messageCount--
				node = node.parent
			}

			if leaf.messageCount == 0 {
				fq.removeEmptyChild(leaf.parent, leaf.name)
			} else {
				fq.refreshPath(leaf)
			}

			fq.totalMessages--
		}
		return item
	}
	return nil
}

func (fq *FairRoundRobinQueue) UpdatePriority(group string, id uint64, priority int64) {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	group = groupKey(group)

	if leaf, exists := fq.groupKeyToLeaf[group]; exists {
		leaf.queue.UpdatePriority(id, priority)
	}
}

func (fq *FairRoundRobinQueue) Len() uint64 {
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	return fq.totalMessages
}

func (fq *FairRoundRobinQueue) Deliverable() uint64 {
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	return uint64(fq.deliverable)
}

func (fq *FairRoundRobinQueue) Groups() uint64 {
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	return uint64(fq.activeGroups)
}

func (fq *FairRoundRobinQueue) UpdateWeights(group string, id uint64) error {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	group = groupKey(group)

	count, ok := fq.unackedByGroup[group]
	if !ok {
		return nil
	}
	defer fq.trackActive(group, fq.groupActive(group))

	count--
	if count <= 0 {
		delete(fq.unackedByGroup, group)
	} else {
		fq.unackedByGroup[group] = count
	}

	// Freeing an unacked slot can make a previously blocked node ready again.
	fq.refreshGroup(group)
	return nil
}

func (fq *FairRoundRobinQueue) MarkUnacked(group string) {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	group = groupKey(group)
	defer fq.trackActive(group, fq.groupActive(group))

	fq.unackedByGroup[group]++

	// A group that just hit its unacked limit is no longer ready.
	fq.refreshGroup(group)
}

// SchedulingNode is the scheduling state of one internal node of the group tree:
// the order its children are visited in, and the child the next dequeue starts
// from ("" for the first child).
type SchedulingNode struct {
	Path     string // dot-joined group path; "" is the root
	Children []string
	Current  string
}

// SchedulingState returns the scheduling state of every internal node, in
// depth-first order. Children are visited in the order they were created and the
// cursors move with every dequeue, so neither can be rebuilt from the messages
// alone; snapshots persist this alongside them.
func (fq *FairRoundRobinQueue) SchedulingState() []SchedulingNode {
	fq.mu.RLock()
	defer fq.mu.RUnlock()

	var nodes []SchedulingNode
	var walk func(node *GroupNode)
	walk = func(node *GroupNode) {
		if node.childrenList.Len() == 0 {
			return
		}

		state := SchedulingNode{Path: node.groupKey}
		if node.currentChild != nil {
			state.Current = node.currentChild.group
		}
		for child := node.childrenList.head; child != nil; child = child.next {
			state.Children = append(state.Children, child.group)
		}
		nodes = append(nodes, state)

		for _, name := range state.Children {
			walk(node.children[name])
		}
	}
	walk(fq.root)

	return nodes
}

// RestoreSchedulingState reorders the group tree's children and resets its
// cursors to a state captured by SchedulingState. Nodes or children that do not
// exist in the current tree are skipped; children missing from the state keep
// their relative order after the listed ones.
func (fq *FairRoundRobinQueue) RestoreSchedulingState(nodes []SchedulingNode) {
	fq.mu.Lock()
	defer fq.mu.Unlock()

	for _, state := range nodes {
		node := fq.root
		if state.Path != "" {
			for _, name := range strings.Split(state.Path, ".") {
				node = node.children[name]
				if node == nil {
					break
				}
			}
		}
		if node == nil {
			continue
		}

		listed := make(map[string]bool, len(state.Children))
		ordered := &LinkedList{}
		for _, name := range state.Children {
			if _, ok := node.children[name]; ok && !listed[name] {
				listed[name] = true
				ordered.Append(NewLinkedListNode(name, nil))
			}
		}
		for child := node.childrenList.head; child != nil; child = child.next {
			if !listed[child.group] {
				ordered.Append(NewLinkedListNode(child.group, nil))
			}
		}
		node.childrenList = ordered

		node.currentChild = nil
		for child := ordered.head; child != nil; child = child.next {
			if child.group == state.Current {
				node.currentChild = child
				break
			}
		}
	}
}
