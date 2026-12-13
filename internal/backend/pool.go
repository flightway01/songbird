package backend

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/flightway01/songbird/internal/config"
)

// poolBase is the base URL of a pool backend. The host is never dialled:
// the pool's transport picks a machine and sends through its tunnel.
const poolBase = "http://pool/v1"

// ErrNoPoolTransport is returned when a pool backend is configured but the
// pool is not running.
var ErrNoPoolTransport = errors.New("pool backend configured but the pool is not running")

// newPoolClient builds the client for a `pool` backend. It is the same
// Client as every other kind, speaking the OpenAI style; only the transport
// differs.
func newPoolClient(b config.Backend, ua string, rt http.RoundTripper) (*Client, error) {
	if rt == nil {
		return nil, fmt.Errorf("backend %q: %w", b.ID, ErrNoPoolTransport)
	}
	return &Client{
		cfg:       b,
		base:      poolBase,
		userAgent: ua,
		http: &http.Client{
			Transport: rt,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}
