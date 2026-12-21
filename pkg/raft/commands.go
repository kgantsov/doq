package raft

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/hashicorp/raft"
	pb "github.com/kgantsov/doq/pkg/proto"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/kgantsov/doq/pkg/entity"
	"github.com/kgantsov/doq/pkg/errors"
	"github.com/kgantsov/doq/pkg/queue"
)

func (n *Node) NotifyLeaderConfiguration() error {
	log.Info().
		Str("component", "commands").
		Msgf("Notifying leader configuration: NodeID=%s, RaftAddr=%s, GrpcAddr=%s HTTP=%s",
			n.cfg.Cluster.NodeID,
			n.cfg.Raft.Address,
			n.cfg.Grpc.Address,
			n.cfg.Http.Port,
		)

	host, _, err := net.SplitHostPort(n.cfg.Grpc.Address)
	if err != nil {
		log.Error().Str("component", "commands").Msgf("Failed to split HTTP address: %v", err)
		return err
	}

	cmd := &pb.RaftCommand{
		Cmd: &pb.RaftCommand_LeaderConfigChange{
			LeaderConfigChange: &pb.LeaderConfigChange{
				NodeId:   n.cfg.Cluster.NodeID,
				RaftAddr: n.cfg.Raft.Address,
				GrpcAddr: n.cfg.Grpc.Address,
				HttpAddr: fmt.Sprintf("%s:%s", host, n.cfg.Http.Port),
			},
		},
	}

	data, err := proto.Marshal(cmd)
	if err != nil {
		log.Error().
			Str("component", "commands").
			Msgf("Failed to marshal leader config change command: %v", err)
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)

	if f.Error() != nil {
		log.Error().
			Str("component", "commands").
			Msgf("Failed to apply leader config change command: %v", f.Error())
		return f.Error()
	}

	return nil
}

// leaderGrpcAddr returns the gRPC address to proxy this request to, or
// ErrNoRaftLeader if none is usable. leaderConfig is only ever updated by a
// LeaderConfigChange command committed through Raft, which requires quorum.
// So a node that was leader and then lost quorum keeps its own address
// cached indefinitely: proxying to it would just send the request back to
// this same non-leader node, recursing forever. Treat that stale
// self-address, same as an empty one, as "no leader known".
func (n *Node) leaderGrpcAddr() (string, error) {
	addr := n.leaderConfig.GetLeaderGrpcAddress()
	if addr == "" || n.leaderConfig.Id == n.cfg.Cluster.NodeID {
		return "", errors.ErrNoRaftLeader
	}
	return addr, nil
}

// proxyContext returns a bounded context for a leader-proxy RPC, so a
// request forwarded to another node can't hang past the same deadline a
// local Raft Apply would be held to.
func (n *Node) proxyContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
}

func (n *Node) Enqueue(
	queueName string, id uint64, group string, priority int64, content string, metadata map[string]string,
) (*entity.Message, error) {
	req := &pb.EnqueueRequest{
		Id:        id,
		Group:     group,
		Priority:  priority,
		Content:   content,
		Metadata:  metadata,
		QueueName: queueName,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return nil, err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		msg, err := n.proxy.Enqueue(ctx, leaderGrpcAddr, req)
		if err != nil {
			return nil, err
		}
		return &entity.Message{
			ID:            msg.Id,
			Group:         msg.Group,
			Priority:      msg.Priority,
			Content:       msg.Content,
			Metadata:      msg.Metadata,
			DeliveryCount: msg.DeliveryCount,
			AlreadyExists: msg.AlreadyExists,
		}, nil
	}

	if id == 0 {
		req.Id = uint64(n.GenerateID())
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Enqueue{Enqueue: req}}

	data, err := proto.Marshal(cmd)
	if err != nil {
		return nil, err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return nil, f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return nil, r.error
	}

	return &entity.Message{
		ID:            r.ID,
		Group:         r.Group,
		Priority:      r.Priority,
		Content:       r.Content,
		Metadata:      r.Metadata,
		DeliveryCount: r.DeliveryCount,
		AlreadyExists: r.AlreadyExists,
	}, nil
}

// PeekReady reports, from this node's local replica, whether a message is ready
// to be dequeued right now and — when it is not and readiness is time-based —
// how long until it matures. It is a read-only operation and never touches Raft.
// Returns (false, 0) when the queue is not present locally.
func (n *Node) PeekReady(queueName string) (bool, time.Duration) {
	q, err := n.QueueManager.GetQueue(queueName)
	if err != nil {
		return false, 0
	}
	return q.PeekReady()
}

func (n *Node) Dequeue(QueueName string, ack bool) (*entity.Message, error) {
	// Fast read-only guard: if our local replica has no message ready to be
	// delivered right now, return empty instead of replicating a no-op Dequeue
	// through Raft (or proxying to the leader). This keeps idle streaming
	// consumers — and delayed messages waiting out their delay — from growing
	// the Raft log. A slightly stale follower self-corrects within one poll
	// interval via the enqueue notification or the streaming timeout.
	if q, err := n.QueueManager.GetQueue(QueueName); err == nil {
		if ready, _ := q.PeekReady(); !ready {
			return nil, errors.ErrEmptyQueue
		}
	}

	req := &pb.DequeueRequest{
		QueueName: QueueName,
		Ack:       ack,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return nil, err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		msg, err := n.proxy.Dequeue(ctx, leaderGrpcAddr, req)
		if err != nil {
			return nil, err
		}

		return &entity.Message{
			ID:            msg.Id,
			Group:         msg.Group,
			Priority:      msg.Priority,
			Content:       msg.Content,
			Metadata:      msg.Metadata,
			DeliveryCount: msg.DeliveryCount,
		}, nil
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Dequeue{Dequeue: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return nil, err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return nil, f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return nil, r.error
	}

	return &entity.Message{
		ID:            r.ID,
		Group:         r.Group,
		Priority:      r.Priority,
		Content:       r.Content,
		Metadata:      r.Metadata,
		DeliveryCount: r.DeliveryCount,
	}, nil
}

// NotifyChan returns a channel that is closed when a message next becomes
// available on this node's local replica of the queue. Enqueue is applied by
// the FSM on every node, so this fires on followers too — letting a streaming
// consumer wake the instant a producer enqueues (via any node or transport)
// instead of waiting out a fixed poll interval. Returns nil when the queue is
// not present locally; callers must pair it with a timeout fallback.
func (n *Node) NotifyChan(queueName string) <-chan struct{} {
	q, err := n.QueueManager.GetQueue(queueName)
	if err != nil {
		return nil
	}
	return q.NotifyChan()
}

func (n *Node) Get(QueueName string, id uint64) (*entity.Message, error) {
	req := &pb.GetRequest{
		QueueName: QueueName,
		Id:        id,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return nil, err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		msg, err := n.proxy.Get(ctx, leaderGrpcAddr, req)
		if err != nil {
			return nil, err
		}
		return &entity.Message{
			ID:            msg.Id,
			Group:         msg.Group,
			Priority:      msg.Priority,
			Content:       msg.Content,
			Metadata:      msg.Metadata,
			DeliveryCount: msg.DeliveryCount,
		}, nil
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Get{Get: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return nil, err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return nil, f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return nil, r.error
	}

	return &entity.Message{
		ID:            r.ID,
		Group:         r.Group,
		Priority:      r.Priority,
		Content:       r.Content,
		Metadata:      r.Metadata,
		DeliveryCount: r.DeliveryCount,
	}, nil
}

func (n *Node) Delete(QueueName string, id uint64) error {
	req := &pb.DeleteRequest{
		QueueName: QueueName,
		Id:        id,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.Delete(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Delete{Delete: req}}

	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) Ack(QueueName string, id uint64) error {
	req := &pb.AckRequest{
		QueueName: QueueName,
		Id:        id,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.Ack(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Ack{Ack: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) Nack(QueueName string, id uint64, priority int64, metadata map[string]string) error {
	req := &pb.NackRequest{
		QueueName: QueueName,
		Id:        id,
		Priority:  priority,
		Metadata:  metadata,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.Nack(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Nack{Nack: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) Touch(QueueName string, id uint64) error {
	req := &pb.TouchRequest{
		QueueName: QueueName,
		Id:        id,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.Touch(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_Touch{Touch: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

// proposeAckTimeout is the queues' ack timeout handler. Only the leader
// replicates the expiry through Raft; followers return ErrNotRaftLeader and keep
// the message unacked until the leader's AckTimeout command reaches them.
func (n *Node) proposeAckTimeout(queueName string, id uint64) error {
	r := n.raftRef.Load()
	if r == nil || r.State() != raft.Leader {
		return errors.ErrNotRaftLeader
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_AckTimeout{AckTimeout: &pb.AckTimeoutRequest{
		QueueName: queueName,
		Id:        id,
	}}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := r.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	// The command is committed, so the message has left the ack queue on every
	// replica even if applying it failed (e.g. its data was already gone).
	if resp := f.Response().(*FSMResponse); resp.error != nil {
		log.Warn().Str("component", "commands").Err(resp.error).Msg("Ack timeout applied with an error")
	}

	return nil
}

func (n *Node) UpdatePriority(queueName string, id uint64, priority int64) error {
	req := &pb.UpdatePriorityRequest{
		QueueName: queueName,
		Id:        id,
		Priority:  priority,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.UpdatePriority(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_UpdatePriority{UpdatePriority: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) GetQueues() []*queue.QueueInfo {
	return n.QueueManager.GetQueues()
}

func (n *Node) GetQueueInfo(queueName string) (*queue.QueueInfo, error) {
	q, err := n.QueueManager.GetQueue(queueName)
	if err != nil {
		return nil, err
	}

	return q.GetStats(), nil
}

func (n *Node) CreateQueue(queueType, queueName string, settings entity.QueueSettings) error {
	req := &pb.CreateQueueRequest{
		Name: queueName,
		Type: queueType,
		Settings: &pb.QueueSettings{
			Strategy: pb.QueueSettings_Strategy(
				pb.QueueSettings_Strategy_value[settings.Strategy],
			),
			MaxUnacked:    uint32(settings.MaxUnacked),
			AckTimeout:    settings.AckTimeout,
			DeliveryLimit: settings.DeliveryLimit,
		},
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.CreateQueue(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_CreateQueue{CreateQueue: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) UpdateQueue(queueName string, settings entity.QueueSettings) error {
	req := &pb.UpdateQueueRequest{
		Name: queueName,
		Settings: &pb.QueueSettings{
			Strategy: pb.QueueSettings_Strategy(
				pb.QueueSettings_Strategy_value[settings.Strategy],
			),
			MaxUnacked:    uint32(settings.MaxUnacked),
			AckTimeout:    settings.AckTimeout,
			DeliveryLimit: settings.DeliveryLimit,
		},
	}
	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.UpdateQueue(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{
		Cmd:              &pb.RaftCommand_UpdateQueue{UpdateQueue: req},
		RecomputeWeights: true,
	}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}

func (n *Node) DeleteQueue(queueName string) error {
	req := &pb.DeleteQueueRequest{
		Name: queueName,
	}

	if n.Raft.State() != raft.Leader {
		leaderGrpcAddr, err := n.leaderGrpcAddr()
		if err != nil {
			return err
		}

		ctx, cancel := n.proxyContext()
		defer cancel()

		_, err = n.proxy.DeleteQueue(ctx, leaderGrpcAddr, req)
		return err
	}

	cmd := &pb.RaftCommand{Cmd: &pb.RaftCommand_DeleteQueue{DeleteQueue: req}}
	data, err := proto.Marshal(cmd)
	if err != nil {
		return err
	}

	f := n.Raft.Apply(data, time.Duration(n.cfg.Raft.ApplyTimeout)*time.Second)
	if f.Error() != nil {
		return f.Error()
	}

	r := f.Response().(*FSMResponse)
	if r.error != nil {
		return r.error
	}

	return nil
}
