package grpc

import (
	"fmt"
	"testing"

	doqerrors "github.com/kgantsov/doq/pkg/errors"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMapErrorInvalidQueueType(t *testing.T) {
	err := mapError("failed to create a queue jobs", fmt.Errorf("create queue: %w", doqerrors.ErrInvalidQueueType))
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}
