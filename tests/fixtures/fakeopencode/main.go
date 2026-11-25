// Command fakeopencode imitates the parts of `opencode run --format json`
// the adapter uses, for tests. The prompt comes from stdin (or after --).
// Directives in the prompt change its behaviour:
//
//	FAKE_SLEEP=2s     wait before answering (honours SIGTERM)
//	FAKE_ERROR=type   emit an error event {"type":type,"message":...} (2.4.1 shape)
//	FAKE_OLDERROR=N   emit a 1.x-style error event {"name":N,"data":{...}}
//	FAKE_STATUS=429   HTTP status code for FAKE_OLDERROR
//	FAKE_MAX_STEPS    answer with the 2.4.1 step-limit message
//	FAKE_EXIT=3       exit with this status at the end
//	FAKE_ENV=NAME     report whether NAME is set
//	FAKE_NO_SESSION   omit sessionID from every event
//	FAKE_TOOLS_ONLY   end with a tool-calls step and no text
//	FAKE_MALFORMED    print a non-JSON line first
//
// Sessions are stored under $FAKE_OPENCODE_STATE (default
// $HOME/.fake-opencode) as <id>.log.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:])) }

var directive = regexp.MustCompile(`FAKE_([A-Z_]+)(?:=(\S+))?`)

type opts struct {
	format, model, session, agent, variant string
	standalone                             bool
	message                                []string
}

func parse(args []string) (opts, error) {
	var o opts
	if len(args) == 0 || args[0] != "run" {
		return o, fmt.Errorf("expected run subcommand")
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		val := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("flag %s needs a value", a)
			}
			i++
			return args[i], nil
		}
		var err error
		switch a {
		case "--format":
			o.format, err = val()
		case "--model", "-m":
			o.model, err = val()
		case "--session", "-s":
			o.session, err = val()
		case "--agent":
			o.agent, err = val()
		case "--standalone":
			o.standalone = true
		case "--":
			o.message = append(o.message, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(a, "-") {
				return o, fmt.Errorf("unknown flag %s", a)
			}
			o.message = append(o.message, a)
		}
		if err != nil {
			return o, err
		}
	}
	return o, nil
}

func newID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "ses_" + hex.EncodeToString(b)
}

func run(args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("2.0.0-fake")
		return 0
	}
	if len(args) >= 1 && args[0] == "--help" {
		fmt.Println("opencode [command]\n  --standalone  run with a private server\n  run [message..]  run opencode with a message")
		return 0
	}
	if len(args) == 2 && args[0] == "run" && args[1] == "--help" {
		fmt.Println("opencode run [flags] [<message...>]\n  --continue, -c\n  --session, -s string\n  --model, -m string  Model to use in the format provider/model#variant\n  --agent string\n  --format choice\n  --auto\nGLOBAL FLAGS (also accepted after run)\n  --standalone")
		return 0
	}
	o, err := parse(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		return 1
	}
	prompt := strings.Join(o.message, " ")
	if prompt == "" {
		b, _ := io.ReadAll(os.Stdin)
		prompt = string(b)
	}
	if strings.TrimSpace(prompt) == "" {
		fmt.Fprintln(os.Stderr, "Error: You must provide a message")
		return 1
	}
	if m, v, ok := strings.Cut(o.model, "#"); ok {
		o.model, o.variant = m, v
	}
	if o.format != "json" || o.model == "" {
		fmt.Fprintln(os.Stderr, "Error: test fake needs --format json and --model")
		return 1
	}
	d := map[string]string{}
	for _, m := range directive.FindAllStringSubmatch(prompt, -1) {
		d[m[1]] = m[2]
	}
	_, noSession := d["NO_SESSION"]

	state := os.Getenv("FAKE_OPENCODE_STATE")
	if state == "" {
		state = filepath.Join(os.Getenv("HOME"), ".fake-opencode")
	}
	_ = os.MkdirAll(state, 0o700)
	id := o.session
	var history []byte
	if id != "" {
		if !strings.HasPrefix(id, "ses") {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "error", "sessionID": "",
				"error": map[string]any{"type": "unknown", "message": "Expected a string starting with \"ses\""}})
			return 1
		}
		// Like 2.4.1, an unknown ses_ ID creates that session.
		history, _ = os.ReadFile(filepath.Join(state, id+".log"))
	} else {
		id = newID()
	}
	histPath := filepath.Join(state, id+".log")
	_ = os.WriteFile(filepath.Join(state, id+".args"), []byte(strings.Join(args, "\n")), 0o600)
	_ = os.WriteFile(filepath.Join(state, id+".config"), []byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), 0o600)

	enc := json.NewEncoder(os.Stdout)
	sid := id
	if noSession {
		sid = ""
	}
	emit := func(typ string, part map[string]any) {
		ev := map[string]any{"type": typ, "timestamp": time.Now().UnixMilli(), "sessionID": sid}
		if part != nil {
			part["sessionID"] = sid
			ev["part"] = part
		}
		_ = enc.Encode(ev)
	}
	if _, ok := d["MALFORMED"]; ok {
		fmt.Println("not json")
	}
	if v, ok := d["SLEEP"]; ok {
		dur, _ := time.ParseDuration(v)
		time.Sleep(dur)
	}
	if typ := d["ERROR"]; typ != "" {
		_ = enc.Encode(map[string]any{"type": "retry", "sessionID": sid, "attempt": 2, "error": map[string]any{"type": typ, "message": "retrying"}})
		_ = enc.Encode(map[string]any{"type": "error", "sessionID": sid, "error": map[string]any{"type": typ, "message": "fake failure: " + typ}})
		return 1
	}
	if name := d["OLDERROR"]; name != "" {
		status, _ := strconv.Atoi(d["STATUS"])
		_ = enc.Encode(map[string]any{"type": "error", "sessionID": sid, "error": map[string]any{
			"name": name, "data": map[string]any{"message": "fake failure: " + name, "statusCode": status}}})
		return 1
	}
	f, err := os.OpenFile(histPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(strings.ReplaceAll(strings.TrimSpace(prompt), "\n", " ") + "\n")
		_ = f.Close()
	}

	tokens := func() map[string]any {
		return map[string]any{"input": 10, "output": 15, "reasoning": 5, "cache": map[string]any{"read": 0, "write": 0}}
	}
	// Step 1: a tool call.
	emit("step_start", map[string]any{"type": "step-start"})
	emit("tool_use", map[string]any{"type": "tool", "tool": "read", "callID": "call_1",
		"state": map[string]any{"status": "completed", "input": map[string]any{"filePath": "README.md"}, "output": "ok"}})
	emit("step_finish", map[string]any{"type": "step-finish", "reason": "tool-calls", "cost": 0.0005, "tokens": tokens()})
	if _, ok := d["TOOLS_ONLY"]; ok {
		return exit(d)
	}
	// Step 2: the answer.
	emit("step_start", map[string]any{"type": "step-start"})
	answer := fmt.Sprintf("Hello from fake opencode (model %s). You said: %s", o.model, strings.TrimSpace(prompt))
	if len(history) > 0 {
		answer += " | Earlier in this session: " + strings.ReplaceAll(strings.TrimSpace(string(history)), "\n", " / ")
	}
	if o.variant != "" {
		answer += " | variant=" + o.variant
	}
	if o.agent != "" {
		answer += " | agent=" + o.agent
	}
	if o.standalone {
		answer += " | standalone=on"
	}
	if name := d["ENV"]; name != "" {
		if _, set := os.LookupEnv(name); set {
			answer += " | " + name + "=set"
		} else {
			answer += " | " + name + "=unset"
		}
	}
	if _, ok := d["MAX_STEPS"]; ok {
		answer = "**Maximum steps for this agent have been reached — I was unable to complete the task.**"
	}
	emit("text", map[string]any{"type": "text", "text": answer})
	emit("step_finish", map[string]any{"type": "step-finish", "reason": "stop", "cost": 0.0005, "tokens": tokens()})
	return exit(d)
}

func exit(d map[string]string) int {
	if v := d["EXIT"]; v != "" {
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}
