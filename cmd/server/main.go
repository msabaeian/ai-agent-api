// Command agent-server runs the Go agent REST API, the execution worker and
// local administrative commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/agent/claude"
	"github.com/msabawellis/go-ai-agent/internal/agent/opencode"
	"github.com/msabawellis/go-ai-agent/internal/app"
	"github.com/msabawellis/go-ai-agent/internal/auth"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/storage"
)

var version = "dev"

const usage = `agent-server - REST service that runs agent CLIs (Claude Code and opencode)

Usage:
  agent-server serve      [--config FILE]   run the HTTP API (and scheduler)
  agent-server worker     [--config FILE]   run the execution worker on the IPC socket
  agent-server check-config [--config FILE] validate configuration and exit
  agent-server check-cli  [--config FILE]   verify the installed agent CLIs support the flags used
  agent-server bans list|remove <ip>|clear [--config FILE]
  agent-server sessions blocked [--config FILE]
  agent-server sessions resolve <session-id> [--new-native] [--config FILE]
  agent-server backup <dest-file> [--config FILE]
  agent-server version

Common flags:
  --config FILE      configuration file (default $AGENT_SERVER_CONFIG or configs/config.local.yaml)
  --log-format F     text or json (default json)
  --log-level L      debug, info, warn, error (default info)
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type common struct {
	config    string
	logFormat string
	logLevel  string
}

func flags(name string, c *common) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	def := os.Getenv("AGENT_SERVER_CONFIG")
	if def == "" {
		def = "configs/config.local.yaml"
	}
	fs.StringVar(&c.config, "config", def, "configuration file")
	fs.StringVar(&c.logFormat, "log-format", "json", "text or json")
	fs.StringVar(&c.logLevel, "log-level", "info", "log level")
	return fs
}

// parseInterspersed lets flags appear after positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func logger(c common) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(c.logLevel))
	opts := &slog.HandlerOptions{Level: lvl}
	var h slog.Handler
	if c.logFormat == "text" {
		h = slog.NewTextHandler(os.Stderr, opts)
	} else {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	return slog.New(h)
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(out, usage)
		return errors.New("missing command")
	}
	cmd, rest := args[0], args[1:]
	var c common
	fs := flags(cmd, &c)
	switch cmd {
	case "version", "--version":
		fmt.Fprintln(out, "agent-server", version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	}
	pos, err := parseInterspersed(fs, rest)
	if err != nil {
		return err
	}
	if cmd == "sessions" || cmd == "bans" {
		// handled below; "--new-native" is parsed manually.
		_ = pos
	}
	log := logger(c)
	slog.SetDefault(log)

	switch cmd {
	case "serve":
		cfg, err := config.Load(c.config)
		if err != nil {
			return err
		}
		ctx, stop := signalContext()
		defer stop()
		return app.Serve(ctx, cfg, log)
	case "worker":
		cfg, err := config.Load(c.config)
		if err != nil {
			return err
		}
		if cfg.Workers.Socket == "" {
			return errors.New("workers.socket must be set to run a separate worker")
		}
		ctx, stop := signalContext()
		defer stop()
		return app.RunWorker(ctx, cfg, log)
	case "check-config":
		cfg, err := config.Load(c.config)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "configuration OK: %s\nprojects: %s\nprofiles: %s\n", cfg.Path(), strings.Join(cfg.ProjectNames(), ", "), strings.Join(cfg.ProfileNames(), ", "))
		if _, err := auth.LoadToken(cfg.Auth); err != nil {
			fmt.Fprintf(out, "warning: API token not available: %v\n", err)
		}
		return nil
	case "check-cli":
		cfg, err := config.Load(c.config)
		if err != nil {
			return err
		}
		return checkCLI(out, cfg)
	case "bans":
		return bans(out, c, pos)
	case "sessions":
		return sessions(out, c, pos, rest)
	case "backup":
		if len(pos) != 1 {
			return errors.New("usage: agent-server backup <dest-file>")
		}
		store, err := openStore(c)
		if err != nil {
			return err
		}
		defer func() { _ = store.Close() }()
		if err := store.Backup(context.Background(), pos[0]); err != nil {
			return err
		}
		fmt.Fprintln(out, "backup written to", pos[0])
		return nil
	default:
		fmt.Fprint(out, usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func openStore(c common) (*storage.Store, error) {
	cfg, err := config.Load(c.config)
	if err != nil {
		return nil, err
	}
	return storage.Open(cfg.Database.Path, cfg.Database.BusyTimeout.D())
}

func checkCLI(out io.Writer, cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var problems []string
	if *cfg.Providers.Claude.Enabled {
		if err := checkClaude(ctx, out, cfg); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if *cfg.Providers.Opencode.Enabled {
		if err := checkOpencode(ctx, out, cfg); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func checkClaude(ctx context.Context, out io.Writer, cfg *config.Config) error {
	browser := false
	var tools []string
	for _, prof := range cfg.PermissionProfiles {
		browser = browser || (prof.Browser && prof.ClaudeCodeConfig != "" && cfg.Providers.Claude.BrowserEnabled)
		if len(prof.Tools) > 0 {
			tools = prof.Tools
		}
	}
	r, err := claude.CheckCLI(ctx, cfg.Providers.Claude.Executable, claude.FlagsInUse(claude.OptionsFromConfig(cfg.Providers.Claude, "x", tools), browser))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "claude: %s\nversion: %s\n", r.Executable, r.Version)
	for _, f := range r.MissingOptional {
		fmt.Fprintf(out, "missing: configured flag %s not found in --help\n", f)
	}
	for _, f := range r.Hidden {
		fmt.Fprintf(out, "note: %s is passed but not listed in --help (confirmed working on CLI 2.1.325)\n", f)
	}
	for _, f := range r.MissingRequired {
		fmt.Fprintf(out, "missing: %s not found in --help\n", f)
	}
	if len(r.MissingRequired) > 0 || len(r.MissingOptional) > 0 {
		return errors.New("installed claude CLI may be incompatible with this configuration")
	}
	fmt.Fprintln(out, "claude: all flags used by the adapter appear in --help")
	return nil
}

func checkOpencode(ctx context.Context, out io.Writer, cfg *config.Config) error {
	oc := cfg.Providers.Opencode
	r, err := opencode.CheckCLI(ctx, oc.Executable, opencode.FlagsInUse(opencode.OptionsFromConfig(oc), len(oc.EffortLevels) > 0))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "opencode: %s\nversion: %s\n", r.Executable, r.Version)
	for _, f := range r.MissingOptional {
		fmt.Fprintf(out, "missing: configured flag %s not found in opencode help\n", f)
	}
	for _, f := range r.MissingRequired {
		fmt.Fprintf(out, "missing: %s not found in opencode run --help\n", f)
	}
	if len(r.MissingRequired) > 0 || len(r.MissingOptional) > 0 {
		return errors.New("installed opencode CLI may be incompatible with this configuration")
	}
	fmt.Fprintln(out, "opencode: all flags used by the adapter appear in its help")
	return nil
}

func bans(out io.Writer, c common, pos []string) error {
	if len(pos) == 0 {
		return errors.New("usage: agent-server bans list|remove <ip>|clear")
	}
	store, err := openStore(c)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	switch pos[0] {
	case "list":
		list, err := store.ListBans(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "IP\tFAILED\tACTIVE\tEXPIRES\tREASON")
		now := time.Now()
		for _, b := range list {
			exp := "-"
			if b.ExpiresAt != nil {
				exp = b.ExpiresAt.Local().Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "%s\t%d\t%t\t%s\t%s\n", b.IP, b.FailedAttempts, b.Active(now), exp, b.Reason)
		}
		return tw.Flush()
	case "remove":
		if len(pos) != 2 {
			return errors.New("usage: agent-server bans remove <ip>")
		}
		ip, err := auth.NormalizeIP(pos[1])
		if err != nil {
			return fmt.Errorf("invalid IP address %q", pos[1])
		}
		ok, err := store.RemoveBan(ctx, ip.String())
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no ban for %s", ip)
		}
		fmt.Fprintln(out, "removed ban for", ip)
		return nil
	case "clear":
		n, err := store.ClearBans(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "cleared %d bans\n", n)
		return nil
	}
	return fmt.Errorf("unknown bans command %q", pos[0])
}

func sessions(out io.Writer, c common, pos, raw []string) error {
	newNative := false
	var args []string
	for _, p := range pos {
		if p == "--new-native" || p == "-new-native" {
			newNative = true
			continue
		}
		args = append(args, p)
	}
	for _, r := range raw {
		if r == "--new-native" {
			newNative = true
		}
	}
	if len(args) == 0 {
		return errors.New("usage: agent-server sessions blocked | resolve <session-id> [--new-native]")
	}
	store, err := openStore(c)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	switch args[0] {
	case "blocked":
		list, err := store.ListBlockedSessions(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SESSION\tNATIVE\tUPDATED\tREASON")
		for _, s := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.ID, s.NativeState, s.UpdatedAt.Local().Format(time.RFC3339), s.BlockedReason)
		}
		return tw.Flush()
	case "resolve":
		if len(args) != 2 {
			return errors.New("usage: agent-server sessions resolve <session-id> [--new-native]")
		}
		nativeID := ""
		if newNative {
			sess, err := store.GetSession(ctx, args[1])
			if err != nil {
				return err
			}
			// Claude takes a server-chosen ID; opencode assigns its own.
			cfg, err := config.Load(c.config)
			if err != nil {
				return err
			}
			if v, ok := cfg.Provider(sess.Provider); !ok || v.PresetSessionID {
				nativeID = uuid.NewString()
			}
		}
		if err := store.ResolveSession(ctx, args[1], newNative, nativeID); err != nil {
			return err
		}
		if newNative {
			fmt.Fprintln(out, "session unblocked; the next job starts a fresh native session (earlier history is not carried over)")
		} else {
			fmt.Fprintln(out, "session unblocked; queued jobs will resume the existing native session")
		}
		return nil
	}
	return fmt.Errorf("unknown sessions command %q", args[0])
}
