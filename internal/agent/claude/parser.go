package claude

import (
	"encoding/json"
	"strings"
)

// Event is the subset of a stream-json line the adapter understands.
// Unknown event types and fields are ignored.
type Event struct {
	Type         string   `json:"type"`
	Subtype      string   `json:"subtype"`
	SessionID    string   `json:"session_id"`
	Result       *string  `json:"result"`
	IsError      bool     `json:"is_error"`
	DurationMS   int64    `json:"duration_ms"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
	Usage        *struct {
		InputTokens  *int64 `json:"input_tokens"`
		OutputTokens *int64 `json:"output_tokens"`
	} `json:"usage"`
	Errors []string `json:"errors"`
}

// Stream accumulates parse state across lines.
type Stream struct {
	InitSessionID string
	Final         *Event
	Malformed     int
	Lines         int
	// Tabs tracks Chrome tabs used and closed during the run.
	Tabs TabTracker
	// assistantText keeps the last assistant text as diagnostic context.
	lastText string
}

// Feed parses one line. It returns the init session ID the first time it is
// seen so the caller can persist it immediately.
func (s *Stream) Feed(line []byte) (newSessionID string) {
	s.Lines++
	var ev Event
	if err := json.Unmarshal(line, &ev); err != nil || ev.Type == "" {
		s.Malformed++
		return ""
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" && ev.SessionID != "" && s.InitSessionID == "" {
			s.InitSessionID = ev.SessionID
			return ev.SessionID
		}
	case "result":
		e := ev
		s.Final = &e
		if s.InitSessionID == "" && ev.SessionID != "" {
			s.InitSessionID = ev.SessionID
			return ev.SessionID
		}
	case "assistant":
		s.lastText = extractAssistantText(line)
		s.Tabs.feed(line)
	case "user":
		s.Tabs.feed(line)
	}
	return ""
}

// LastAssistantText returns the most recent assistant text block, if any.
func (s *Stream) LastAssistantText() string { return s.lastText }

func extractAssistantText(line []byte) string {
	var msg struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range msg.Message.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}
