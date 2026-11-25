package job

import (
	"testing"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/storage"
)

func TestClassifyTerminalState(t *testing.T) {
	cases := []struct {
		res   agent.ExecutionResult
		cause error
		want  string
	}{
		{agent.ExecutionResult{Answer: "ok"}, nil, storage.StatusCompleted},
		{agent.ExecutionResult{Answer: "ok"}, errCancelRequested, storage.StatusCompleted}, // completion wins
		{agent.ExecutionResult{ErrorCode: agent.ErrCancelled}, errCancelRequested, storage.StatusCancelled},
		{agent.ExecutionResult{ErrorCode: agent.ErrExecutionTimeout}, errTimeout, storage.StatusTimedOut},
		{agent.ExecutionResult{ErrorCode: agent.ErrCancelled}, errShutdown, storage.StatusInterrupted},
		{agent.ExecutionResult{ErrorCode: agent.ErrInterrupted}, nil, storage.StatusInterrupted},
		{agent.ExecutionResult{ErrorCode: agent.ErrProcessFailed}, nil, storage.StatusFailed},
	}
	for i, c := range cases {
		if got := classify(c.res, c.cause).Status; got != c.want {
			t.Errorf("case %d: got %s want %s", i, got, c.want)
		}
	}
}
