package client

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestPublishErrorClasses(t *testing.T) {
	api := func(code int, ec jetstream.ErrorCode) error {
		// As jetstream.Publish wraps a server error.
		return fmt.Errorf("nats: %w", &jetstream.APIError{Code: code, ErrorCode: ec})
	}
	for _, tc := range []struct {
		name           string
		err            error
		retry, unknown bool
	}{
		{"ack timeout", context.DeadlineExceeded, true, true},
		{"nats timeout", nats.ErrTimeout, true, true},
		{"disconnected", nats.ErrDisconnected, true, true},
		{"no stream leader", jetstream.ErrNoStreamResponse, true, false},
		{"temporarily unavailable", api(503, 10008), true, false},
		{"duplicate in process", api(409, 10158), true, true},
		{"reconnect buffer full", nats.ErrReconnectBufExceeded, true, false},
		{"connection closed", nats.ErrConnectionClosed, false, false},
		{"payload too large", nats.ErrMaxPayload, false, false},
		{"store failed", api(503, 10077), false, false},
		{"insufficient resources", api(503, 10023), false, false},
		{"other", errors.New("boom"), false, false},
	} {
		if got := retryablePublish(tc.err); got != tc.retry {
			t.Errorf("%s: retryablePublish = %v, want %v", tc.name, got, tc.retry)
		}
		if got := outcomeUnknown(tc.err); got != tc.unknown {
			t.Errorf("%s: outcomeUnknown = %v, want %v", tc.name, got, tc.unknown)
		}
	}
}
