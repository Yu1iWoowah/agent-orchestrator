package opencodev2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/opencode"
	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// DataHome returns the XDG_DATA_HOME OpenCode 2 is launched with after
// preserving any pre-isolation OpenCode store. Its database and sessions live
// under <data home>/opencode-v2-home/opencode.
func DataHome(ctx context.Context) (string, error) { return opencode.PrepareV2DataHome(ctx) }

// SetDataHome pins both OpenCode store selectors, including in session overrides.
func SetDataHome(env map[string]string, home string) {
	env["XDG_DATA_HOME"] = home
	env["OPENCODE_DB"] = opencode.V2DatabaseName
}

// LaunchDataHome also syncs provider credentials changed since AO's initial
// one-time store copy. Failure must not block an already-authenticated isolated
// OpenCode installation (or an installation with no source credentials).
func LaunchDataHome(ctx context.Context, binary, workDir, nativeID string, env map[string]string) (string, error) {
	home, err := sessionDataHome(ctx, binary, nativeID, env)
	if err != nil {
		return "", err
	}
	budget := 15 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		budget = min(budget, remaining/2, remaining-3*time.Second)
		if budget <= 0 {
			return home, ctx.Err()
		}
	}
	syncCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if err := opencode.SyncV2Credentials(syncCtx, binary, home, workDir, env); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		slog.WarnContext(ctx, "opencode-v2: could not sync provider credentials", "error", err)
	}
	return home, ctx.Err()
}

// sessionDataHome returns the OpenCode 2 data home for a session, first
// importing the session from a previous database when its env names one.
func sessionDataHome(ctx context.Context, binary, id string, env map[string]string) (string, error) {
	home, err := DataHome(ctx)
	database := launchEnv(env, "OPENCODE_DB")
	if err != nil || id == "" || database == "" || database == opencode.V2DatabaseName || database == ":memory:" {
		return home, err
	}
	lock, err := datadirlock.AcquireNamed(ctx, home, sessionImportLock, time.Minute)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Release() }()
	snapshot, err := opencode.V2SessionSnapshot(ctx, home, database, id)
	if err != nil || snapshot == "" {
		return home, err
	}
	defer func() { _ = os.RemoveAll(snapshot) }()
	private := map[string]string{"OPENCODE_CONFIG_PROJECT_DISABLE": "1", "OPENCODE_DATA_DIR": ""}
	doc, err := runSessionCommand(ctx, binary, snapshot, snapshot, private, "session", "export", id, "--standalone")
	if err != nil {
		return "", errors.Errorf("opencode-v2: export previous session: %w", err)
	}
	if got, err := ExportedSessionID(doc); err != nil || got != id {
		return "", errors.Errorf("opencode-v2: previous database did not export session %q", id)
	}
	file := filepath.Join(snapshot, "session.json")
	if err := os.WriteFile(file, doc, 0o600); err != nil {
		return "", err
	}
	if _, err := runSessionCommand(ctx, binary, home, home, private, sessionImportArgs(doc, file)...); err != nil {
		return "", errors.Errorf("opencode-v2: preserve previous session: %w", err)
	}
	return home, nil
}

var sessionIDPattern = regexp.MustCompile(`^ses_[A-Za-z0-9]{1,64}$`)

const sessionImportLock = ".opencode-session-import.lock"

func sessionImportArgs(doc []byte, file string) []string {
	var parsed struct {
		Info struct {
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"info"`
	}
	args := []string{"session", "import", file, "--standalone"}
	if json.Unmarshal(doc, &parsed) == nil && parsed.Info.Location.Directory != "" {
		args = []string{"session", "import", file, "--directory", parsed.Info.Location.Directory, "--standalone"}
	}
	return args
}

// ExportedSessionID is the session id a `session export` document names.
func ExportedSessionID(data []byte) (string, error) {
	var doc struct {
		Info struct {
			ID string `json:"id"`
		} `json:"info"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || !sessionIDPattern.MatchString(doc.Info.ID) {
		return "", errors.Errorf("opencode-v2: not a session export document")
	}
	return doc.Info.ID, nil
}

func runSessionCommand(ctx context.Context, binary, home, dir string, env map[string]string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := aoprocess.CommandContext(ctx, binary, args...)
	aoprocess.ConfigureTreeCancellation(cmd)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, opencode.V2StoreEnv(home)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &runError{args: args, err: err, stderr: string(bytes.TrimSpace(stderr.Bytes()))}
	}
	return out, nil
}

// runError is a failed opencode command, with what it wrote to stderr.
type runError struct {
	args   []string
	err    error
	stderr string
}

func (e *runError) Error() string {
	return fmt.Sprintf("opencode-v2: %s %s: %v: %s", e.args[0], e.args[1], e.err, e.stderr)
}

func (e *runError) Unwrap() error { return e.err }
