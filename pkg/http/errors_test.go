package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	doqerrors "github.com/kgantsov/doq/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMapErrorInvalidQueueType(t *testing.T) {
	err := mapError("failed to create a queue jobs", fmt.Errorf("create queue: %w", doqerrors.ErrInvalidQueueType))

	var statusErr huma.StatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusUnprocessableEntity, statusErr.GetStatus())
}
