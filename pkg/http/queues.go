package http

import (
	"context"
	"net/http"
	"strings"

	"github.com/kgantsov/doq/pkg/entity"
	"github.com/rs/zerolog/log"
)

func (h *Handler) CreateQueue(ctx context.Context, input *CreateQueueInput) (*CreateQueueOutput, error) {
	queueName := input.Body.Name
	queueType := input.Body.Type
	queueSettings := input.Body.Settings

	err := h.node.CreateQueue(queueType, queueName, entity.QueueSettings{
		Strategy:      strings.ToUpper(queueSettings.Strategy),
		MaxUnacked:    queueSettings.MaxUnacked,
		AckTimeout:    queueSettings.AckTimeout,
		DeliveryLimit: queueSettings.DeliveryLimit,
	})

	if err != nil {
		log.Error().Str("component", "http").Err(err).Msgf("Failed to create a queue: %s", queueName)
		return nil, mapError("Failed to create a queue", err)
	}

	res := &CreateQueueOutput{
		Status: http.StatusOK,
		Body: CreateQueueOutputBody{
			Status: "CREATED",
			Name:   queueName,
			Type:   queueType,
			Settings: QueueSettings{
				Strategy:      strings.ToUpper(queueSettings.Strategy),
				MaxUnacked:    queueSettings.MaxUnacked,
				AckTimeout:    queueSettings.AckTimeout,
				DeliveryLimit: queueSettings.DeliveryLimit,
			},
		},
	}

	return res, nil
}

func (h *Handler) UpdateQueue(ctx context.Context, input *UpdateQueueInput) (*UpdateQueueOutput, error) {
	queueName := input.QueueName
	queueSettings := input.Body.Settings

	err := h.node.UpdateQueue(queueName, entity.QueueSettings{
		Strategy:      strings.ToUpper(queueSettings.Strategy),
		MaxUnacked:    queueSettings.MaxUnacked,
		AckTimeout:    queueSettings.AckTimeout,
		DeliveryLimit: queueSettings.DeliveryLimit,
	})

	if err != nil {
		log.Error().Str("component", "http").Err(err).Msgf("Failed to update a queue: %s", queueName)
		return nil, mapError("Failed to update a queue", err)
	}

	res := &UpdateQueueOutput{
		Status: http.StatusOK,
		Body: UpdateQueueOutputBody{
			Status: "UPDATED",
			Name:   queueName,
			Settings: QueueSettings{
				Strategy:      strings.ToUpper(queueSettings.Strategy),
				MaxUnacked:    queueSettings.MaxUnacked,
				AckTimeout:    queueSettings.AckTimeout,
				DeliveryLimit: queueSettings.DeliveryLimit,
			},
		},
	}

	return res, nil
}

func (h *Handler) DeleteQueue(ctx context.Context, input *DeleteQueueInput) (*DeleteQueueOutput, error) {
	queueName := input.QueueName

	err := h.node.DeleteQueue(queueName)

	if err != nil {
		log.Error().Str("component", "http").Err(err).Msgf("Failed to delete a queue: %s", queueName)
		return nil, mapError("Failed to delete a queue", err)
	}

	res := &DeleteQueueOutput{
		Status: http.StatusOK,
		Body: DeleteQueueOutputBody{
			Status: "DELETED",
		},
	}
	return res, nil
}

func (h *Handler) Queues(ctx context.Context, input *QueuesInput) (*QueuesOutput, error) {
	queues := h.node.GetQueues()

	queueOutputs := make([]QueueOutput, 0, len(queues))

	for _, queue := range queues {
		queueOutputs = append(queueOutputs, QueueOutput{
			Name: queue.Name,
			Type: queue.Type,
			Settings: QueueSettings{
				Strategy:      queue.Settings.Strategy,
				MaxUnacked:    queue.Settings.MaxUnacked,
				AckTimeout:    queue.Settings.AckTimeout,
				DeliveryLimit: queue.Settings.DeliveryLimit,
			},
			EnqueueRPS: queue.Stats.EnqueueRPS,
			DequeueRPS: queue.Stats.DequeueRPS,
			AckRPS:     queue.Stats.AckRPS,
			NackRPS:    queue.Stats.NackRPS,
			Ready:      queue.Ready,
			Unacked:    queue.Unacked,
			Total:      queue.Total,

			Deliverable: queue.Deliverable,
			Groups:      queue.Groups,
		})
	}

	res := &QueuesOutput{
		Status: http.StatusOK,
		Body: QueuesOutputBody{
			Queues: queueOutputs,
		},
	}

	return res, nil
}

func (h *Handler) QueueInfo(ctx context.Context, input *QueueInfoInput) (*QueueInfoOutput, error) {
	queueName := input.QueueName

	queueInfo, err := h.node.GetQueueInfo(queueName)

	if err != nil {
		log.Error().
			Str("component", "http").
			Err(err).
			Msgf("Failed to get stats for a queue: %s", queueName)
		return nil, mapError("Failed to get stats for a queue", err)
	}

	res := &QueueInfoOutput{
		Status: http.StatusOK,
		Body: QueueInfoOutputBody{
			Name: queueName,
			Type: queueInfo.Type,
			Settings: QueueSettings{
				Strategy:      queueInfo.Settings.Strategy,
				MaxUnacked:    queueInfo.Settings.MaxUnacked,
				AckTimeout:    queueInfo.Settings.AckTimeout,
				DeliveryLimit: queueInfo.Settings.DeliveryLimit,
			},
			EnqueueRPS: queueInfo.Stats.EnqueueRPS,
			DequeueRPS: queueInfo.Stats.DequeueRPS,
			AckRPS:     queueInfo.Stats.AckRPS,
			NackRPS:    queueInfo.Stats.NackRPS,
			Ready:      queueInfo.Ready,
			Unacked:    queueInfo.Unacked,
			Total:      queueInfo.Total,

			Deliverable: queueInfo.Deliverable,
			Groups:      queueInfo.Groups,
		},
	}

	return res, nil
}
