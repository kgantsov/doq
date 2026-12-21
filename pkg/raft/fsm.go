package raft

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/kgantsov/doq/pkg/config"
	"github.com/kgantsov/doq/pkg/entity"
	pb "github.com/kgantsov/doq/pkg/proto"
	"github.com/kgantsov/doq/pkg/queue"
	"github.com/kgantsov/doq/pkg/storage"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/dgraph-io/badger/v4"
)

type FSM struct {
	NodeID       string
	queueManager *queue.QueueManager
	db           *badger.DB
	config       *config.Config

	leaderConfig *LeaderConfig

	mu sync.Mutex
}

type FSMResponse struct {
	QueueName     string
	ID            uint64
	Group         string
	Priority      int64
	Content       string
	Metadata      map[string]string
	DeliveryCount uint32
	AlreadyExists bool
	error         error
}

func (f *FSM) Apply(raftLog *raft.Log) interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	var c pb.RaftCommand
	if err := proto.Unmarshal(raftLog.Data, &c); err != nil {
		log.Error().Str("component", "fsm").Err(err).Msg("Failed to unmarshal raft command")
		return &FSMResponse{error: err}
	}

	// The leader stamps AppendedAt when it appends the entry, and followers and
	// log replays see the same value, so it is the FSM's only clock. Entries
	// appended before raft recorded it (hashicorp/raft < v1.3) have it zero;
	// those fall back to the local clock, which is no worse than before.
	now := raftLog.AppendedAt
	if now.IsZero() {
		now = time.Now()
	}

	switch command := c.Cmd.(type) {
	case *pb.RaftCommand_LeaderConfigChange:
		return f.applyLeaderConfigChange(command)
	case *pb.RaftCommand_Enqueue:
		return f.applyEnqueue(command)
	case *pb.RaftCommand_Dequeue:
		return f.applyDequeue(command, raftLog.Index, now)
	case *pb.RaftCommand_Get:
		return f.applyGet(command)
	case *pb.RaftCommand_Delete:
		return f.applyDelete(command)
	case *pb.RaftCommand_Ack:
		return f.applyAck(command)
	case *pb.RaftCommand_Nack:
		return f.applyNack(command)
	case *pb.RaftCommand_Touch:
		return f.applyTouch(command, now)
	case *pb.RaftCommand_AckTimeout:
		return f.applyAckTimeout(command)
	case *pb.RaftCommand_UpdatePriority:
		return f.applyUpdatePriority(command)
	case *pb.RaftCommand_CreateQueue:
		return f.applyCreateQueue(command)
	case *pb.RaftCommand_UpdateQueue:
		return f.applyUpdateQueue(command, c.RecomputeWeights)
	case *pb.RaftCommand_DeleteQueue:
		return f.applyDeleteQueue(command)
	default:
		return fmt.Errorf("unknown command: %s", c.Cmd)
	}
}

func (f *FSM) applyLeaderConfigChange(payload *pb.RaftCommand_LeaderConfigChange) interface{} {
	log.Info().
		Str("component", "fsm").
		Msgf(
			"Leader config change: %s at %s (gRPC: %s) (HTTP: %s)",
			payload.LeaderConfigChange.NodeId,
			payload.LeaderConfigChange.RaftAddr,
			payload.LeaderConfigChange.GrpcAddr,
			payload.LeaderConfigChange.HttpAddr,
		)

	f.leaderConfig.Set(
		payload.LeaderConfigChange.NodeId,
		payload.LeaderConfigChange.RaftAddr,
		payload.LeaderConfigChange.GrpcAddr,
		payload.LeaderConfigChange.HttpAddr,
	)
	return nil
}

func (f *FSM) applyEnqueue(payload *pb.RaftCommand_Enqueue) *FSMResponse {
	queue, err := f.queueManager.GetQueue(payload.Enqueue.QueueName)
	if err != nil {
		log.Error().
			Err(err).
			Str("component", "fsm").
			Msgf("Failed to get a queue: %s", payload.Enqueue.QueueName)
		return &FSMResponse{
			QueueName: payload.Enqueue.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Enqueue.QueueName, err),
		}
	}

	msg, err := queue.Enqueue(
		payload.Enqueue.Id,
		payload.Enqueue.Group,
		payload.Enqueue.Priority,
		payload.Enqueue.Content,
		payload.Enqueue.Metadata,
	)

	log.Debug().Str("component", "fsm").Msgf("Node %s Enqueued a message: %+v %v", f.NodeID, msg, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to enqueue a message to a queue: %s", payload.Enqueue.QueueName)
		return &FSMResponse{
			QueueName: payload.Enqueue.QueueName,
			error: fmt.Errorf(
				"enqueue message to queue %q: %w", payload.Enqueue.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName:     payload.Enqueue.QueueName,
		ID:            msg.ID,
		Group:         msg.Group,
		Priority:      msg.Priority,
		Content:       msg.Content,
		Metadata:      msg.Metadata,
		DeliveryCount: msg.DeliveryCount,
		AlreadyExists: msg.AlreadyExists,
		error:         nil,
	}
}

func (f *FSM) applyDequeue(payload *pb.RaftCommand_Dequeue, index uint64, now time.Time) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Dequeue.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Dequeue.QueueName)
		return &FSMResponse{
			QueueName: payload.Dequeue.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Dequeue.QueueName, err),
		}
	}

	// The log index seeds the weighted fair queue's random pick, so every
	// replica, and every replay of this entry, dequeues the same message.
	msg, err := q.Dequeue(payload.Dequeue.Ack, index, now)

	log.Debug().Str("component", "fsm").Msgf("Node %s Dequeued a message: %+v %v", f.NodeID, msg, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to dequeue a message from a queue: %s", payload.Dequeue.QueueName)
		return &FSMResponse{
			QueueName: payload.Dequeue.QueueName,
			error: fmt.Errorf(
				"dequeue message from queue %q: %w", payload.Dequeue.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName:     payload.Dequeue.QueueName,
		ID:            msg.ID,
		Group:         msg.Group,
		Priority:      msg.Priority,
		Content:       msg.Content,
		Metadata:      msg.Metadata,
		DeliveryCount: msg.DeliveryCount,
		error:         nil,
	}
}

func (f *FSM) applyGet(payload *pb.RaftCommand_Get) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Get.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Get.QueueName)
		return &FSMResponse{
			QueueName: payload.Get.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Get.QueueName, err),
		}
	}

	msg, err := q.Get(payload.Get.Id)

	log.Debug().Str("component", "fsm").Msgf("Node %s got a message: %+v %v", f.NodeID, msg, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a message from a queue: %s", payload.Get.QueueName)
		return &FSMResponse{
			QueueName: payload.Get.QueueName,
			error: fmt.Errorf(
				"get message from queue %q: %w", payload.Get.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName:     payload.Get.QueueName,
		ID:            msg.ID,
		Group:         msg.Group,
		Priority:      msg.Priority,
		Content:       msg.Content,
		Metadata:      msg.Metadata,
		DeliveryCount: msg.DeliveryCount,
		error:         nil,
	}
}

func (f *FSM) applyDelete(payload *pb.RaftCommand_Delete) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Delete.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Delete.QueueName)
		return &FSMResponse{
			QueueName: payload.Delete.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Delete.QueueName, err),
		}
	}

	err = q.Delete(payload.Delete.Id)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to delete a message from a queue: %s", payload.Delete.QueueName)
		return &FSMResponse{
			QueueName: payload.Delete.QueueName,
			error: fmt.Errorf(
				"delete message from queue %q: %w", payload.Delete.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.Delete.QueueName,
		ID:        payload.Delete.Id,
		error:     nil,
	}
}

func (f *FSM) applyAck(payload *pb.RaftCommand_Ack) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Ack.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Ack.QueueName)
		return &FSMResponse{
			QueueName: payload.Ack.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Ack.QueueName, err),
		}
	}

	err = q.Ack(payload.Ack.Id)

	log.Debug().Str("component", "fsm").Msgf("Node %s Acked a message: %v", f.NodeID, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to ack a message from a queue: %s", payload.Ack.QueueName)
		return &FSMResponse{
			QueueName: payload.Ack.QueueName,
			error: fmt.Errorf(
				"ack message in queue %q: %w", payload.Ack.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.Ack.QueueName,
		ID:        payload.Ack.Id,
		error:     nil,
	}
}

func (f *FSM) applyAckTimeout(payload *pb.RaftCommand_AckTimeout) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.AckTimeout.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.AckTimeout.QueueName)
		return &FSMResponse{
			QueueName: payload.AckTimeout.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.AckTimeout.QueueName, err),
		}
	}

	err = q.AckTimeout(payload.AckTimeout.Id)

	log.Debug().Str("component", "fsm").Msgf("Node %s Expired ack of a message: %v", f.NodeID, err)

	if err != nil {
		// Not found is expected when an Ack or Nack for the same message was
		// committed before this command.
		log.Debug().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to expire ack of a message from a queue: %s", payload.AckTimeout.QueueName)
		return &FSMResponse{
			QueueName: payload.AckTimeout.QueueName,
			error: fmt.Errorf(
				"expire ack of message in queue %q: %w", payload.AckTimeout.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.AckTimeout.QueueName,
		ID:        payload.AckTimeout.Id,
		error:     nil,
	}
}

func (f *FSM) applyNack(payload *pb.RaftCommand_Nack) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Nack.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Nack.QueueName)
		return &FSMResponse{
			QueueName: payload.Nack.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Nack.QueueName, err),
		}
	}

	err = q.Nack(payload.Nack.Id, payload.Nack.Priority, payload.Nack.Metadata)

	log.Debug().Str("component", "fsm").Msgf("Node %s Nacked a message: %v", f.NodeID, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to nack a message from a queue: %s", payload.Nack.QueueName)
		return &FSMResponse{
			QueueName: payload.Nack.QueueName,
			error: fmt.Errorf(
				"nack message in queue %q: %w", payload.Nack.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.Nack.QueueName,
		ID:        payload.Nack.Id,
		Metadata:  payload.Nack.Metadata,
		error:     nil,
	}
}

func (f *FSM) applyTouch(payload *pb.RaftCommand_Touch, now time.Time) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.Touch.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.Touch.QueueName)
		return &FSMResponse{
			QueueName: payload.Touch.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.Touch.QueueName, err),
		}
	}

	err = q.Touch(payload.Touch.Id, now)

	log.Debug().Str("component", "fsm").Msgf("Node %s Touched a message: %v", f.NodeID, err)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to touch a message from a queue: %s", payload.Touch.QueueName)
		return &FSMResponse{
			QueueName: payload.Touch.QueueName,
			error: fmt.Errorf(
				"touch message in queue %q: %w", payload.Touch.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.Touch.QueueName,
		ID:        payload.Touch.Id,
		error:     nil,
	}
}

func (f *FSM) applyUpdatePriority(payload *pb.RaftCommand_UpdatePriority) *FSMResponse {
	q, err := f.queueManager.GetQueue(payload.UpdatePriority.QueueName)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to get a queue: %s", payload.UpdatePriority.QueueName)
		return &FSMResponse{
			QueueName: payload.UpdatePriority.QueueName,
			error:     fmt.Errorf("queue %q: %w", payload.UpdatePriority.QueueName, err),
		}
	}

	err = q.UpdatePriority(payload.UpdatePriority.Id, payload.UpdatePriority.Priority)

	log.Debug().Str("component", "fsm").Msgf(
		"Node %s Updated priority for a message: %d %d %v",
		f.NodeID,
		payload.UpdatePriority.Id,
		payload.UpdatePriority.Priority,
		err,
	)

	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf(
				"Failed to update priority for a message in queue: %s",
				payload.UpdatePriority.QueueName,
			)
		return &FSMResponse{
			QueueName: payload.UpdatePriority.QueueName,
			error: fmt.Errorf(
				"update priority for message in queue %q: %w", payload.UpdatePriority.QueueName, err,
			),
		}
	}

	return &FSMResponse{
		QueueName: payload.UpdatePriority.QueueName,
		ID:        payload.UpdatePriority.Id,
		Priority:  payload.UpdatePriority.Priority,
		Content:   "",
		error:     nil,
	}
}

func (f *FSM) applyCreateQueue(payload *pb.RaftCommand_CreateQueue) *FSMResponse {
	log.Info().
		Str("component", "fsm").
		Msgf(
			"Creating queue: %s %d %s %d",
			payload.CreateQueue.Name,
			payload.CreateQueue.Settings.AckTimeout,
			payload.CreateQueue.Settings.Strategy.String(),
			payload.CreateQueue.Settings.DeliveryLimit,
		)
	_, err := f.queueManager.CreateQueue(
		payload.CreateQueue.Type,
		payload.CreateQueue.Name,
		entity.QueueSettings{
			Strategy:      payload.CreateQueue.Settings.Strategy.String(),
			MaxUnacked:    int(payload.CreateQueue.Settings.MaxUnacked),
			AckTimeout:    payload.CreateQueue.Settings.AckTimeout,
			DeliveryLimit: payload.CreateQueue.Settings.DeliveryLimit,
		},
	)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to create a queue: %s", payload.CreateQueue.Name)
		return &FSMResponse{
			QueueName: payload.CreateQueue.Name,
			error:     fmt.Errorf("create queue %q: %w", payload.CreateQueue.Name, err),
		}
	}

	log.Debug().
		Str("component", "fsm").
		Msgf("Node %s Created a queue: %s", f.NodeID, payload.CreateQueue.Name)
	return &FSMResponse{
		QueueName: payload.CreateQueue.Name,
		error:     nil,
	}
}

func (f *FSM) applyUpdateQueue(
	payload *pb.RaftCommand_UpdateQueue, recomputeWeights bool,
) *FSMResponse {
	log.Info().
		Str("component", "fsm").
		Msgf(
			"Updating queue: %s %d %s",
			payload.UpdateQueue.Name,
			payload.UpdateQueue.Settings.AckTimeout,
			payload.UpdateQueue.Settings.Strategy.String(),
		)
	err := f.queueManager.UpdateQueue(
		payload.UpdateQueue.Name,
		entity.QueueSettings{
			Strategy:      payload.UpdateQueue.Settings.Strategy.String(),
			MaxUnacked:    int(payload.UpdateQueue.Settings.MaxUnacked),
			AckTimeout:    payload.UpdateQueue.Settings.AckTimeout,
			DeliveryLimit: payload.UpdateQueue.Settings.DeliveryLimit,
		},
		recomputeWeights,
	)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to update a queue: %s", payload.UpdateQueue.Name)
		return &FSMResponse{
			QueueName: payload.UpdateQueue.Name,
			error:     fmt.Errorf("update queue %q: %w", payload.UpdateQueue.Name, err),
		}
	}

	log.Debug().
		Str("component", "fsm").
		Msgf("Node %s Updated a queue: %s", f.NodeID, payload.UpdateQueue.Name)

	return &FSMResponse{
		QueueName: payload.UpdateQueue.Name,
		error:     nil,
	}
}

func (f *FSM) applyDeleteQueue(payload *pb.RaftCommand_DeleteQueue) *FSMResponse {
	err := f.queueManager.DeleteQueue(payload.DeleteQueue.Name)
	if err != nil {
		log.Error().
			Str("component", "fsm").
			Err(err).
			Msgf("Failed to delete a queue: %s", payload.DeleteQueue.Name)
		return &FSMResponse{
			QueueName: payload.DeleteQueue.Name,
			error:     fmt.Errorf("delete queue %q: %w", payload.DeleteQueue.Name, err),
		}
	}

	log.Debug().
		Str("component", "fsm").
		Msgf("Node %s Deleted a queue: %s", f.NodeID, payload.DeleteQueue.Name)

	return &FSMResponse{
		QueueName: payload.DeleteQueue.Name,
		error:     nil,
	}
}

func (f *FSM) Snapshot() (raft.FSMSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	log.Info().Str("component", "fsm").Msgf("Node %s Snapshot() called", f.NodeID)

	// Create a read-only transaction that captures DB state as of now.
	// This transaction will provide a consistent view even while writes continue.
	txn := f.db.NewTransaction(false)

	// Unacked messages and round-robin scheduling state live only in memory.
	// Capture them here, under the FSM lock and at the same point as the
	// transaction, so a restored replica matches the others exactly.
	queueStates := f.queueManager.CaptureSnapshotState()

	return &FSMSnapshot{
		NodeID:       f.NodeID,
		queueManager: f.queueManager,
		leaderConfig: f.leaderConfig,
		txn:          txn,
		queueStates:  queueStates,
	}, nil
}

func (f *FSM) Restore(rc io.ReadCloser) error {
	log.Info().Str("component", "fsm").Msgf("=====> Restoring snapshot <=====")

	defer rc.Close()

	f.mu.Lock()
	defer f.mu.Unlock()

	// The snapshot replaces the FSM's state rather than adding to it. A
	// running follower that fell too far behind for the leader to send it the
	// log installs a snapshot over the state it already has; anything not in
	// the snapshot must go, or it would be served, and written into this
	// node's next snapshot.
	if err := f.queueManager.Reset(); err != nil {
		return fmt.Errorf("clear state before restoring the snapshot: %w", err)
	}

	linesTotal := 0
	linesRestored := 0
	queuesTotal := 0

	var q *queue.Queue
	// Ack deadlines of the current queue's unacked messages, keyed by message
	// ID. The snapshot writes them before the queue's messages.
	var unacked map[uint64]int64

	for {
		item, err := storage.ReadSnapshotItem(rc)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		linesTotal++

		switch v := item.Item.(type) {
		case *pb.SnapshotItem_LeaderConfiguration:
			log.Debug().
				Str("component", "fsm").
				Str("node_id", v.LeaderConfiguration.NodeId).
				Str("raft_addr", v.LeaderConfiguration.RaftAddr).
				Str("grpc_addr", v.LeaderConfiguration.GrpcAddr).
				Msg("Restoring leader configuration")

			err := f.leaderConfig.Set(
				v.LeaderConfiguration.NodeId,
				v.LeaderConfiguration.RaftAddr,
				v.LeaderConfiguration.GrpcAddr,
				v.LeaderConfiguration.HttpAddr,
			)
			if err != nil {
				log.Error().
					Str("component", "fsm").
					Err(err).
					Msg("Failed to restore leader configuration")
				continue
			}
		case *pb.SnapshotItem_Queue:
			log.Debug().Str("component", "fsm").Msgf("Restoring queue: %s", v.Queue.Name)
			unacked = make(map[uint64]int64)
			q, err = f.queueManager.CreateQueue(v.Queue.Type, v.Queue.Name, entity.QueueSettings{
				Strategy:      v.Queue.Settings.Strategy.String(),
				MaxUnacked:    int(v.Queue.Settings.MaxUnacked),
				AckTimeout:    v.Queue.Settings.AckTimeout,
				DeliveryLimit: v.Queue.Settings.DeliveryLimit,
			})
			if err != nil {
				log.Warn().Str("component", "fsm").Msgf("Failed to create a queue: %v", err)
				continue
			}
			queuesTotal++
		case *pb.SnapshotItem_UnackedMessage:
			unacked[v.UnackedMessage.Id] = v.UnackedMessage.AckDeadline
		case *pb.SnapshotItem_RoundRobinState:
			if q != nil {
				q.RestoreRoundRobinState(v.RoundRobinState)
			}
		case *pb.SnapshotItem_Message:
			log.Debug().
				Str("component", "fsm").
				Msgf(
					"Restoring message: %d %s %d",
					v.Message.Id,
					v.Message.Group,
					v.Message.Priority,
				)
			// Restore through the message-shaped paths, not Queue.Enqueue: they
			// persist the message verbatim, so DeliveryCount survives instead of
			// resetting and handing a poison message a fresh delivery budget.
			msg := &entity.Message{
				ID:            v.Message.Id,
				Group:         v.Message.Group,
				Priority:      v.Message.Priority,
				Content:       v.Message.Content,
				Metadata:      v.Message.Metadata,
				DeliveryCount: v.Message.DeliveryCount,
			}
			if deadline, ok := unacked[v.Message.Id]; ok {
				q.RestoreUnacked(msg, deadline)
				continue
			}
			q.EnqueueRestored(msg)
		default:
			return fmt.Errorf("unknown item in snapshot")
		}
		linesRestored++
	}

	log.Warn().Str("component", "fsm").Msgf("Restored %d out of %d lines", linesRestored, linesTotal)

	return nil
}

type FSMSnapshot struct {
	NodeID       string
	queueManager *queue.QueueManager
	leaderConfig *LeaderConfig
	txn          *badger.Txn
	queueStates  map[string]*queue.SnapshotState
}

func (f *FSMSnapshot) Persist(sink raft.SnapshotSink) error {
	log.Warn().Str("component", "fsm").Msg("Persisting snapshot")
	defer log.Warn().Str("component", "fsm").Msg("Persisted snapshot")

	snapshotItem := &pb.SnapshotItem{
		Item: &pb.SnapshotItem_LeaderConfiguration{
			LeaderConfiguration: &pb.LeaderConfiguration{
				NodeId:   f.leaderConfig.Id,
				RaftAddr: f.leaderConfig.RaftAddr,
				GrpcAddr: f.leaderConfig.GrpcAddr,
				HttpAddr: f.leaderConfig.HttpAddr,
			},
		},
	}

	if err := storage.WriteSnapshotItem(sink, snapshotItem); err != nil {
		return fmt.Errorf("failed to write message snapshot item: %v", err)
	}

	if err := f.queueManager.PersistSnapshot(sink, f.txn, f.queueStates); err != nil {
		log.Debug().Str("component", "fsm").Msg("Error copying logs to sink")
		sink.Cancel()
		return err
	}

	return nil
}

func (f *FSMSnapshot) Release() {
	f.txn.Discard()
}
