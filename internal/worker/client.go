package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/agent"
)

// Client is the API-side executor that forwards jobs to the worker socket.
// It implements job.Executor.
type Client struct {
	socket string
	grace  time.Duration

	mu        sync.Mutex
	healthAt  time.Time
	healthErr error
	healthTTL time.Duration
}

// NewClient returns a client for the socket. grace bounds how long to wait
// for the worker to report after a cancel before dropping the connection.
func NewClient(socket string, grace time.Duration) *Client {
	return &Client{socket: socket, grace: grace, healthTTL: 15 * time.Second}
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "unix", c.socket)
}

// Health asks the worker to check a provider. Successful results are cached
// briefly; failures are not.
func (c *Client) Health(ctx context.Context, provider string) error {
	c.mu.Lock()
	if !c.healthAt.IsZero() && time.Since(c.healthAt) < c.healthTTL && c.healthErr == nil {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	err := c.health(ctx, provider)
	c.mu.Lock()
	c.healthAt, c.healthErr = time.Now(), err
	c.mu.Unlock()
	return err
}

func (c *Client) health(ctx context.Context, provider string) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return errors.New("worker unreachable")
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	cd := newCodec(conn, MaxResponseMessageBytes)
	if err := cd.write(Message{Type: MsgHealth, Provider: provider}); err != nil {
		return err
	}
	m, err := cd.read()
	if err != nil {
		return fmt.Errorf("worker health: %w", err)
	}
	if m.Type != MsgHealthResult {
		return errors.New("unexpected worker reply")
	}
	if !m.OK {
		return fmt.Errorf("provider unhealthy: %s", m.Error)
	}
	return nil
}

// Execute forwards a job to the worker and relays native-session events to
// obs. Cancelling ctx sends a cancel message; the worker then terminates the
// process group and reports the outcome.
func (c *Client) Execute(ctx context.Context, provider string, req agent.ExecutionRequest, obs agent.Observer) (agent.ExecutionResult, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return agent.ExecutionResult{}, errors.New("worker unreachable")
	}
	defer func() { _ = conn.Close() }()
	cd := newCodec(conn, MaxResponseMessageBytes)
	if err := cd.write(Message{Type: MsgExecute, Provider: provider, Request: &req}); err != nil {
		return agent.ExecutionResult{}, fmt.Errorf("send request: %w", err)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = cd.write(Message{Type: MsgCancel})
			// If the worker does not report in time, drop the connection;
			// the worker treats that as a cancel too.
			select {
			case <-time.After(c.grace + 15*time.Second):
				_ = conn.Close()
			case <-done:
			}
		case <-done:
		}
	}()

	for {
		m, err := cd.read()
		if err != nil {
			return agent.ExecutionResult{}, fmt.Errorf("worker connection lost: %w", err)
		}
		switch m.Type {
		case MsgSessionStarted:
			ack := Message{Type: MsgSessionAck}
			if obs != nil {
				if err := obs.OnSessionStarted(m.NativeSessionID); err != nil {
					ack.Error = "failed to persist native session"
				}
			}
			if err := cd.write(ack); err != nil {
				return agent.ExecutionResult{}, fmt.Errorf("send ack: %w", err)
			}
		case MsgResult:
			if m.Result == nil {
				return agent.ExecutionResult{}, errors.New("worker sent an empty result")
			}
			return *m.Result, nil
		case MsgError:
			return agent.ExecutionResult{ErrorCode: agent.ErrPermissionDenied, ErrorMessage: "worker rejected the request: " + m.Error}, nil
		default:
			return agent.ExecutionResult{}, errors.New("unexpected worker message")
		}
	}
}
