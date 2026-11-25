// Command fakeclaude imitates the parts of the Claude Code CLI the server
// uses, for tests and for `make dev FAKE_CLAUDE=1`. It reads the prompt from
// stdin and writes stream-json events to stdout.
//
// Behaviour is driven by directives inside the prompt:
//
//	FAKE_SLEEP=2s        wait before answering (honours SIGTERM)
//	FAKE_IGNORE_TERM     ignore SIGTERM (forces SIGKILL escalation)
//	FAKE_EXIT=3          exit with this status after the result event
//	FAKE_ERROR=text      emit an error result containing text
//	FAKE_MAX_TURNS       emit an error_max_turns result
//	FAKE_MALFORMED       emit non-JSON lines before the result
//	FAKE_NO_RESULT       exit 0 without a result event
//	FAKE_NO_INIT         skip the system/init event
//	FAKE_BIGLINE=n       emit an assistant line of about n bytes
//	FAKE_SPAM=n          emit n assistant lines of 1 KiB
//	FAKE_CHILD           spawn a long-lived child holding stdout
//	FAKE_ENV=NAME        report whether NAME is set
//	FAKE_STDERR=text     write text to stderr
//	FAKE_TAB=n           use Chrome tab n (navigate tool call) and leave it open
//	FAKE_TAB_CLOSE       also close that tab before answering
//
// A prompt starting with "Housekeeping step from the server" closes the tab
// IDs it lists and records them in <state>/<session>.closed.
//
// Session history is stored under $FAKE_CLAUDE_STATE (default
// $HOME/.fake-claude) so --resume can recall earlier prompts.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("9.9.9 (Fake Claude Code)")
		return
	}
	if len(args) == 1 && args[0] == "--help" {
		fmt.Print(helpText)
		return
	}
	if len(args) == 2 && args[0] == "--fake-child" {
		// Child process: record PID, then sleep holding inherited stdout.
		_ = os.WriteFile(args[1], []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(5 * time.Minute)
		return
	}
	os.Exit(run(args))
}

type opts struct {
	print, verbose          bool
	sessionID, resume       string
	model, format, permMode string
	settings                string
	maxTurns                int
	chrome, noChrome        bool
	systemPrompt, effort    string
	settingSources, tools   string
	strictMCP, bare         bool
}

func parse(args []string) (opts, error) {
	var o opts
	next := func(i *int) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("flag %s needs a value", args[*i])
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		var err error
		switch args[i] {
		case "-p", "--print":
			o.print = true
		case "--verbose":
			o.verbose = true
		case "--session-id":
			o.sessionID, err = next(&i)
		case "--resume":
			o.resume, err = next(&i)
		case "--model":
			o.model, err = next(&i)
		case "--output-format":
			o.format, err = next(&i)
		case "--permission-mode":
			o.permMode, err = next(&i)
		case "--settings":
			o.settings, err = next(&i)
		case "--max-turns":
			var v string
			v, err = next(&i)
			if err == nil {
				o.maxTurns, err = strconv.Atoi(v)
			}
		case "--setting-sources":
			o.settingSources, err = next(&i)
		case "--tools":
			o.tools, err = next(&i)
		case "--strict-mcp-config":
			o.strictMCP = true
		case "--bare":
			o.bare = true
		case "--effort":
			o.effort, err = next(&i)
		case "--append-system-prompt":
			o.systemPrompt, err = next(&i)
		case "--chrome":
			o.chrome = true
		case "--no-chrome":
			o.noChrome = true
		default:
			return o, fmt.Errorf("unknown argument %q", args[i])
		}
		if err != nil {
			return o, err
		}
	}
	switch {
	case !o.print:
		return o, fmt.Errorf("-p is required")
	case o.format != "stream-json":
		return o, fmt.Errorf("--output-format stream-json is required")
	case !o.verbose:
		return o, fmt.Errorf("stream-json requires --verbose")
	case (o.sessionID == "") == (o.resume == ""):
		return o, fmt.Errorf("exactly one of --session-id or --resume is required")
	case o.model == "":
		return o, fmt.Errorf("--model is required")
	case o.chrome && o.noChrome:
		return o, fmt.Errorf("--chrome and --no-chrome are exclusive")
	}
	if _, err := os.Stat(o.settings); err != nil {
		return o, fmt.Errorf("settings file not found")
	}
	return o, nil
}

var directive = regexp.MustCompile(`FAKE_([A-Z_]+)(?:=(\S+))?`)

func run(args []string) int {
	o, err := parse(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	in, _ := io.ReadAll(os.Stdin)
	prompt := string(in)
	d := map[string]string{}
	for _, m := range directive.FindAllStringSubmatch(prompt, -1) {
		d[m[1]] = m[2]
	}
	if _, ok := d["IGNORE_TERM"]; ok {
		signal.Ignore(syscall.SIGTERM)
	}
	if v, ok := d["STDERR"]; ok {
		fmt.Fprintln(os.Stderr, strings.ReplaceAll(v, "_", " "))
	}

	state := os.Getenv("FAKE_CLAUDE_STATE")
	if state == "" {
		state = filepath.Join(os.Getenv("HOME"), ".fake-claude")
	}
	_ = os.MkdirAll(state, 0o700)
	id := o.sessionID
	if o.resume != "" {
		id = o.resume
	}
	histPath := filepath.Join(state, id+".log")
	_ = os.WriteFile(filepath.Join(state, id+".args"), []byte(strings.Join(args, "\n")), 0o600)
	history, histErr := os.ReadFile(histPath)
	enc := json.NewEncoder(os.Stdout)

	if o.resume != "" && histErr != nil {
		_ = enc.Encode(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true,
			"result": "No conversation found with session ID: " + id, "session_id": id})
		return 1
	}
	if o.sessionID != "" && histErr == nil {
		fmt.Fprintln(os.Stderr, "Error: Session ID "+id+" is already in use.")
		return 1
	}

	// Like the real CLI, a new session exists as soon as it starts.
	if o.sessionID != "" {
		if _, ok := d["NO_INIT"]; !ok {
			_ = os.WriteFile(histPath, nil, 0o600)
		}
	}
	// Like the real CLI, hook events may precede system/init.
	_ = enc.Encode(map[string]any{"type": "system", "subtype": "hook_started", "hook_event": "SessionStart"})
	if _, ok := d["NO_INIT"]; !ok {
		cwd, _ := os.Getwd()
		_ = enc.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": id, "model": o.model, "cwd": cwd,
			"permissionMode": o.permMode, "tools": []string{"Read", "Glob", "Grep"}})
	}
	if _, ok := d["MALFORMED"]; ok {
		fmt.Println("this is not json")
		fmt.Println(`{"type":`)
	}
	if _, ok := d["CHILD"]; ok {
		self, _ := os.Executable()
		c := exec.Command(self, "--fake-child", filepath.Join(state, id+".child"))
		c.Stdout = os.Stdout
		_ = c.Start()
	}
	if v, ok := d["BIGLINE"]; ok {
		n, _ := strconv.Atoi(v)
		_ = enc.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": strings.Repeat("x", n)}}}})
	}
	if v, ok := d["SPAM"]; ok {
		n, _ := strconv.Atoi(v)
		for i := 0; i < n; i++ {
			_ = enc.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": strings.Repeat("y", 1024)}}}})
		}
	}
	if v, ok := d["SLEEP"]; ok {
		dur, _ := time.ParseDuration(v)
		time.Sleep(dur)
	}
	if _, ok := d["NO_RESULT"]; ok {
		return 0
	}
	if v := d["TAB"]; v != "" {
		n, _ := strconv.ParseInt(v, 10, 64)
		chromeCall(enc, "navigate", n, "Navigated tab")
		if hasKey(d, "TAB_CLOSE") {
			chromeCall(enc, "tabs_close_mcp", n, "Closed tab")
		}
	}
	if strings.HasPrefix(prompt, "Housekeeping step from the server") {
		var closed []string
		if i := strings.Index(prompt, "tabId "); i >= 0 {
			for _, m := range regexp.MustCompile(`\d+`).FindAllString(strings.SplitN(prompt[i:], ".", 2)[0], -1) {
				n, _ := strconv.ParseInt(m, 10, 64)
				chromeCall(enc, "tabs_close_mcp", n, "Closed tab")
				closed = append(closed, m)
			}
		}
		_ = os.WriteFile(filepath.Join(state, id+".closed"), []byte(strings.Join(closed, ",")), 0o600)
	}

	// Persist the prompt so resumed sessions can recall it.
	f, err := os.OpenFile(histPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(strings.ReplaceAll(strings.TrimSpace(prompt), "\n", " ") + "\n")
		_ = f.Close()
	}

	// total_cost_usd is a running total for the session, as observed on the
	// real CLI: 0.0012 per turn here.
	turns := 1 + strings.Count(string(history), "\n")
	result := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": id,
		"duration_ms": 42, "total_cost_usd": 0.0012 * float64(turns), "num_turns": 1,
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 20}}
	switch {
	case d["ERROR"] != "":
		result["subtype"] = "error_during_execution"
		result["is_error"] = true
		result["result"] = strings.ReplaceAll(d["ERROR"], "_", " ")
	case hasKey(d, "MAX_TURNS"):
		result["subtype"] = "error_max_turns"
		result["is_error"] = true
	default:
		answer := fmt.Sprintf("Hello from fake Claude (model %s). You said: %s", o.model, strings.TrimSpace(prompt))
		if len(history) > 0 {
			answer += " | Earlier in this session: " + strings.ReplaceAll(strings.TrimSpace(string(history)), "\n", " / ")
		}
		if name := d["ENV"]; name != "" {
			if _, set := os.LookupEnv(name); set {
				answer += " | " + name + "=set"
			} else {
				answer += " | " + name + "=unset"
			}
		}
		if o.chrome {
			answer += " | chrome=on"
		}
		if o.systemPrompt != "" {
			answer += " | sysprompt=on"
		}
		if o.effort != "" {
			answer += " | effort=" + o.effort
		}
		if o.tools != "" {
			answer += " | tools=" + o.tools
		}
		if o.settingSources != "" {
			answer += " | sources=" + o.settingSources
		}
		_ = enc.Encode(map[string]any{"type": "assistant", "session_id": id, "message": map[string]any{"content": []map[string]any{{"type": "text", "text": answer}}}})
		result["result"] = answer
	}
	_ = enc.Encode(result)
	if v := d["EXIT"]; v != "" {
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

func hasKey(m map[string]string, k string) bool { _, ok := m[k]; return ok }

var toolSeq int

// chromeCall emits a Claude in Chrome tool_use and its tool_result.
func chromeCall(enc *json.Encoder, tool string, tab int64, result string) {
	toolSeq++
	id := fmt.Sprintf("toolu_fake_%d", toolSeq)
	_ = enc.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{
		{"type": "tool_use", "id": id, "name": "mcp__claude-in-chrome__" + tool, "input": map[string]any{"tabId": tab}}}}})
	_ = enc.Encode(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []map[string]any{
		{"type": "tool_result", "tool_use_id": id, "content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s %d", result, tab)}}}}}})
}

const helpText = `Usage: claude [options] [command] [prompt]

Options:
  -p, --print                      Print response and exit
  --output-format <format>         "text", "json", or "stream-json"
  --verbose                        Verbose output
  --model <model>                  Model alias or name
  --permission-mode <mode>         acceptEdits, bypassPermissions, default, dontAsk, plan
  --settings <file-or-json>        Additional settings file
  --session-id <uuid>              Use a specific session ID
  -r, --resume [sessionId]         Resume a conversation
  --setting-sources <sources>      Comma-separated setting sources (user, project, local)
  --strict-mcp-config              Only use MCP servers from --mcp-config
  --tools <tools...>               Built-in tools available to the model
  --bare                           Minimal mode
  --effort <level>                 Effort level for the current session (low, medium, high, xhigh, max)
  --append-system-prompt <prompt>  Append a system prompt to the default system prompt
  --chrome                         Enable Claude in Chrome
  --no-chrome                      Disable Claude in Chrome
  -v, --version                    Output the version number
`
