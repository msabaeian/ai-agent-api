package process

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Registry records live agent process groups on disk so a restarted worker
// can terminate groups orphaned by a crash. It complements Linux Pdeathsig
// and is the only orphan protection on macOS.
type Registry struct {
	dir string
	exe string
}

// NewRegistry creates the directory (0700) and returns a registry. exe is the
// executable base name used to avoid killing an unrelated reused PID.
func NewRegistry(dir, exe string) (*Registry, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	return &Registry{dir: dir, exe: filepath.Base(exe)}, nil
}

func (r *Registry) file(pgid int) string {
	return filepath.Join(r.dir, "pgid-"+strconv.Itoa(pgid))
}

// Add records a group.
func (r *Registry) Add(pgid int) {
	if r == nil {
		return
	}
	if err := os.WriteFile(r.file(pgid), []byte(r.exe), 0o600); err != nil {
		slog.Warn("record process group", "err", err)
	}
}

// Remove forgets a group.
func (r *Registry) Remove(pgid int) {
	if r == nil {
		return
	}
	_ = os.Remove(r.file(pgid))
}

// KillStale terminates every recorded group whose leader still looks like
// the agent executable, then clears the records. It returns the number of
// groups signalled.
func (r *Registry) KillStale() int {
	if r == nil {
		return 0
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return 0
	}
	killed := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "pgid-") {
			continue
		}
		pgid, err := strconv.Atoi(strings.TrimPrefix(name, "pgid-"))
		if err != nil || pgid <= 1 {
			_ = os.Remove(filepath.Join(r.dir, name))
			continue
		}
		exe, _ := os.ReadFile(filepath.Join(r.dir, name))
		if GroupAlive(pgid) && leaderMatches(pgid, string(exe)) {
			if err := KillGroup(pgid); err == nil {
				killed++
				slog.Warn("terminated orphaned agent process group", "pgid", pgid)
			}
		}
		_ = os.Remove(filepath.Join(r.dir, name))
	}
	return killed
}

// leaderMatches checks the group leader's command name with ps, which works
// on both Linux and macOS. If the leader is gone but members remain, the
// group is still considered ours.
func leaderMatches(pgid int, exe string) bool {
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pgid)).Output()
	if err != nil {
		// Leader exited; remaining members still carry our process group.
		return true
	}
	comm := filepath.Base(strings.TrimSpace(string(out)))
	if exe == "" {
		return false
	}
	return comm == exe || strings.HasPrefix(exe, comm) || strings.HasPrefix(comm, exe)
}

// WithExecutable returns a registry sharing the same state directory that
// records exe as the expected leader name, for a second provider CLI.
func (r *Registry) WithExecutable(exe string) *Registry {
	if r == nil {
		return nil
	}
	return &Registry{dir: r.dir, exe: filepath.Base(exe)}
}
