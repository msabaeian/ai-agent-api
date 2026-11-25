package claude

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Chrome tool names exposed by the Claude in Chrome integration (observed on
// CLI 2.1.325 as mcp__claude-in-chrome__*).
const (
	chromeToolPrefix = "mcp__claude-in-chrome__"
	chromeCloseTool  = chromeToolPrefix + "tabs_close_mcp"
	chromeCreateTool = chromeToolPrefix + "tabs_create_mcp"
)

// DefaultBrowserPrompt is appended to the system prompt of browser jobs.
const DefaultBrowserPrompt = `You are running unattended as part of an API job; nobody is watching the browser.
Work only in tabs you open yourself or that tabs_context_mcp gives you in your own tab group. Never touch other tabs.
When you have finished with the browser, and before you give your final answer, close every tab you used with mcp__claude-in-chrome__tabs_close_mcp (load it with ToolSearch if needed). Do not close any tab you did not use, and never close the whole browser.`

// tabIDPattern finds tab IDs in tool result text: "tabId":123, tab_id=123,
// or "Tab ID: 123".
var tabIDPattern = regexp.MustCompile(`(?i)"?tab[ _]?id"?\s*[:=]?\s*(\d+)`)

// TabTracker records which Chrome tabs a run used and which it closed, from
// the tool_use and tool_result blocks in stream-json output.
type TabTracker struct {
	used    map[int64]bool
	closed  map[int64]bool
	pending map[string]toolCall // tool_use id -> call
}

type toolCall struct {
	name  string
	tabID int64
}

func (t *TabTracker) init() {
	if t.used == nil {
		t.used = map[int64]bool{}
		t.closed = map[int64]bool{}
		t.pending = map[string]toolCall{}
	}
}

type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// feed inspects one assistant or user event.
func (t *TabTracker) feed(line []byte) {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Content []contentBlock `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil || (ev.Type != "assistant" && ev.Type != "user") {
		return
	}
	t.init()
	for _, b := range ev.Message.Content {
		switch b.Type {
		case "tool_use":
			if !strings.HasPrefix(b.Name, chromeToolPrefix) {
				continue
			}
			var in struct {
				TabID *int64 `json:"tabId"`
			}
			_ = json.Unmarshal(b.Input, &in)
			call := toolCall{name: b.Name}
			if in.TabID != nil {
				call.tabID = *in.TabID
				if b.Name != chromeCloseTool {
					t.used[*in.TabID] = true
				}
			}
			t.pending[b.ID] = call
		case "tool_result":
			call, ok := t.pending[b.ToolUseID]
			if !ok {
				continue
			}
			delete(t.pending, b.ToolUseID)
			if b.IsError {
				continue
			}
			switch call.name {
			case chromeCloseTool:
				if call.tabID != 0 {
					t.closed[call.tabID] = true
				}
			case chromeCreateTool:
				// A newly created tab is ours even if never used afterwards.
				for _, id := range tabIDsIn(resultText(b.Content)) {
					t.used[id] = true
				}
			}
		}
	}
}

// Remaining returns tabs the run used but did not close, sorted.
func (t *TabTracker) Remaining() []int64 {
	var out []int64
	for id := range t.used {
		if !t.closed[id] {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
			b.WriteByte('\n')
		}
		return b.String()
	}
	return string(raw)
}

func tabIDsIn(s string) []int64 {
	var out []int64
	for _, m := range tabIDPattern.FindAllStringSubmatch(s, -1) {
		if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// cleanupPrompt asks a resumed session to close specific tabs only.
func cleanupPrompt(ids []int64) string {
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = strconv.FormatInt(id, 10)
	}
	return fmt.Sprintf("Housekeeping step from the server, not a new task: close these browser tabs that you used, with mcp__claude-in-chrome__tabs_close_mcp (load it with ToolSearch if needed): tabId %s. "+
		"Close only these tabs. Do not open, navigate or read any page, and do not close anything else. Then reply with the single word DONE.",
		strings.Join(strs, ", "))
}
