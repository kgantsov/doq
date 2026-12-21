package queue

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/hashicorp/raft"
	"github.com/kgantsov/doq/pkg/config"
	"github.com/kgantsov/doq/pkg/entity"
	"github.com/kgantsov/doq/pkg/errors"
	"github.com/kgantsov/doq/pkg/metrics"
	pb "github.com/kgantsov/doq/pkg/proto"
	"github.com/kgantsov/doq/pkg/queue/memory"
	"github.com/kgantsov/doq/pkg/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

type QueueInfo struct {
	Name     string
	Type     string
	Settings entity.QueueSettings
	Stats    *metrics.Stats
	Ready    int64
	Unacked  int64
	Total    int64
	// Deliverable is the part of Ready that a dequeue can hand out now: fair
	// queues leave out messages held back by their group's unacked limit,
	// delayed queues those scheduled for later.
	Deliverable int64
	// Groups is the number of groups with queued or unacked messages.
	Groups int64
}

// AckTimeoutHandler handles an expired ack deadline for message id in queue
// queueName. Returning an error (e.g. because this node is not the leader)
// leaves the message unacked; the monitor retries on its next tick.
type AckTimeoutHandler func(queueName string, id uint64) error

type Queue struct {
	config *entity.QueueConfig
	cfg    *config.Config

	PrometheusMetrics *metrics.PrometheusMetrics
	stats             *metrics.QueueStats

	queue memory.MemoryQueue
	store storage.Store

	mu sync.Mutex

	ackQueueMonitoringChan chan struct{}
	ackQueue               *memory.DelayedQueue
	// ackTimeoutHandler is called by the ack monitor for every message whose
	// ack deadline has passed. It must arrange for AckTimeout to be applied,
	// e.g. by replicating an AckTimeout command through Raft. When nil, ack
	// deadlines never expire.
	ackTimeoutHandler AckTimeoutHandler

	notifyMu sync.Mutex
	notifyCh chan struct{}
}

func NewQueue(
	store storage.Store, cfg *config.Config, promMetrics *metrics.PrometheusMetrics,
) *Queue {

	bpq := &Queue{
		store:             store,
		cfg:               cfg,
		ackQueue:          memory.NewDelayedQueue(false),
		PrometheusMetrics: promMetrics,
		stats:             metrics.NewQueueStats(cfg.Queue.QueueStats.WindowSide),
		notifyCh:          make(chan struct{}),
	}

	return bpq
}

func (q *Queue) Init(queueType, queueName string, settings entity.QueueSettings) error {
	var queue memory.MemoryQueue

	log.Info().Msgf("Initializing queue: %s, type: %s, settings: %+v", queueName, queueType, settings)

	switch strings.ToUpper(queueType) {
	case "FAIR":
		switch strings.ToUpper(settings.Strategy) {
		case "ROUND_ROBIN", "":
			log.Info().Msg("Using round-robin strategy for fair queue")
			queue = memory.NewFairRoundRobinQueue(settings.MaxUnacked)
		case "WEIGHTED":
			log.Info().Msg("Using weighted strategy for fair queue")
			queue = memory.NewFairWeightedQueue(settings.MaxUnacked)
		default:
			log.Warn().Msgf("Unknown fair queue strategy: %s, defaulting to round-robin", settings.Strategy)
			queue = memory.NewFairRoundRobinQueue(settings.MaxUnacked)
		}
	case "DELAYED":
		log.Info().Msg("Using delayed queue")
		queue = memory.NewDelayedQueue(true)
	default:
		return errors.ErrInvalidQueueType
	}

	q.config = &entity.QueueConfig{
		Name:     queueName,
		Type:     queueType,
		Settings: settings,
	}
	q.queue = queue

	q.StartAckQueueMonitoring()

	go q.stats.Start()

	return nil
}

func (q *Queue) GetStats() *QueueInfo {
	// Each count takes its own lock, so a concurrent operation can land between
	// them. Read Ready once so Total adds up, and cap Deliverable at it so the
	// held-back count (Ready - Deliverable) never goes negative.
	ready := int64(q.queue.Len())
	unacked := int64(q.ackQueue.Len())

	return &QueueInfo{
		Name:     q.config.Name,
		Type:     q.config.Type,
		Settings: q.config.Settings,
		Stats:    q.stats.GetRPS(),
		Ready:    ready,
		Unacked:  unacked,
		Total:    ready + unacked,

		Deliverable: min(int64(q.queue.Deliverable()), ready),
		Groups:      int64(q.queue.Groups()),
	}
}

func (q *Queue) updatePrometheusQueueSizes() {
	if q.cfg.Prometheus.Enabled {
		readyMessages := float64(q.queue.Len())
		unackedMessages := float64(q.ackQueue.Len())

		q.PrometheusMetrics.Messages.With(
			prometheus.Labels{"queue_name": q.config.Name},
		).Set(readyMessages + unackedMessages)
		q.PrometheusMetrics.UnackedMessages.With(
			prometheus.Labels{"queue_name": q.config.Name},
		).Set(unackedMessages)
		q.PrometheusMetrics.ReadyMessages.With(
			prometheus.Labels{"queue_name": q.config.Name},
		).Set(readyMessages)
		q.PrometheusMetrics.DeliverableMessages.With(
			prometheus.Labels{"queue_name": q.config.Name},
		).Set(min(float64(q.queue.Deliverable()), readyMessages))
		q.PrometheusMetrics.Groups.With(
			prometheus.Labels{"queue_name": q.config.Name},
		).Set(float64(q.queue.Groups()))
	}
}

func (q *Queue) monitorAckQueue() {
	ticker := time.NewTicker(
		time.Duration(q.cfg.Queue.AcknowledgementCheckInterval) * time.Second,
	)

	for {
		select {
		case <-ticker.C:
			q.expireAcks()
			q.refreshPrometheusQueueSizes()
		case <-q.ackQueueMonitoringChan:
			return
		}
	}
}

// refreshPrometheusQueueSizes refreshes the gauges on the monitor's tick, since
// delayed messages become deliverable as time passes, with no operation to
// refresh them. It holds q.mu and skips a stopped queue, so it cannot export
// the series again after DeleteQueue or shutdown removed them.
func (q *Queue) refreshPrometheusQueueSizes() {
	q.mu.Lock()
	defer q.mu.Unlock()

	select {
	case <-q.ackQueueMonitoringChan:
		return
	default:
	}
	q.updatePrometheusQueueSizes()
}

// expireAcks hands every message whose ack deadline has passed to the ack
// timeout handler. The monitor never re-queues a message on its own: the move
// back to the ready queue only happens when AckTimeout is applied, which under
// Raft is a replicated command. That keeps followers, and log replay on
// restart, consistent with what the leader actually did.
func (q *Queue) expireAcks() {
	handler := q.ackTimeoutHandler
	if handler == nil {
		return
	}

	for {
		item := q.ackQueue.PeekReadyItem()
		if item == nil {
			return
		}

		if err := handler(q.config.Name, item.ID); err != nil {
			log.Debug().Err(err).Msgf("Ack timeout for message %d not applied", item.ID)
			return
		}

		// The handler succeeded but the message is still at the head (e.g. the
		// command was applied but failed); stop until the next tick instead of
		// spinning on it.
		if next := q.ackQueue.PeekReadyItem(); next != nil && next.ID == item.ID {
			return
		}
	}
}

// AckTimeout moves an unacked message whose ack deadline has passed back to the
// ready queue. It is applied through the FSM so every replica re-queues the
// same message at the same point in the log.
func (q *Queue) AckTimeout(id uint64) error {
	item := q.ackQueue.Get("default", id)
	if item == nil {
		return errors.ErrMessageNotFound
	}

	message, err := q.Get(id)
	if err != nil {
		log.Error().Err(err).Msgf("Failed to get message by ID: %d", id)

		// The message is gone from storage, so there is nothing to re-queue.
		// Drop the stale unacked entry anyway (releasing its fair-queue slot),
		// or the ack sweep retries this same head item on every tick.
		if q.ackQueue.Delete("default", id) != nil && q.config.Type == "fair" {
			q.queue.UpdateWeights(item.Group, id)
		}

		return err
	}

	dropped, err := q.redeliverOrDrop(message, 0)
	if err != nil {
		return err
	}

	if dropped {
		log.Debug().Msgf("Dropped message after ack timeout: %d", message.ID)
	} else {
		log.Debug().Msgf("Re-enqueued message: %d", message.ID)
	}

	if q.cfg.Prometheus.Enabled {
		q.updatePrometheusQueueSizes()
	}

	return nil
}

func (q *Queue) StartAckQueueMonitoring() {
	q.ackQueueMonitoringChan = make(chan struct{})
	go q.monitorAckQueue()
}

func (q *Queue) StopAckQueueMonitoring() {
	close(q.ackQueueMonitoringChan)
}

// notify wakes any goroutines blocked in NotifyChan by closing the current
// channel and installing a fresh one. Called whenever a message becomes
// available on the ready queue (enqueue, nack, or ack-timeout redelivery) so a
// streaming consumer can react immediately instead of polling.
func (q *Queue) notify() {
	q.notifyMu.Lock()
	close(q.notifyCh)
	q.notifyCh = make(chan struct{})
	q.notifyMu.Unlock()
}

// NotifyChan returns a channel that is closed the next time a message becomes
// available on the ready queue. Callers should obtain the channel *before*
// checking the queue so an enqueue that races in between still wakes them.
func (q *Queue) NotifyChan() <-chan struct{} {
	q.notifyMu.Lock()
	defer q.notifyMu.Unlock()
	return q.notifyCh
}

func (q *Queue) CreateQueue(queueType, queueName string, settings entity.QueueSettings) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	// Init rejects these too, but only after the queue has been stored.
	switch strings.ToUpper(queueType) {
	case "FAIR", "DELAYED":
	default:
		return errors.ErrInvalidQueueType
	}

	if queueType == "delayed" {
		if settings.Strategy == "WEIGHTED" || settings.Strategy == "ROUND_ROBIN" {
			return errors.ErrInvalidStrategy
		}
		// if settings.AckTimeout != 0 {
		// 	return errors.ErrInvalidAckTimeout
		// }
		if settings.MaxUnacked != 0 {
			return errors.ErrInvalidMaxUnacked
		}
	} else if queueType == "fair" {
		if settings.Strategy == "STRATEGY_UNSPECIFIED" {
			return errors.ErrInvalidStrategy
		}
	}

	if settings.AckTimeout == 0 {
		settings.AckTimeout = uint32(q.cfg.Queue.DefaultAcknowledgementTimeout)
	} else if settings.AckTimeout < 10 {
		return errors.ErrInvalidAckTimeout
	}

	q.config = &entity.QueueConfig{Name: queueName, Type: queueType, Settings: settings}

	err := q.store.CreateQueue(queueType, queueName, settings)
	if err != nil {
		return err
	}

	return q.Init(queueType, queueName, settings)
}

// UpdateQueue changes the queue's settings. recomputeWeights is false only when
// replaying a Raft command from before RaftCommand.recomputeWeights existed.
func (q *Queue) UpdateQueue(settings entity.QueueSettings, recomputeWeights bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.config.Settings.Strategy != settings.Strategy {
		return errors.ErrInvalidQueueSettings
	}

	if settings.AckTimeout == 0 {
		settings.AckTimeout = uint32(q.cfg.Queue.DefaultAcknowledgementTimeout)
	} else if settings.AckTimeout < 10 {
		return errors.ErrInvalidAckTimeout
	}

	q.config.Settings = settings

	err := q.store.UpdateQueue(q.config.Type, q.config.Name, settings)
	if err != nil {
		return err
	}

	if weighted, ok := q.queue.(*memory.FairWeightedQueue); ok && !recomputeWeights {
		weighted.UpdateMaxUnackedKeepWeights(settings.MaxUnacked)
	} else if err := q.queue.UpdateMaxUnacked(settings.MaxUnacked); err != nil {
		return err
	}

	// The limit changes how many messages are deliverable.
	q.updatePrometheusQueueSizes()

	return nil
}

func (q *Queue) DeleteQueue() error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.config == nil {
		return errors.ErrQueueNotFound
	}

	err := q.store.DeleteQueue(q.config.Name)
	if err != nil {
		return err
	}

	q.stop()
	q.deletePrometheusMetrics()

	return nil
}

// shutdown stops the queue and removes its series without deleting its data,
// for a manager that drops every queue before restoring a snapshot.
func (q *Queue) shutdown() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.stop()
	q.deletePrometheusMetrics()
}

// deletePrometheusMetrics stops exporting the queue's series, so a queue that
// is gone does not keep reporting its last values.
func (q *Queue) deletePrometheusMetrics() {
	if q.cfg.Prometheus.Enabled {
		q.PrometheusMetrics.DeleteQueue(q.config.Name)
	}
}

// stop shuts down the queue's background work and wakes any consumer blocked
// in NotifyChan, so it looks the queue up again instead of waiting on a queue
// that no longer exists.
func (q *Queue) stop() {
	q.StopAckQueueMonitoring()
	q.stats.Stop()
	q.notify()
}

func (q *Queue) Load(queueName string) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	qc, err := q.store.LoadQueue(queueName)
	if err != nil {
		return err
	}

	err = q.Init(qc.Type, qc.Name, qc.Settings)
	if err != nil {
		return err
	}

	q.updatePrometheusQueueSizes()

	return nil
}

func (q *Queue) Enqueue(
	id uint64,
	group string,
	priority int64,
	content string,
	metadata map[string]string,
) (*entity.Message, error) {
	if q.config.Type != "fair" {
		group = "default"
	}

	// An enqueue for an id that is ready or unacked changes nothing and returns
	// the stored message: client retries are safe, and an unacked message isn't
	// handed to a second consumer.
	if q.contains(group, id) {
		log.Debug().Msgf("Message %d already exists, ignoring enqueue", id)
		existing, err := q.store.Get(q.config.Name, id)
		if err != nil {
			return nil, err
		}
		existing.AlreadyExists = true
		return existing, nil
	}

	queueItem := &memory.Item{
		ID:       id,
		Group:    group,
		Priority: priority,
	}

	msg, err := q.store.Enqueue(
		q.config.Name, queueItem.ID, queueItem.Group, queueItem.Priority, content, metadata,
	)
	if err != nil {
		return msg, err
	}

	log.Debug().Msgf("Enqueuing new item with ID %d", queueItem.ID)
	q.queue.Enqueue(msg.Group, queueItem)
	q.notify()

	q.stats.IncrementEnqueue()

	if q.cfg.Prometheus.Enabled {
		q.PrometheusMetrics.EnqueueTotal.With(prometheus.Labels{"queue_name": q.config.Name}).Inc()

		q.updatePrometheusQueueSizes()
	}

	return msg, nil
}

// contains reports whether id is on the ready queue or unacked. It asks the
// in-memory queues, not the store: they always match the FSM's position in the
// Raft log, while a node restarting without a snapshot replays the log over a
// store that already holds the entries' results.
func (q *Queue) contains(group string, id uint64) bool {
	if q.ackQueue.Get("default", id) != nil || q.queue.Get(group, id) != nil {
		return true
	}

	// A fair queue's ready queue is looked up by group, and the id may come
	// back under a different one. The store only says where to look.
	if q.config.Type == "fair" {
		if stored, err := q.store.Get(q.config.Name, id); err == nil && stored.Group != group {
			return q.queue.Get(stored.Group, id) != nil
		}
	}

	return false
}

// Dequeue removes and returns the next message. seed drives the random pick of
// weighted fair queues and now gates delayed messages and sets the ack deadline
// (see memory.MemoryQueue.Dequeue). The FSM passes the Raft log index and the
// leader's append time so every replica dequeues the same message with the same
// deadline.
func (q *Queue) Dequeue(ack bool, seed uint64, now time.Time) (*entity.Message, error) {
	if q.queue.Len() == 0 {
		return nil, errors.ErrEmptyQueue
	}

	queueItem := q.queue.Dequeue(ack, seed, now)
	if queueItem == nil {
		return nil, errors.ErrEmptyQueue
	}

	msg, err := q.store.Dequeue(q.config.Name, queueItem.ID, ack)

	if err != nil {
		return nil, err
	}

	if !ack {
		q.ackQueue.Enqueue(
			"default",
			&memory.Item{
				ID: queueItem.ID,
				Priority: now.UTC().Add(
					time.Duration(q.config.Settings.AckTimeout) * time.Second,
				).Unix(),
				Group: msg.Group,
			},
		)
	}

	q.stats.IncrementDequeue()
	if q.cfg.Prometheus.Enabled {
		q.PrometheusMetrics.DequeueTotal.With(prometheus.Labels{"queue_name": q.config.Name}).Inc()

		q.updatePrometheusQueueSizes()
	}

	return msg, nil
}

// PeekReady reports, without mutating state, whether Dequeue would currently
// return a message. Callers use it to avoid replicating a no-op Dequeue through
// Raft while the queue is empty or a delayed message is waiting out its delay.
// nextReadyIn is the time until the head becomes deliverable when that is
// time-based and known (delayed queues), else 0.
func (q *Queue) PeekReady() (bool, time.Duration) {
	return q.queue.PeekReady()
}

func (q *Queue) Get(id uint64) (*entity.Message, error) {
	return q.store.Get(q.config.Name, id)
}

func (q *Queue) Delete(id uint64) error {
	msg, err := q.store.Delete(q.config.Name, id)
	if err != nil {
		return err
	}

	group := msg.Group
	q.queue.Delete(group, id)
	// Deleting an in-flight message takes it out of the unacked state, so
	// release its unacked slot for fair queues, as Ack, Nack and AckTimeout do.
	// Otherwise the group's unacked counter leaks and eventually starves it.
	if q.ackQueue.Delete(group, id) != nil && q.config.Type == "fair" {
		q.queue.UpdateWeights(group, id)
	}

	q.updatePrometheusQueueSizes()

	return nil
}

func (q *Queue) UpdatePriority(id uint64, newPriority int64) error {
	msg, err := q.store.Get(q.config.Name, id)
	if err != nil {
		return err
	}

	group := msg.Group
	queueItem := q.queue.Get(group, id)

	if queueItem == nil {
		queueItem = q.ackQueue.Get(group, id)
		if queueItem == nil {
			return errors.ErrMessageNotFound
		}
	}

	msg, err = q.store.UpdatePriority(q.config.Name, id, newPriority)
	if err != nil {
		return err
	}

	// Leave queueItem alone: the ready queue updates its own item, and needs the
	// old priority to do so (the delayed queue moves the message between due
	// counts). An in-flight message's item is in the ack queue, where Priority is
	// its ack deadline; it takes the new priority from storage when it is
	// redelivered.
	q.queue.UpdatePriority(group, id, newPriority)

	q.updatePrometheusQueueSizes()

	return nil
}

// Touch extends an unacked message's ack deadline to now plus the ack timeout.
// The FSM passes the leader's append time as now.
func (q *Queue) Touch(id uint64, now time.Time) error {
	queueItem := q.ackQueue.Get("default", id)

	if queueItem == nil {
		return errors.ErrMessageNotFound
	}

	q.ackQueue.UpdatePriority(
		"default",
		id,
		now.UTC().Add(
			time.Duration(q.config.Settings.AckTimeout)*time.Second,
		).Unix(),
	)

	return nil
}

func (q *Queue) Ack(id uint64) error {
	queueItem := q.ackQueue.Get("default", id)

	if queueItem == nil {
		return errors.ErrMessageNotFound
	}

	if q.config.Type == "fair" {
		msg, err := q.Get(queueItem.ID)
		if err != nil {
			log.Error().Err(err).Msgf("Failed to get message by ID: %d", queueItem.ID)
			return err
		}

		q.queue.UpdateWeights(msg.Group, msg.ID)
	}

	err := q.store.Ack(q.config.Name, queueItem.ID)
	if err != nil {
		return err
	}

	q.ackQueue.Delete("default", queueItem.ID)

	q.stats.IncrementAck()
	if q.cfg.Prometheus.Enabled {
		q.PrometheusMetrics.AckTotal.With(prometheus.Labels{"queue_name": q.config.Name}).Inc()

		q.updatePrometheusQueueSizes()
	}
	return nil
}

func (q *Queue) Nack(id uint64, priority int64, metadata map[string]string) error {
	item := q.ackQueue.Get("default", id)

	if item == nil {
		return errors.ErrMessageNotFound
	}

	message, err := q.Get(item.ID)
	if err != nil {
		log.Error().Err(err).Msgf("Failed to get message by ID: %d", item.ID)
		return err
	}

	dropped, err := q.redeliverOrDrop(message, priority)
	if err != nil {
		return err
	}

	// Only persist the caller's priority/metadata when the message survived:
	// writing them back to a message that was just deleted would resurrect a
	// partial record under its key.
	if !dropped && (metadata != nil || (priority != 0 && priority != message.Priority)) {
		if err := q.store.UpdateMessage(q.config.Name, message.ID, priority, "", metadata); err != nil {
			log.Error().Err(err).Msgf("Failed to update message: %d", message.ID)
			return err
		}
	}

	q.stats.IncrementNack()
	if q.cfg.Prometheus.Enabled {
		q.PrometheusMetrics.NackTotal.With(prometheus.Labels{"queue_name": q.config.Name}).Inc()

		q.updatePrometheusQueueSizes()
	}

	return nil
}

// redeliverOrDrop takes a message out of the in-flight (unacked) state after a
// failed delivery — an explicit nack or an ack timeout — and either puts it back
// on the ready queue or, once the queue's DeliveryLimit is exhausted, removes it
// for good. It reports whether the message was dropped so callers can skip work
// on a message that no longer exists.
//
// newPriority is 0 to keep the message's current priority. The message must
// still be in the ack queue: this is the single place either failure path
// releases its unacked slot, and doing it twice corrupts the fair-queue
// per-group counter.
//
// The delivery counter itself is not touched here — Store.Dequeue owns it — so
// message.DeliveryCount already includes the delivery that just failed.
func (q *Queue) redeliverOrDrop(message *entity.Message, newPriority int64) (bool, error) {
	if limit := q.config.Settings.DeliveryLimit; limit > 0 && message.DeliveryCount >= limit {
		log.Warn().
			Str("queue", q.config.Name).
			Uint64("id", message.ID).
			Str("group", message.Group).
			Uint32("delivery_count", message.DeliveryCount).
			Uint32("delivery_limit", limit).
			Msg("Dropping message: delivery limit reached")

		// q.Delete removes the message from storage, the ready queue and the ack
		// queue, and releases the fair-queue unacked slot because the message is
		// still in flight here — the same release the redelivery path below does.
		if err := q.Delete(message.ID); err != nil {
			return false, err
		}

		if q.cfg.Prometheus.Enabled {
			q.PrometheusMetrics.DroppedTotal.With(
				prometheus.Labels{"queue_name": q.config.Name},
			).Inc()
		}

		// Nothing became available, so no q.notify().
		return true, nil
	}

	q.ackQueue.Delete("default", message.ID)

	queueItem := &memory.Item{
		ID:       message.ID,
		Priority: message.Priority,
		Group:    message.Group,
	}

	if newPriority != 0 {
		queueItem.Priority = newPriority
	}

	q.queue.Enqueue(message.Group, queueItem)
	// A redelivered message leaves the in-flight (unacked) state, so release its
	// unacked slot for fair queues. Otherwise the per-group unacked counter
	// leaks upward on every failure and eventually pins the group's weight to 0,
	// permanently starving it (see "No group selected" log spam).
	if q.config.Type == "fair" {
		q.queue.UpdateWeights(message.Group, message.ID)
	}

	q.notify()

	return false, nil
}

func (q *Queue) Len() int {
	return int(q.queue.Len())
}

// UnackedSnapshot returns the in-flight messages and their ack deadlines,
// sorted by ID. The FSM captures it under its lock when a snapshot starts, so it
// matches the snapshot's Badger transaction.
func (q *Queue) UnackedSnapshot() []*pb.UnackedMessage {
	items := q.ackQueue.Items()
	unacked := make([]*pb.UnackedMessage, 0, len(items))
	for _, item := range items {
		unacked = append(unacked, &pb.UnackedMessage{Id: item.ID, AckDeadline: item.Priority})
	}
	sort.Slice(unacked, func(i, j int) bool { return unacked[i].Id < unacked[j].Id })
	return unacked
}

// SnapshotState is the part of a queue's state that lives only in memory but
// must survive a snapshot: its in-flight messages and, for round-robin fair
// queues, the group scheduling order and cursors.
type SnapshotState struct {
	Unacked    []*pb.UnackedMessage
	RoundRobin *pb.RoundRobinState
}

// schedulingStater is implemented by memory queues whose dequeue order depends
// on scheduling state beyond their messages (round-robin fair queues).
type schedulingStater interface {
	SchedulingState() []memory.SchedulingNode
	RestoreSchedulingState(nodes []memory.SchedulingNode)
}

// CaptureSnapshotState returns the queue's in-memory snapshot state. The FSM
// calls it under its lock when a snapshot starts, so it matches the snapshot's
// Badger transaction.
func (q *Queue) CaptureSnapshotState() *SnapshotState {
	state := &SnapshotState{Unacked: q.UnackedSnapshot()}

	if s, ok := q.queue.(schedulingStater); ok {
		state.RoundRobin = &pb.RoundRobinState{}
		for _, node := range s.SchedulingState() {
			state.RoundRobin.Nodes = append(state.RoundRobin.Nodes, &pb.RoundRobinNode{
				Path:     node.Path,
				Children: node.Children,
				Current:  node.Current,
			})
		}
	}

	return state
}

// PersistSnapshot writes the queue's config, unacked markers and messages, then
// its round-robin scheduling state. The scheduling state goes last so restore
// applies it to the tree rebuilt from the messages.
func (q *Queue) PersistSnapshot(sink raft.SnapshotSink, txn *badger.Txn, state *SnapshotState) error {
	if state == nil {
		state = &SnapshotState{}
	}

	if err := q.store.PersistSnapshot(q.config, state.Unacked, sink, txn); err != nil {
		return err
	}

	if state.RoundRobin != nil {
		item := &pb.SnapshotItem{
			Item: &pb.SnapshotItem_RoundRobinState{RoundRobinState: state.RoundRobin},
		}
		if err := storage.WriteSnapshotItem(sink, item); err != nil {
			return err
		}
	}

	return nil
}

// RestoreRoundRobinState applies round-robin scheduling state from a snapshot.
// It is a no-op for queues without scheduling state.
func (q *Queue) RestoreRoundRobinState(state *pb.RoundRobinState) {
	s, ok := q.queue.(schedulingStater)
	if !ok || state == nil {
		return
	}

	nodes := make([]memory.SchedulingNode, 0, len(state.Nodes))
	for _, node := range state.Nodes {
		nodes = append(nodes, memory.SchedulingNode{
			Path:     node.Path,
			Children: node.Children,
			Current:  node.Current,
		})
	}
	s.RestoreSchedulingState(nodes)
}

// EnqueueRestored restores a message from a snapshot onto the ready queue. It
// writes the message exactly as it was persisted, so fields the normal Enqueue
// path has no parameter for — notably DeliveryCount — survive the restore
// instead of silently resetting to zero.
//
// Unlike Enqueue it does not count towards the queue's enqueue traffic stats: a
// snapshot install is not client traffic.
func (q *Queue) EnqueueRestored(msg *entity.Message) error {
	if q.config.Type != "fair" {
		msg.Group = "default"
	}

	if err := q.store.RestoreMessage(q.config.Name, msg); err != nil {
		return err
	}

	// Restoring over existing state (a follower installing a snapshot): the
	// message may already be on the ready queue here.
	if q.queue.Get(msg.Group, msg.ID) == nil {
		q.queue.Enqueue(msg.Group, &memory.Item{
			ID:       msg.ID,
			Group:    msg.Group,
			Priority: msg.Priority,
		})
		q.notify()
	}

	if q.cfg.Prometheus.Enabled {
		q.updatePrometheusQueueSizes()
	}

	return nil
}

// RestoreUnacked restores a message from a snapshot as in flight: it goes to the
// ack queue with its original deadline, not to the ready queue, and counts
// towards its group's unacked limit in fair queues. Like EnqueueRestored it
// persists the message verbatim, so DeliveryCount survives.
func (q *Queue) RestoreUnacked(msg *entity.Message, ackDeadline int64) error {
	if q.config.Type != "fair" {
		msg.Group = "default"
	}

	if err := q.store.RestoreMessage(q.config.Name, msg); err != nil {
		return err
	}

	// Restoring over existing state (a follower installing a snapshot): the
	// message may already be in flight or ready here.
	if q.ackQueue.Get("default", msg.ID) != nil {
		q.ackQueue.UpdatePriority("default", msg.ID, ackDeadline)
		return nil
	}
	if q.queue.Get(msg.Group, msg.ID) != nil {
		q.queue.Delete(msg.Group, msg.ID)
	}

	q.ackQueue.Enqueue(
		"default",
		&memory.Item{ID: msg.ID, Priority: ackDeadline, Group: msg.Group},
	)
	q.queue.MarkUnacked(msg.Group)

	if q.cfg.Prometheus.Enabled {
		q.updatePrometheusQueueSizes()
	}

	return nil
}
