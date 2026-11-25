package opencode

import (
	"encoding/json"
	"strings"
)

// Event is one line of `opencode run --format json` output.
type Event struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      *struct {
		Type   string   `json:"type"`
		Text   string   `json:"text"`
		Reason string   `json:"reason"`
		Cost   *float64 `json:"cost"`
		Tokens *struct {
			Input     int64 `json:"input"`
			Output    int64 `json:"output"`
			Reasoning int64 `json:"reasoning"`
		} `json:"tokens"`
	} `json:"part"`
	// Error appears in two shapes: {"type","message"} (observed on 2.4.1)
	// and {"name","data":{"message","statusCode"}} (documented for 1.x).
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Name    string `json:"name"`
		Data    struct {
			Message    string `json:"message"`
			StatusCode int    `json:"statusCode"`
		} `json:"data"`
	} `json:"error"`
}

// Stream accumulates parser state across output lines.
type Stream struct {
	SessionID string
	Steps     int
	// LastReason is the finish reason of the last step ("stop", "tool-calls").
	LastReason   string
	CostUSD      *float64
	InputTokens  *int64
	OutputTokens *int64
	ErrName      string
	ErrMessage   string
	ErrStatus    int
	Lines        int
	Malformed    int
	Retries      int

	cur  []string
	last string
}

// Feed parses one line. It returns the session ID the first time one is seen.
func (s *Stream) Feed(line []byte) string {
	s.Lines++
	var ev Event
	if err := json.Unmarshal(line, &ev); err != nil {
		s.Malformed++
		return ""
	}
	newID := ""
	if ev.SessionID != "" && s.SessionID == "" {
		s.SessionID = ev.SessionID
		newID = ev.SessionID
	}
	switch ev.Type {
	case "step_start":
		s.Steps++
		s.flush()
		s.cur = nil
	case "text":
		if ev.Part != nil && strings.TrimSpace(ev.Part.Text) != "" {
			s.cur = append(s.cur, ev.Part.Text)
		}
	case "step_finish":
		if p := ev.Part; p != nil {
			s.LastReason = p.Reason
			if p.Cost != nil {
				c := *p.Cost
				if s.CostUSD != nil {
					c += *s.CostUSD
				}
				s.CostUSD = &c
			}
			if t := p.Tokens; t != nil {
				in, out := t.Input, t.Output+t.Reasoning
				if s.InputTokens != nil {
					in += *s.InputTokens
					out += *s.OutputTokens
				}
				s.InputTokens, s.OutputTokens = &in, &out
			}
		}
		s.flush()
	case "retry":
		s.Retries++
	case "error":
		if e := ev.Error; e != nil {
			s.ErrName = firstSet(e.Type, e.Name, "error")
			s.ErrMessage = firstSet(e.Message, e.Data.Message)
			s.ErrStatus = e.Data.StatusCode
		} else {
			s.ErrName = "error"
		}
	}
	return newID
}

func (s *Stream) flush() {
	if len(s.cur) > 0 {
		s.last = strings.Join(s.cur, "\n")
	}
}

// Answer returns the text of the last step that produced any.
func (s *Stream) Answer() string {
	s.flush()
	return s.last
}

func firstSet(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
