package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

type PrometheusMetrics struct {
	EnqueueTotal    *prometheus.CounterVec
	DequeueTotal    *prometheus.CounterVec
	AckTotal        *prometheus.CounterVec
	NackTotal       *prometheus.CounterVec
	DroppedTotal    *prometheus.CounterVec
	Messages        *prometheus.GaugeVec
	UnackedMessages *prometheus.GaugeVec
	ReadyMessages   *prometheus.GaugeVec
	// DeliverableMessages is the part of ReadyMessages that a dequeue can hand
	// out now, without the messages held back by a group's unacked limit or
	// scheduled for later.
	DeliverableMessages *prometheus.GaugeVec
	Groups              *prometheus.GaugeVec
	Registry            *prometheus.Registry
}

func NewPrometheusMetrics(registry prometheus.Registerer, namespace, subsystem string) *PrometheusMetrics {
	m := &PrometheusMetrics{}

	m.EnqueueTotal = promauto.With(registry).NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "enqueue_total",
			Help:      "Total number of enqueued messages.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.EnqueueTotal)

	m.DequeueTotal = promauto.With(registry).NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "dequeue_total",
			Help:      "Total number of dequeued messages.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.DequeueTotal)

	m.AckTotal = promauto.With(registry).NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "ack_total",
			Help:      "Total number of acknowledged messages.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.AckTotal)

	m.NackTotal = promauto.With(registry).NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "nack_total",
			Help:      "Total number of not acknowledged messages.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.NackTotal)

	m.DroppedTotal = promauto.With(registry).NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "dropped_total",
			Help:      "Total number of messages dropped after reaching the queue's delivery limit.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.DroppedTotal)

	m.Messages = promauto.With(registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "messages",
			Help:      "Number of messages in the queue.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.Messages)

	m.UnackedMessages = promauto.With(registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "unacked_messages",
			Help:      "Number of unacknowledged messages in the queue.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.UnackedMessages)

	m.ReadyMessages = promauto.With(registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "ready_messages",
			Help:      "Number of ready messages in the queue.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.ReadyMessages)

	m.DeliverableMessages = promauto.With(registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "deliverable_messages",
			Help:      "Number of ready messages a dequeue can hand out now, leaving out those held back by a group's unacked limit or scheduled for later.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.DeliverableMessages)

	m.Groups = promauto.With(registry).NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      "groups",
			Help:      "Number of groups with queued or unacked messages.",
		},
		[]string{"queue_name"},
	)
	prometheus.MustRegister(m.Groups)

	return m
}

// DeleteQueue removes every series of queue queueName, so a deleted queue stops
// being exported instead of reporting its last values forever.
func (m *PrometheusMetrics) DeleteQueue(queueName string) {
	labels := prometheus.Labels{"queue_name": queueName}
	for _, counter := range []*prometheus.CounterVec{
		m.EnqueueTotal, m.DequeueTotal, m.AckTotal, m.NackTotal, m.DroppedTotal,
	} {
		counter.Delete(labels)
	}
	for _, gauge := range []*prometheus.GaugeVec{
		m.Messages, m.UnackedMessages, m.ReadyMessages, m.DeliverableMessages, m.Groups,
	} {
		gauge.Delete(labels)
	}
}
