package queue

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/kgantsov/doq/pkg/config"
	"github.com/kgantsov/doq/pkg/entity"
	"github.com/kgantsov/doq/pkg/errors"
	"github.com/kgantsov/doq/pkg/metrics"
	"github.com/kgantsov/doq/pkg/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateQueue(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)

	queueName := "test-transcode-queue"
	err = pq.CreateQueue(
		"fair",
		queueName,
		entity.QueueSettings{
			Strategy:   "WEIGHTED",
			MaxUnacked: 75,
			AckTimeout: 3600,
		},
	)
	assert.NoError(t, err)

	q, err := pq.store.LoadQueue(queueName)
	assert.NoError(t, err)
	assert.NotNil(t, q)
	assert.Equal(t, "fair", q.Type)
	assert.Equal(t, queueName, q.Name)
	assert.Equal(t, "WEIGHTED", q.Settings.Strategy)
	assert.Equal(t, 75, q.Settings.MaxUnacked)
	assert.Equal(t, uint32(3600), q.Settings.AckTimeout)

	err = pq.UpdateQueue(
		entity.QueueSettings{
			Strategy:   "ROUND_ROBIN",
			MaxUnacked: 100,
			AckTimeout: 7200,
		},

		true,
	)
	require.Error(t, errors.ErrInvalidQueueSettings, err)

	err = pq.UpdateQueue(
		entity.QueueSettings{
			Strategy:   "WEIGHTED",
			MaxUnacked: 100,
			AckTimeout: 7200,
		},

		true,
	)
	assert.Nil(t, err)

	q, err = pq.store.LoadQueue(queueName)
	assert.NoError(t, err)
	assert.NotNil(t, q)
	assert.Equal(t, "fair", q.Type)
	assert.Equal(t, queueName, q.Name)
	assert.Equal(t, "WEIGHTED", q.Settings.Strategy)
	assert.Equal(t, 100, q.Settings.MaxUnacked)
	assert.Equal(t, uint32(7200), q.Settings.AckTimeout)
}

func TestQueue(t *testing.T) {
	tests := []struct {
		name     string
		messages []struct {
			Priority int64
			Content  string
			Metadata map[string]string
		}
		expected []string
	}{
		{
			name: "First test",
			messages: []struct {
				Priority int64
				Content  string
				Metadata map[string]string
			}{
				{Priority: 10, Content: "test 1", Metadata: map[string]string{"retry": "0"}},
				{Priority: 50, Content: "test 2", Metadata: map[string]string{"retry": "0"}},
				{Priority: 20, Content: "test 3", Metadata: map[string]string{"retry": "0"}},
				{Priority: 70, Content: "test 4", Metadata: map[string]string{"retry": "0"}},
				{Priority: 100, Content: "test 5", Metadata: map[string]string{"retry": "0"}},
				{Priority: 7, Content: "test 6", Metadata: map[string]string{"retry": "0"}},
				{Priority: 4, Content: "test 7", Metadata: map[string]string{"retry": "0"}},
				{Priority: 2, Content: "test 8", Metadata: map[string]string{"retry": "0"}},
				{Priority: 5, Content: "test 9", Metadata: map[string]string{"retry": "0"}},
			},
			expected: []string{"test 8", "test 7", "test 9", "test 6", "test 1", "test 3", "test 2", "test 4", "test 5"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir, _ := os.MkdirTemp("", "db*")
			defer os.RemoveAll(tmpDir)
			opts := badger.DefaultOptions(tmpDir)
			db, err := badger.Open(opts)
			if err != nil {
				log.Fatal().Msg(err.Error())
			}

			pq := NewQueue(
				storage.NewBadgerStore(db),
				&config.Config{Queue: config.QueueConfig{
					AcknowledgementCheckInterval: 1,
					QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
				}},
				nil,
			)
			err = pq.CreateQueue(
				"delayed",
				"test_queue",
				entity.QueueSettings{
					AckTimeout: 1,
				},
			)
			assert.Error(t, err)

			err = pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})
			assert.Nil(t, err)

			for i, m := range tt.messages {
				pq.Enqueue(uint64(i+1), "default", m.Priority, m.Content, m.Metadata)
				assert.Equal(t, i+1, pq.Len())
			}
			assert.Equal(t, len(tt.messages), pq.Len())

			for i := 0; i < len(tt.messages); i++ {
				m, err := pq.Dequeue(true, 0, time.Now())
				assert.Nil(t, err)

				assert.Equal(t, len(tt.messages)-(i+1), pq.Len())

				assert.Equal(t, tt.expected[i], m.Content)
			}

			db.Close()
		})
	}
}

func TestQueueEmptyQueue(t *testing.T) {
	dirname, err := os.MkdirTemp("", "store")
	require.NoError(t, err)

	opts := badger.DefaultOptions(dirname)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue_stored", entity.QueueSettings{})

	m, err := pq.Dequeue(true, 0, time.Now())
	assert.EqualError(t, err, errors.ErrEmptyQueue.Error())
	assert.Nil(t, m)
}

func TestQueueLoad(t *testing.T) {
	dirname, err := os.MkdirTemp("", "store")
	require.NoError(t, err)

	opts := badger.DefaultOptions(dirname)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	err = pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})
	assert.Nil(t, err)
	assert.Equal(t, "delayed", pq.config.Type)
	assert.Equal(t, "test_queue", pq.config.Name)

	pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	pq.Enqueue(2, "default", 5, "test 2", map[string]string{"retry": "0"})
	pq.Enqueue(3, "default", 8, "test 3", map[string]string{"retry": "0"})
	pq.Enqueue(4, "default", 1, "test 4", map[string]string{"retry": "0"})

	pq1 := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	err = pq1.Load("test_queue")
	assert.Nil(t, err)
	assert.Equal(t, "delayed", pq1.config.Type)
	assert.Equal(t, "test_queue", pq1.config.Name)
}

func TestQueueDeleteQueue(t *testing.T) {
	dirname, err := os.MkdirTemp("", "store")
	require.NoError(t, err)

	opts := badger.DefaultOptions(dirname)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	err = pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})
	assert.Nil(t, err)
	assert.Equal(t, "delayed", pq.config.Type)
	assert.Equal(t, "test_queue", pq.config.Name)

	pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	pq.Enqueue(2, "default", 5, "test 2", map[string]string{"retry": "0"})
	pq.Enqueue(3, "default", 8, "test 3", map[string]string{"retry": "0"})
	pq.Enqueue(4, "default", 1, "test 4", map[string]string{"retry": "0"})

	err = pq.DeleteQueue()
	assert.Nil(t, err)
}

func TestQueueDelete(t *testing.T) {
	dirname, err := os.MkdirTemp("", "store")
	require.NoError(t, err)

	opts := badger.DefaultOptions(dirname)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	err = pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})
	assert.Nil(t, err)
	assert.Equal(t, "delayed", pq.config.Type)
	assert.Equal(t, "test_queue", pq.config.Name)

	pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	pq.Enqueue(2, "default", 5, "test 2", map[string]string{"retry": "0"})
	pq.Enqueue(3, "default", 8, "test 3", map[string]string{"retry": "0"})
	pq.Enqueue(4, "default", 1, "test 4", map[string]string{"retry": "0"})

	err = pq.Delete(2)
	assert.Nil(t, err)

	m, err := pq.Get(2)
	assert.Nil(t, m)
	assert.EqualError(t, err, errors.ErrMessageNotFound.Error())
}

func TestQueueChangePriority(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})

	m1, err := pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "1"})
	assert.Nil(t, err)

	m1, err = pq.Get(m1.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)
	assert.Equal(t, int64(10), m1.Priority)
	assert.Equal(t, "1", m1.Metadata["retry"])

	m2, err := pq.Enqueue(2, "default", 20, "test 2", map[string]string{"retry": "2"})
	assert.Nil(t, err)

	m2, err = pq.Get(m2.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m2.Content)
	assert.Equal(t, int64(20), m2.Priority)
	assert.Equal(t, "2", m2.Metadata["retry"])

	m3, err := pq.Enqueue(3, "default", 30, "test 3", map[string]string{"retry": "0"})
	assert.Nil(t, err)

	m3, err = pq.Get(m3.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)
	assert.Equal(t, int64(30), m3.Priority)
	assert.Equal(t, "0", m3.Metadata["retry"])

	m4, err := pq.Enqueue(4, "default", 40, "test 4", map[string]string{"retry": "0"})
	assert.Nil(t, err)

	m4, err = pq.Get(m4.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)
	assert.Equal(t, int64(40), m4.Priority)

	m5, err := pq.Enqueue(5, "default", 50, "test 5", map[string]string{"retry": "0"})
	assert.Nil(t, err)

	m5, err = pq.Get(m5.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 5", m5.Content)
	assert.Equal(t, int64(50), m5.Priority)

	err = pq.UpdatePriority(m1.ID, 60)
	assert.Nil(t, err)

	m1, err = pq.Get(m1.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)
	assert.Equal(t, int64(60), m1.Priority)

	err = pq.UpdatePriority(m4.ID, 55)
	assert.Nil(t, err)

	m4, err = pq.Get(m4.ID)
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)
	assert.Equal(t, int64(55), m4.Priority)

	m, err := pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)

	assert.Equal(t, "test 2", m.Content)

	m, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)

	assert.Equal(t, "test 3", m.Content)

	m, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)

	assert.Equal(t, "test 5", m.Content)

	m, err = pq.Dequeue(true, 0, time.Now())

	assert.Nil(t, err)

	assert.Equal(t, "test 4", m.Content)

	m, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)

	assert.Equal(t, "test 1", m.Content)

	db.Close()
}

func TestQueueDelayedMessage(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue_1", entity.QueueSettings{})

	priority := time.Now().UTC().Add(1 * time.Second).Unix()
	m1, err := pq.Enqueue(1, "default", priority, "delayed message 1", map[string]string{})
	assert.Nil(t, err)

	m1, err = pq.Get(m1.ID)
	assert.Nil(t, err)
	assert.Equal(t, "delayed message 1", m1.Content)
	assert.Equal(t, priority, m1.Priority)

	m1, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, m1)
	assert.EqualError(t, err, errors.ErrEmptyQueue.Error())

	time.Sleep(1 * time.Second)

	m1, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "delayed message 1", m1.Content)
	assert.Equal(t, priority, m1.Priority)
}

func TestQueueAck(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})

	m1, err := pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)
	assert.Equal(t, int64(10), m1.Priority)

	m2, err := pq.Enqueue(2, "default", 20, "test 2", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m2.Content)
	assert.Equal(t, int64(20), m2.Priority)

	m3, err := pq.Enqueue(3, "default", 30, "test 3", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)
	assert.Equal(t, int64(30), m3.Priority)

	m4, err := pq.Enqueue(4, "default", 40, "test 4", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)
	assert.Equal(t, int64(40), m4.Priority)

	m1, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)

	m2, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m2.Content)

	m3, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)

	m4, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)

	err = pq.Ack(m1.ID)
	assert.Nil(t, err)

	err = pq.Ack(m2.ID)
	assert.Nil(t, err)

	err = pq.Ack(m3.ID)
	assert.Nil(t, err)

	err = pq.Ack(m4.ID)
	assert.Nil(t, err)

	err = pq.Ack(100)
	assert.EqualError(t, err, errors.ErrMessageNotFound.Error())

	db.Close()
}

func TestQueueNack(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})

	m1, err := pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)
	assert.Equal(t, int64(10), m1.Priority)
	assert.Equal(t, map[string]string{"retry": "0"}, m1.Metadata)

	m2, err := pq.Enqueue(2, "default", 20, "test 2", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m2.Content)
	assert.Equal(t, int64(20), m2.Priority)
	assert.Equal(t, map[string]string{"retry": "0"}, m2.Metadata)

	m3, err := pq.Enqueue(3, "default", 30, "test 3", nil)
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)
	assert.Equal(t, int64(30), m3.Priority)
	assert.Equal(t, map[string]string(nil), m3.Metadata)

	m4, err := pq.Enqueue(4, "default", 40, "test 4", nil)
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)
	assert.Equal(t, int64(40), m4.Priority)
	assert.Equal(t, map[string]string(nil), m4.Metadata)

	m1, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)

	m2, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m2.Content)

	m3, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)

	m4, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)

	err = pq.Nack(m1.ID, 30, map[string]string{"retry": "1"})
	assert.Nil(t, err)

	err = pq.Nack(m2.ID, m2.Priority, map[string]string{"retry": "2"})
	assert.Nil(t, err)

	err = pq.Nack(m3.ID, m3.Priority, nil)
	assert.Nil(t, err)

	err = pq.Nack(m4.ID, m4.Priority, nil)
	assert.Nil(t, err)

	err = pq.Nack(100, 10, nil)
	assert.EqualError(t, err, errors.ErrMessageNotFound.Error())

	m1, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 2", m1.Content)
	assert.Equal(t, map[string]string{"retry": "2"}, m1.Metadata)

	m2, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m2.Content)
	assert.Equal(t, map[string]string{"retry": "1"}, m2.Metadata)

	m3, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 3", m3.Content)
	assert.Equal(t, map[string]string(nil), m3.Metadata)

	m4, err = pq.Dequeue(true, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 4", m4.Content)
	assert.Equal(t, map[string]string(nil), m4.Metadata)

	m4, err = pq.Dequeue(true, 0, time.Now())
	assert.EqualError(t, err, errors.ErrEmptyQueue.Error())
}

// TestQueueNackDoesNotLeakUnacked is a regression test for the fair-queue
// unacked leak: Nack (like ack-timeout re-delivery) returns an in-flight
// message to the queue, and must release the group's unacked slot. Before the
// fix, Nack re-enqueued without releasing the slot, so after MaxUnacked cycles
// the group's weight was pinned to 0, Sample() returned no group, and Dequeue
// started returning ErrEmptyQueue — permanently starving the group even though
// it still held messages ("No group selected" log spam).
func TestQueueNackDoesNotLeakUnacked(t *testing.T) {
	for _, strategy := range []string{"WEIGHTED", "ROUND_ROBIN"} {
		t.Run(strategy, func(t *testing.T) {
			db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
			require.NoError(t, err)
			defer db.Close()

			pq := NewQueue(
				storage.NewBadgerStore(db),
				&config.Config{Queue: config.QueueConfig{
					AcknowledgementCheckInterval: 1,
					QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
				}},
				nil,
			)
			err = pq.CreateQueue("fair", "fair_"+strategy, entity.QueueSettings{
				Strategy:   strategy,
				MaxUnacked: 2,
				AckTimeout: 3600,
			})
			require.NoError(t, err)

			_, err = pq.Enqueue(1, "g1", 10, "msg", nil)
			require.NoError(t, err)

			// Dequeue-without-ack then nack far more times than MaxUnacked. If
			// Nack leaked the unacked counter, cycle number MaxUnacked+1 would
			// fail with ErrEmptyQueue because the group's weight hit 0.
			for i := 0; i < 5; i++ {
				m, err := pq.Dequeue(false, 0, time.Now())
				require.NoErrorf(t, err, "dequeue starved on cycle %d (unacked leaked)", i)
				require.Equal(t, uint64(1), m.ID)

				require.NoError(t, pq.Nack(m.ID, 0, nil))

				// The nacked message is back in the queue and its slot released,
				// so the group must be deliverable again.
				ready, _ := pq.PeekReady()
				require.Truef(t, ready, "group starved after nack on cycle %d (unacked leaked)", i)
			}
		})
	}
}

func TestQueueTouch(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	err = pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{
		AckTimeout: 1800,
	})
	assert.NoError(t, err)

	m1, err := pq.Enqueue(1, "default", 10, "test 1", map[string]string{"retry": "0"})
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)
	assert.Equal(t, int64(10), m1.Priority)

	m1, err = pq.Dequeue(false, 0, time.Now())
	assert.Nil(t, err)
	assert.Equal(t, "test 1", m1.Content)

	item := pq.ackQueue.Get("default", m1.ID)
	assert.NotNil(t, item)
	initialPriority := item.Priority

	time.Sleep(1 * time.Second)
	err = pq.Touch(m1.ID, time.Now())
	assert.NoError(t, err)

	item1 := pq.ackQueue.Get("default", m1.ID)
	assert.NotNil(t, item1)

	assert.Greater(t, item1.Priority, initialPriority)

	db.Close()
}

func BenchmarkQueueEnqueue(b *testing.B) {
	tempFolder, _ := os.MkdirTemp("", "testdir")

	opts := badger.DefaultOptions(tempFolder)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})

	// Pre-fill the queue with items to ensure there’s something to dequeue
	for i := 0; i < b.N; i++ {
		pq.Enqueue(uint64(i), "customer1", 10, "content 1", nil)
	}
}

func BenchmarkQueueDequeue(b *testing.B) {
	tempFolder, _ := os.MkdirTemp("", "testdir")
	opts := badger.DefaultOptions(tempFolder)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{})

	// Pre-fill the queue with items to ensure there’s something to dequeue
	for i := 0; i < b.N; i++ {
		pq.Enqueue(uint64(i), "customer1", 10, "content 1", nil)
	}

	b.ResetTimer() // Reset timer to focus only on Dequeue operation timing

	for i := 0; i < b.N; i++ {
		pq.Dequeue(true, 0, time.Now())
	}
}

func TestFairDequeue(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "db*")
	defer os.RemoveAll(tmpDir)

	opts := badger.DefaultOptions(tmpDir)
	db, err := badger.Open(opts)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)
	pq.CreateQueue(
		"fair",
		"test_queue",
		entity.QueueSettings{
			Strategy:   "weighted",
			MaxUnacked: 11,
			AckTimeout: 300,
		},
	)

	customerMessages := map[string]int{
		"customer-1": 10,
		"customer-2": 5,
		"customer-3": 3,
		"customer-4": 1,
	}

	sent := 1
	for customer, count := range customerMessages {
		for i := 0; i < count; i++ {
			m, err := pq.Enqueue(uint64(sent), customer, 1, fmt.Sprintf("content %d", i), nil)
			assert.Nil(t, err)
			assert.NotNil(t, m)

			sent++
		}
	}

	items := make(map[string]int)

	for _, count := range customerMessages {
		for i := 0; i < count; i++ {
			message, err := pq.Dequeue(false, 0, time.Now())
			if err == nil {
				items[message.Group] += 1
			}
		}
	}

	assert.Equal(t, 10, items["customer-1"])
	assert.Equal(t, 5, items["customer-2"])
	assert.Equal(t, 3, items["customer-3"])
	assert.Equal(t, 1, items["customer-4"])
}

func TestQueueAckTimeoutGoesThroughHandler(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
	require.NoError(t, err)
	defer db.Close()

	pq := NewQueue(
		storage.NewBadgerStore(db),
		&config.Config{Queue: config.QueueConfig{
			AcknowledgementCheckInterval: 1,
			QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
		}},
		nil,
	)

	// Behave like a follower: refuse to apply the expiry.
	var handled []uint64
	pq.ackTimeoutHandler = func(queueName string, id uint64) error {
		assert.Equal(t, "test_queue", queueName)
		handled = append(handled, id)
		return errors.ErrNotRaftLeader
	}

	require.NoError(t, pq.CreateQueue("delayed", "test_queue", entity.QueueSettings{AckTimeout: 60}))
	pq.StopAckQueueMonitoring() // drive expireAcks by hand

	m, err := pq.Enqueue(1, "default", 10, "test 1", nil)
	require.NoError(t, err)

	m, err = pq.Dequeue(false, 0, time.Now())
	require.NoError(t, err)

	// Not expired yet: the handler is not called.
	pq.expireAcks()
	assert.Empty(t, handled)

	pq.ackQueue.UpdatePriority("default", m.ID, time.Now().UTC().Unix()-1)

	// Expired, but the handler refuses: the monitor must not re-queue locally.
	pq.expireAcks()
	assert.Equal(t, []uint64{m.ID}, handled)
	stats := pq.GetStats()
	assert.Equal(t, int64(0), stats.Ready)
	assert.Equal(t, int64(1), stats.Unacked)

	// Applying the replicated command moves it back to ready.
	require.NoError(t, pq.AckTimeout(m.ID))
	stats = pq.GetStats()
	assert.Equal(t, int64(1), stats.Ready)
	assert.Equal(t, int64(0), stats.Unacked)

	// A second expiry of the same message (e.g. an Ack was committed first) is
	// a no-op.
	assert.ErrorIs(t, pq.AckTimeout(m.ID), errors.ErrMessageNotFound)
}

// TestQueueDeleteInFlightReleasesUnackedSlot deletes a message that is in flight
// and checks that its group's unacked slot is released, as Ack does. Before the
// fix the slot leaked, so a group at its unacked limit stayed blocked forever.
func TestQueueDeleteInFlightReleasesUnackedSlot(t *testing.T) {
	for _, strategy := range []string{"round_robin", "weighted"} {
		t.Run(strategy, func(t *testing.T) {
			db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
			require.NoError(t, err)
			defer db.Close()

			pq := NewQueue(
				storage.NewBadgerStore(db),
				&config.Config{Queue: config.QueueConfig{
					AcknowledgementCheckInterval: 1,
					QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
				}},
				nil,
			)
			require.NoError(t, pq.CreateQueue("fair", "test_queue", entity.QueueSettings{
				Strategy:   strategy,
				MaxUnacked: 1,
				AckTimeout: 60,
			}))

			_, err = pq.Enqueue(1, "customer-1", 10, "message 1", nil)
			require.NoError(t, err)
			_, err = pq.Enqueue(2, "customer-1", 10, "message 2", nil)
			require.NoError(t, err)

			m, err := pq.Dequeue(false, 0, time.Now())
			require.NoError(t, err)
			assert.Equal(t, uint64(1), m.ID)

			// The group is at its limit of one unacked message.
			_, err = pq.Dequeue(false, 0, time.Now())
			assert.ErrorIs(t, err, errors.ErrEmptyQueue)

			require.NoError(t, pq.Delete(m.ID))

			m, err = pq.Dequeue(false, 0, time.Now())
			require.NoError(t, err)
			assert.Equal(t, uint64(2), m.ID)
		})
	}
}

// TestQueueStatsDeliverable checks that GetStats reports the messages a dequeue
// can hand out now, leaving out those held back by a group's unacked limit, and
// that acks, nacks and limit updates keep it current.
func TestQueueStatsDeliverable(t *testing.T) {
	for _, strategy := range []string{"WEIGHTED", "ROUND_ROBIN"} {
		t.Run(strategy, func(t *testing.T) {
			db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
			require.NoError(t, err)
			defer db.Close()

			pq := NewQueue(
				storage.NewBadgerStore(db),
				&config.Config{Queue: config.QueueConfig{
					AcknowledgementCheckInterval: 1,
					QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
				}},
				nil,
			)
			err = pq.CreateQueue("fair", "fair_"+strategy, entity.QueueSettings{
				Strategy:   strategy,
				MaxUnacked: 2,
				AckTimeout: 3600,
			})
			require.NoError(t, err)

			for id := uint64(1); id <= 5; id++ {
				_, err = pq.Enqueue(id, "g1", 10, "msg", nil)
				require.NoError(t, err)
			}

			stats := pq.GetStats()
			assert.Equal(t, int64(5), stats.Ready)
			assert.Equal(t, int64(2), stats.Deliverable)
			assert.Equal(t, int64(1), stats.Groups)

			m1, err := pq.Dequeue(false, 0, time.Now())
			require.NoError(t, err)
			m2, err := pq.Dequeue(false, 0, time.Now())
			require.NoError(t, err)

			// g1 is at its limit: 3 ready, none deliverable.
			stats = pq.GetStats()
			assert.Equal(t, int64(3), stats.Ready)
			assert.Equal(t, int64(0), stats.Deliverable)
			assert.Equal(t, int64(1), stats.Groups)

			require.NoError(t, pq.Ack(m1.ID))
			assert.Equal(t, int64(1), pq.GetStats().Deliverable)

			// A nack returns the message and frees its slot.
			require.NoError(t, pq.Nack(m2.ID, 10, nil))
			stats = pq.GetStats()
			assert.Equal(t, int64(4), stats.Ready)
			assert.Equal(t, int64(2), stats.Deliverable)

			require.NoError(t, pq.UpdateQueue(entity.QueueSettings{
				Strategy:   strategy,
				MaxUnacked: 0,
				AckTimeout: 3600,
			}, true))
			assert.Equal(t, int64(4), pq.GetStats().Deliverable)
		})
	}
}

// TestQueuePrometheusDeliverable checks that a limit change refreshes the
// deliverable gauge and that deleting the queue stops exporting its series.
func TestQueuePrometheusDeliverable(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true))
	require.NoError(t, err)
	defer db.Close()

	m := newTestPrometheusMetrics()

	cfg := &config.Config{Queue: config.QueueConfig{
		AcknowledgementCheckInterval: 1,
		QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
	}}
	cfg.Prometheus.Enabled = true

	pq := NewQueue(storage.NewBadgerStore(db), cfg, m)
	settings := entity.QueueSettings{Strategy: "WEIGHTED", MaxUnacked: 2, AckTimeout: 3600}
	require.NoError(t, pq.CreateQueue("fair", "jobs", settings))

	for id := uint64(1); id <= 4; id++ {
		_, err = pq.Enqueue(id, "g1", 10, "msg", nil)
		require.NoError(t, err)
	}
	for i := 0; i < 2; i++ {
		_, err = pq.Dequeue(false, 0, time.Now())
		require.NoError(t, err)
	}
	deliverable := m.DeliverableMessages.WithLabelValues("jobs")
	assert.Equal(t, float64(0), testutil.ToFloat64(deliverable))

	settings.MaxUnacked = 0
	require.NoError(t, pq.UpdateQueue(settings, true))
	assert.Equal(t, float64(2), testutil.ToFloat64(deliverable))

	require.NoError(t, pq.DeleteQueue())
	for _, c := range []prometheus.Collector{
		m.EnqueueTotal, m.DequeueTotal, m.Messages, m.UnackedMessages,
		m.ReadyMessages, m.DeliverableMessages, m.Groups,
	} {
		assert.Equal(t, 0, testutil.CollectAndCount(c))
	}
}

// newTestPrometheusMetrics builds queue metrics on no registry: the real
// NewPrometheusMetrics also registers on the global registry, so it can only run
// once per process.
func newTestPrometheusMetrics() *metrics.PrometheusMetrics {
	labels := []string{"queue_name"}
	newGauge := func(name string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, labels)
	}
	newCounter := func(name string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name}, labels)
	}
	return &metrics.PrometheusMetrics{
		EnqueueTotal:        newCounter("enqueue_total"),
		DequeueTotal:        newCounter("dequeue_total"),
		AckTotal:            newCounter("ack_total"),
		NackTotal:           newCounter("nack_total"),
		DroppedTotal:        newCounter("dropped_total"),
		Messages:            newGauge("messages"),
		UnackedMessages:     newGauge("unacked_messages"),
		ReadyMessages:       newGauge("ready_messages"),
		DeliverableMessages: newGauge("deliverable_messages"),
		Groups:              newGauge("groups"),
	}
}

// newTestPrometheusQueue creates a queue with Prometheus enabled and a 1s
// monitor tick.
func newTestPrometheusQueue(
	t *testing.T, queueType, name string, settings entity.QueueSettings,
) (*Queue, *metrics.PrometheusMetrics) {
	t.Helper()

	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)

	cfg := &config.Config{Queue: config.QueueConfig{
		AcknowledgementCheckInterval: 1,
		QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
	}}
	cfg.Prometheus.Enabled = true

	m := newTestPrometheusMetrics()
	pq := NewQueue(storage.NewBadgerStore(db), cfg, m)
	require.NoError(t, pq.CreateQueue(queueType, name, settings))
	t.Cleanup(func() {
		pq.DeleteQueue()
		db.Close()
	})
	return pq, m
}

// TestQueueUpdatePriorityDelayedDeliverable reschedules a delayed message into
// the past and back. The delayed queue needs the message's old priority to move
// it between its due counts, so Queue.UpdatePriority must not change the item
// before handing the new priority over.
func TestQueueUpdatePriorityDelayedDeliverable(t *testing.T) {
	pq, m := newTestPrometheusQueue(t, "delayed", "scheduled", entity.QueueSettings{AckTimeout: 3600})
	deliverable := m.DeliverableMessages.WithLabelValues("scheduled")
	now := time.Now().Unix()

	msg, err := pq.Enqueue(1, "default", now+3600, "msg", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), pq.GetStats().Deliverable)
	assert.Equal(t, float64(0), testutil.ToFloat64(deliverable))

	require.NoError(t, pq.UpdatePriority(msg.ID, now-1))
	assert.Equal(t, int64(1), pq.GetStats().Deliverable)
	assert.Equal(t, float64(1), testutil.ToFloat64(deliverable))

	require.NoError(t, pq.UpdatePriority(msg.ID, now+3600))
	assert.Equal(t, int64(0), pq.GetStats().Deliverable)
	assert.Equal(t, float64(0), testutil.ToFloat64(deliverable))
}

// TestQueueUpdatePriorityInFlightKeepsAckDeadline changes the priority of an
// unacked message. Its ack queue entry holds the ack deadline, which must stay
// as it was; the new priority applies when the message is redelivered.
func TestQueueUpdatePriorityInFlightKeepsAckDeadline(t *testing.T) {
	pq, _ := newTestPrometheusQueue(t, "fair", "in_flight", entity.QueueSettings{
		Strategy: "ROUND_ROBIN", MaxUnacked: 2, AckTimeout: 3600,
	})

	_, err := pq.Enqueue(1, "g1", 10, "msg", nil)
	require.NoError(t, err)
	msg, err := pq.Dequeue(false, 0, time.Now())
	require.NoError(t, err)

	deadline := pq.ackQueue.Get("default", msg.ID).Priority
	require.NoError(t, pq.UpdatePriority(msg.ID, 99))
	assert.Equal(t, deadline, pq.ackQueue.Get("default", msg.ID).Priority)

	require.NoError(t, pq.Nack(msg.ID, 0, nil))
	item := pq.queue.Get("g1", msg.ID)
	require.NotNil(t, item)
	assert.Equal(t, int64(99), item.Priority)
}

// TestQueuePrometheusRefresh checks that the gauges follow a delete and a
// priority change, and that a delayed message coming due shows up on the
// monitor's tick without any operation.
func TestQueuePrometheusRefresh(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		pq, m := newTestPrometheusQueue(t, "fair", "jobs", entity.QueueSettings{
			Strategy: "WEIGHTED", MaxUnacked: 2, AckTimeout: 3600,
		})
		msg, err := pq.Enqueue(1, "g1", 10, "msg", nil)
		require.NoError(t, err)
		assert.Equal(t, float64(1), testutil.ToFloat64(m.Groups.WithLabelValues("jobs")))

		require.NoError(t, pq.Delete(msg.ID))
		assert.Equal(t, float64(0), testutil.ToFloat64(m.Groups.WithLabelValues("jobs")))
		assert.Equal(t, float64(0), testutil.ToFloat64(m.DeliverableMessages.WithLabelValues("jobs")))
		assert.Equal(t, float64(0), testutil.ToFloat64(m.Messages.WithLabelValues("jobs")))
	})

	t.Run("coming_due", func(t *testing.T) {
		pq, m := newTestPrometheusQueue(t, "delayed", "scheduled", entity.QueueSettings{AckTimeout: 3600})
		deliverable := m.DeliverableMessages.WithLabelValues("scheduled")

		_, err := pq.Enqueue(1, "default", time.Now().Unix()+1, "msg", nil)
		require.NoError(t, err)
		assert.Equal(t, float64(0), testutil.ToFloat64(deliverable))

		assert.Eventually(t, func() bool {
			return testutil.ToFloat64(deliverable) == 1
		}, 5*time.Second, 50*time.Millisecond)
	})
}

// TestQueueInvalidType checks that an unknown queue type is rejected before
// anything is stored, and that one already in the store does not load: a queue
// without an in-memory queue would panic on the monitor's next tick.
func TestQueueInvalidType(t *testing.T) {
	for _, queueType := range []string{"", "priority"} {
		t.Run(fmt.Sprintf("%q", queueType), func(t *testing.T) {
			db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
			require.NoError(t, err)
			defer db.Close()

			cfg := &config.Config{Queue: config.QueueConfig{
				AcknowledgementCheckInterval: 1,
				QueueStats:                   config.QueueStatsConfig{WindowSide: 10},
			}}
			store := storage.NewBadgerStore(db)
			settings := entity.QueueSettings{Strategy: "ROUND_ROBIN", AckTimeout: 60}

			err = NewQueue(store, cfg, nil).CreateQueue(queueType, "jobs", settings)
			require.ErrorIs(t, err, errors.ErrInvalidQueueType)
			_, err = store.LoadQueue("jobs")
			assert.Error(t, err)

			require.NoError(t, store.CreateQueue(queueType, "jobs", settings))
			assert.ErrorIs(t, NewQueue(store, cfg, nil).Load("jobs"), errors.ErrInvalidQueueType)
		})
	}
}
