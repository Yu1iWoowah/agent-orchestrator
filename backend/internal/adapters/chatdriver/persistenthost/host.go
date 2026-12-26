// Package persistenthost keeps a provider stdio process alive while AO's daemon
// is replaced. Raw protocols are forwarded unchanged. ACP uses a small relay
// that preserves connection-scoped initialization, session, request-correlation,
// and in-flight prompt state across daemon attachments.
package persistenthost

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/processalive"
	"github.com/aoagents/agent-orchestrator/backend/internal/processscope"
)

const (
	// ProtocolVersion fences daemon/host control-plane compatibility.
	ProtocolVersion  = 1
	maxDetachedBytes = 32 << 20
	startupTimeout   = 10 * time.Second
	// Host hello is local control-plane I/O and must not stall daemon recovery.
	handshakeTimeout = time.Second
	// A stopped provider gets providerStdinGrace (providerQuickGrace for a quick
	// stop) to exit on stdin closing, then SIGTERM, then a kill at the deadline.
	providerStdinGrace   = time.Second
	providerQuickGrace   = 300 * time.Millisecond
	providerStopDeadline = 3 * time.Second
	// After the provider exits, its output gets this long before the pipes are
	// closed on a descendant that still holds them.
	providerPipeDrainDelay = 2 * time.Second
	// detachedLimit is how long a host runs with no controller attached.
	detachedLimit = 30 * time.Minute
)

var detachedCheckInterval = 5 * time.Second

// Protocol selects the provider-wire behavior owned by the host.
type Protocol string

const (
	// ProtocolRaw preserves the original newline-delimited forwarding profile.
	ProtocolRaw Protocol = ""
	// ProtocolACP enables the host-owned ACP correlation and replay profile.
	ProtocolACP Protocol = "acp"
	// ProtocolUnreal preserves Unreal Agent's AO-private JSONL stream while
	// fencing ownership with the same stable launch identity used by ACP hosts.
	ProtocolUnreal Protocol = "unreal"

	// ACPPromptResultMethod is an AO-private notification emitted when an ACP
	// prompt finishes after the daemon attachment that issued it has gone away.
	ACPPromptResultMethod = "_ao/persistent_prompt_result"
	// ACPPromptAckMethod acknowledges that AO durably committed a replayed prompt
	// result, allowing the host to discard its prompt journal.
	ACPPromptAckMethod = "_ao/persistent_prompt_ack"
	// ACPUnpromptedAckMethod releases unsolicited frames through a committed
	// terminal event, without releasing any in-flight prompt's journal.
	ACPUnpromptedAckMethod = "_ao/persistent_unprompted_ack"
	// ACPUnpromptedMetaKey marks notifications emitted outside session/prompt.
	ACPUnpromptedMetaKey = "ao.unprompted"
	// ACPInteractionCommandMethod records a user interaction decision in the host
	// before the daemon releases the blocked ACP responder.
	ACPInteractionCommandMethod = "_ao/persistent_interaction_command"
	// ACPRequestIDMetaKey carries one host-stable identity on replayable
	// provider-to-client requests such as permissions and elicitations.
	ACPRequestIDMetaKey = "ao.persistentRequestId"
	// ACPInitialPermissionsMetaKey records the process-launch approval policy,
	// which can differ from mutable session settings after reconnect.
	ACPInitialPermissionsMetaKey = "ao.initialPermissions"
	// ACPSteerPromptMetaKey marks a session/prompt that steers the running turn
	// (acp.SteerPrompt). The host admits it while the turn's prompt is active,
	// and the turn's result is the answer of the last of its prompts to return.
	ACPSteerPromptMetaKey = "ao.steerPrompt"
	// ACPReplacePendingResultMetaKey atomically replaces a matching pending result receipt on continuation.
	ACPReplacePendingResultMetaKey = "ao.replacePendingResultEventId"
	// ACPSteerKeepsTurnMetaKey also marks a steer prompt that the agent answers
	// at once while the turn's earlier prompt keeps the work, as Hermes'
	// `/steer` command is. Its answer is never the turn's result: the turn
	// ends with the answer of its last other prompt, success or failure.
	ACPSteerKeepsTurnMetaKey = "ao.steerKeepsTurn"
	// ACPChildSessionMetaKey marks a session/load of a subagent's own session,
	// which AO opens beside the conversation's to follow the child's work. The
	// host's session stays the conversation's, so a reattach resumes the parent.
	ACPChildSessionMetaKey = "ao.childSession"
	// ACPSteerTurnEndedDataKey is set in the error data of a steer prompt the
	// host refused because the turn it was meant for had already ended. The
	// agent never saw it, so the guidance can go as a new turn.
	ACPSteerTurnEndedDataKey = "ao.steerTurnEnded"
	// ACPPromptHandoffMethod is an AO-private notification carrying the
	// non-final answer of a prompt an earlier daemon attachment sent, such as
	// a running prompt handing the turn to a steer prompt. The reattached
	// controller has no request of its own to match it to.
	ACPPromptHandoffMethod = "_ao/persistent_prompt_handoff"
	// ACPClientStateMethod is an AO-private notification asking the host to
	// keep a controller's state for a session (params: sessionId, state). The
	// host hands the latest one to the next controller in ACPState.ClientState
	// and never forwards it to the agent.
	ACPClientStateMethod = "_ao/persistent_client_state"
)

var (
	// ErrAttached reports that another daemon controller owns the host.
	ErrAttached = errors.New("chat host already has a controller")
	// ErrUnauthorized reports an invalid host capability.
	ErrUnauthorized = errors.New("chat host authentication failed")
	// ErrIncompatible reports a control-plane or provider-ownership mismatch.
	ErrIncompatible = errors.New("chat host incompatible")
	// ErrHostExists reports an atomic per-session launch-lock conflict.
	ErrHostExists = errors.New("chat host already exists")
	// ErrOwnershipInconclusive means a descriptor or live host exists, but this
	// client could not prove that it is safe to replace. Callers must preserve the
	// durable session rather than treating the failed attachment as provider death.
	ErrOwnershipInconclusive = errors.New("chat host ownership is inconclusive")
	// ErrNotRunning means a reconnect-only probe found no surviving host.
	ErrNotRunning = errors.New("chat host is not running")
)

// Descriptor is the private connection record published by a running host.
type Descriptor struct {
	StopConfirmation     bool      `json:"stopConfirmation,omitempty"`
	Version              int       `json:"version"`
	SessionID            string    `json:"sessionId"`
	Protocol             Protocol  `json:"protocol,omitempty"`
	OwnershipFingerprint string    `json:"ownershipFingerprint,omitempty"`
	Address              string    `json:"address"`
	Token                string    `json:"token"`
	PID                  int       `json:"pid"`
	StartedAt            time.Time `json:"startedAt"`
	// BootID names the boot the host started in; empty for hosts started
	// before it was recorded.
	BootID          string `json:"bootId,omitempty"`
	ProcessIdentity string `json:"processIdentity,omitempty"`
}

// SharedHostsEnabled is the one switch for hosts shared between sessions
// (#11243). The Claude and Codex launches ask for a shared host only while it
// is true; it stays false in this fork until sharing is enabled on purpose. It
// is not a setting.
const SharedHostsEnabled = false

// Config identifies one provider process and its AO session ownership.
type Config struct {
	ShareCodex           bool
	newSession           *poolRequest
	ReconnectOnly        bool
	SessionID            string
	DataDir              string
	Workdir              string
	Env                  []string
	Argv                 []string
	Protocol             Protocol
	OwnershipFingerprint string
	Prepare              func(context.Context) (PreparedProvider, error)
}

// PreparedProvider is resolved only when no compatible live host can be
// adopted. This keeps launch-only credential rotation out of reconnects.
type PreparedProvider struct {
	ShareClaude bool
	Env         []string
	Argv        []string
}

// ACPState is the connection-scoped state needed to reconstruct an ACP client
// without initializing or resuming the same live provider a second time.
type ACPState struct {
	InitialPermissions     string          `json:"initialPermissions,omitempty"`
	InitializeResult       json.RawMessage `json:"initializeResult,omitempty"`
	SessionResult          json.RawMessage `json:"sessionResult,omitempty"`
	SessionID              string          `json:"sessionId,omitempty"`
	BrowserCapability      string          `json:"browserCapability,omitempty"`
	AOMCPURL               string          `json:"aoMcpUrl,omitempty"`
	ActivePrompt           bool            `json:"activePrompt,omitempty"`
	ActiveCompaction       bool            `json:"activeCompaction,omitempty"`
	PendingCompaction      bool            `json:"pendingCompaction,omitempty"`
	PendingResultEventID   string          `json:"pendingResultEventId,omitempty"`
	RetainUnpromptedEvents bool            `json:"retainUnpromptedEvents,omitempty"`
	// AvailableCommands is the latest available_commands_update catalog for
	// SessionID. Adapters announce it once, as a notification after session
	// setup, so a controller that reattaches later would otherwise never see it.
	AvailableCommands json.RawMessage `json:"availableCommands,omitempty"`
	// KeepsClientState says the host keeps ACPClientStateMethod. A host from
	// before it forwards the notification to the agent, so a controller sends
	// it only when this is set.
	KeepsClientState bool `json:"keepsClientState,omitempty"`
	// ReplacesPendingResult says the host supports atomic ACPReplacePendingResultMetaKey handoffs.
	ReplacesPendingResult bool `json:"replacesPendingResult,omitempty"`
	// ClientState is the latest state a controller asked the host to keep for
	// SessionID: what it learned from the agent's frames and needs to read
	// later ones, such as the subagents the agent announced.
	ClientState json.RawMessage `json:"clientState,omitempty"`
}

// Transport is one authenticated attachment to a persistent provider host.
type Transport struct {
	Delivery *DeliveryClient

	LaunchCapabilityVerifier string
	SharedCodex              bool
	SharedClaude             bool
	Stdin                    io.WriteCloser
	Stdout                   io.Reader
	Reconnected              bool
	NextRequestID            int64
	AOMCPURL                 string
	ActiveTurn               bool
	ActiveTurnThreads        []string
	HasDetachedReplay        bool
	ACPState                 *ACPState
}

type hello struct {
	NewSession *poolRequest `json:"newSession,omitempty"`
	Version    int          `json:"version"`
	Token      string       `json:"token"`
	Action     string       `json:"action"`
	// QuickStop on a shutdown: see ShutdownQuick.
	QuickStop  bool                       `json:"quickStop,omitempty"`
	Deliveries []ports.ChatDeliveryLookup `json:"deliveries,omitempty"`
}

type helloResponse struct {
	CompactionScope ports.ChatCompactionScope    `json:"compactionScope,omitempty"`
	Deliveries      []domain.ChatDeliveryReceipt `json:"deliveries,omitempty"`

	LaunchCapabilityVerifier string    `json:"launchCapabilityVerifier,omitempty"`
	ProviderStopped          bool      `json:"providerStopped,omitempty"`
	SharedClaude             bool      `json:"sharedClaude,omitempty"`
	SharedCodex              bool      `json:"sharedCodex,omitempty"`
	OK                       bool      `json:"ok"`
	Error                    string    `json:"error,omitempty"`
	NextRequestID            int64     `json:"nextRequestId,omitempty"`
	AOMCPURL                 string    `json:"aoMcpUrl,omitempty"`
	ActiveTurn               bool      `json:"activeTurn,omitempty"`
	ActiveTurnThreads        []string  `json:"activeTurnThreads,omitempty"`
	HasDetachedReplay        bool      `json:"hasDetachedReplay,omitempty"`
	ACPState                 *ACPState `json:"acpState,omitempty"`
}

func hostDir(dataDir, sessionID string) (string, error) {
	if sessionID == "" || filepath.Base(sessionID) != sessionID || strings.ContainsAny(sessionID, `/\\`) {
		return "", errors.New("invalid chat host session id")
	}
	if !filepath.IsAbs(dataDir) {
		return "", errors.New("chat host data dir must be absolute")
	}
	return filepath.Join(dataDir, "chat-hosts", sessionID), nil
}

func descriptorPath(dataDir, sessionID string) (string, error) {
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "host.json"), nil
}

func lockPath(dataDir, sessionID string) (string, error) {
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "host.lock"), nil
}

// Each detached host gets its own spawn record, named by its PID and available
// process identity, so cleanup leaves later launches' records alone.
const spawnRecordPrefix = "host.spawn-"

const waitForSpawnRecordEnv = "AO_CHAT_HOST_WAIT_FOR_SPAWN_RECORD"

func startDetachedHost(cmd *exec.Cmd, cfg Config) error {
	read, notify, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create detached chat host startup pipe: %w", err)
	}
	defer func() { _ = notify.Close() }()
	cmd.Stdin = read
	env := cmd.Env
	if env == nil {
		env = cmd.Environ()
	}
	cmd.Env = append(slices.Clip(env), waitForSpawnRecordEnv+"=1")
	startErr := cmd.Start()
	// Let the notification fail if the child has already closed its end.
	_ = read.Close()
	if startErr != nil {
		return fmt.Errorf("spawn detached chat host: %w", startErr)
	}
	pid := cmd.Process.Pid
	err = recordSpawn(cfg.DataDir, cfg.SessionID, pid)
	if err == nil {
		_, err = notify.Write([]byte{1})
	}
	if err != nil {
		_ = cmd.Process.Kill()
		clearSpawnRecord(cfg.DataDir, cfg.SessionID, pid)
		_ = releaseDetachedHost(cmd)
		return fmt.Errorf("publish detached chat host spawn record: %w", err)
	}
	return releaseDetachedHost(cmd)
}

func hostProcessIdentity(pid int, bootID string) string {
	if ticks := processscope.StartTicks(pid); bootID != "" && ticks != "" {
		return bootID + "." + ticks
	}
	return ""
}

// The identity is compared as text, so require the canonical spelling that Linux emits.
func validHostProcessIdentity(identity string) bool {
	bootID, ticks, ok := strings.Cut(identity, ".")
	if !ok {
		return false
	}
	boot, err := uuid.Parse(bootID)
	if err != nil || boot.String() != bootID {
		return false
	}
	start, err := strconv.ParseUint(ticks, 10, 64)
	return err == nil && strconv.FormatUint(start, 10) == ticks
}

func hostProcessIdentityMatchesBoot(identity, bootID string) bool {
	recordedBootID, _, _ := strings.Cut(identity, ".")
	return recordedBootID == bootID && validHostProcessIdentity(identity)
}

func hostProcessReused(pid int, identity string) bool {
	if identity == "" {
		return false
	}
	current := hostProcessIdentity(pid, currentBootID())
	return current != "" && current != identity
}

func spawnPath(dataDir, sessionID string, pid int) (string, error) {
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		return "", err
	}
	name := spawnRecordPrefix + strconv.Itoa(pid)
	if identity := hostProcessIdentity(pid, currentBootID()); identity != "" {
		name += "-" + identity
	}
	return filepath.Join(dir, name), nil
}

// recordSpawn names a detached host process before it can take its launch
// lock. A caller that stops waiting still leaves the starting host visible.
func recordSpawn(dataDir, sessionID string, pid int) error {
	path, err := spawnPath(dataDir, sessionID, pid)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, nil, 0o600)
}

// The exiting host still owns its PID. Use the recorded paths because process
// identity may have been available only when writing or only at exit.
func clearSpawnRecord(dataDir, sessionID string, pid int) {
	records, _ := spawnRecords(dataDir, sessionID)
	for _, record := range records {
		if record.pid == pid {
			_ = os.Remove(record.path)
		}
	}
}

type spawnRecord struct {
	pid            int
	path, identity string
}

// spawnRecords lists spawn markers, including older markers named by PID alone.
func spawnRecords(dataDir, sessionID string) ([]spawnRecord, HostState) {
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		return nil, HostUnknown
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, HostAbsent
	}
	if err != nil {
		return nil, HostUnknown
	}
	state := HostAbsent
	var records []spawnRecord
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), spawnRecordPrefix)
		if !ok {
			continue
		}
		pidText, identity, hasIdentity := strings.Cut(name, "-")
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 0 || (hasIdentity && !validHostProcessIdentity(identity)) {
			state = HostUnknown
			continue
		}
		records = append(records, spawnRecord{pid: pid, path: filepath.Join(dir, entry.Name()), identity: identity})
	}
	return records, state
}

func spawnHostState(dataDir, sessionID string) HostState {
	records, state := spawnRecords(dataDir, sessionID)
	for _, record := range records {
		if processalive.Alive(record.pid) && !hostProcessReused(record.pid, record.identity) {
			return HostRunning
		}
	}
	return state
}

// clearDeadSpawnRecords removes spawn records whose host has exited.
func clearDeadSpawnRecords(dataDir, sessionID string) {
	records, _ := spawnRecords(dataDir, sessionID)
	for _, record := range records {
		if !processalive.Alive(record.pid) || hostProcessReused(record.pid, record.identity) {
			_ = os.Remove(record.path)
		}
	}
}

func acquireHostLock(dataDir, sessionID string) (func(), error) {
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // Directories need execute permission; access is owner-only.
		return nil, err
	}
	// Serialize acquisition across processes, including the decision to reclaim
	// a stale owner. The guard file stays in place while host.lock is replaced.
	guardPath := filepath.Join(dir, "host.acquire.lock")
	guard, guardErr := datadirlock.AcquireFile(context.Background(), guardPath, 0)
	fallback := errors.Is(guardErr, datadirlock.ErrUnsupported)
	if guardErr != nil && !fallback {
		if errors.Is(guardErr, datadirlock.ErrLocked) {
			return nil, ErrHostExists
		}
		return nil, guardErr
	}
	defer func() { _ = guard.Release() }()

	path, _ := lockPath(dataDir, sessionID)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // AO-owned capability directory.
	if errors.Is(err, os.ErrExist) {
		owner, readErr := os.ReadFile(path) //nolint:gosec // AO-owned path derived from validated session id.
		fields := strings.Fields(string(owner))
		identity, valid := hostLockIdentity(fields)
		pid, parseErr := 0, errors.New("empty chat host lock")
		if len(fields) > 0 {
			pid, parseErr = strconv.Atoi(fields[0])
		}
		if readErr != nil || parseErr != nil || pid <= 0 || !valid ||
			processalive.Alive(pid) && !lockFromPreviousBoot(dataDir, sessionID, pid, fields) && !hostProcessReused(pid, identity) {
			return nil, ErrHostExists
		}
		// A host can die after atomically creating its launch lock but before it
		// publishes host.json, or a reboot can leave both behind while its PID is
		// reused. Reclaim only a lock whose recorded owner is proven gone, then
		// retry the same O_EXCL acquisition once.
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return nil, ErrHostExists
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // AO-owned capability directory.
		if errors.Is(err, os.ErrExist) {
			return nil, ErrHostExists
		}
	}
	if err != nil {
		return nil, err
	}
	pid, bootID := os.Getpid(), currentBootID()
	if _, err := fmt.Fprintf(f, "%d %s %s\n", pid, bootID, hostProcessIdentity(pid, bootID)); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	if fallback {
		// Only write to the rotating log after taking ownership of host.lock.
		log := openAdapterLog(dir, adapterLogMaxBytes)
		_, _ = fmt.Fprintf(log, "warning: file locking is unsupported for %q. Move AO_DATA_DIR to a filesystem that supports file locking.\n", guardPath)
		_ = log.Close()
	}
	return func() { _ = os.Remove(path) }, nil
}

// lockFromPreviousBoot proves a lock's live-looking PID belongs to an earlier
// boot: by the boot id the lock records, or for a lock written before boot ids
// were recorded, by the descriptor its same PID published (u3 transition).
func lockFromPreviousBoot(dataDir, sessionID string, pid int, fields []string) bool {
	if len(fields) > 1 {
		return hostFromPreviousBoot(fields[1], time.Time{})
	}
	d, err := readDescriptorOnce(dataDir, sessionID)
	return err == nil && d.PID == pid && hostFromPreviousBoot(d.BootID, d.StartedAt)
}

func hostLockIdentity(fields []string) (string, bool) {
	switch len(fields) {
	case 1, 2:
		return "", true
	case 3:
		return fields[2], hostProcessIdentityMatchesBoot(fields[2], fields[1])
	default:
		return "", false
	}
}

func readDescriptorOnce(dataDir, sessionID string) (Descriptor, error) {
	path, err := descriptorPath(dataDir, sessionID)
	if err != nil {
		return Descriptor{}, err
	}
	f, err := openHostFile(path)
	if err != nil {
		return Descriptor{}, err
	}
	b, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return Descriptor{}, err
	}
	var record struct {
		Descriptor
		ProcessIdentity json.RawMessage `json:"processIdentity"`
	}
	if err := json.Unmarshal(b, &record); err != nil {
		return Descriptor{}, fmt.Errorf("decode chat host descriptor: %w", err)
	}
	d := record.Descriptor
	if record.ProcessIdentity != nil {
		if err := json.Unmarshal(record.ProcessIdentity, &d.ProcessIdentity); err != nil ||
			!hostProcessIdentityMatchesBoot(d.ProcessIdentity, d.BootID) {
			return Descriptor{}, errors.New("invalid chat host process identity")
		}
	}
	if d.SessionID != sessionID || d.Address == "" || d.Token == "" {
		return Descriptor{}, errors.New("invalid chat host descriptor")
	}
	return d, nil
}

func writeDescriptor(dataDir string, d Descriptor) error {
	dir, err := hostDir(dataDir, d.SessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // Directories need execute permission; access is owner-only.
		return err
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".host.json.tmp-"+strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	path := filepath.Join(dir, "host.json")
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(path, 0o600)
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func validateDescriptor(cfg Config, d Descriptor) error {
	if d.Protocol != cfg.Protocol {
		return errors.Errorf("%w: host protocol=%q requested=%q", ErrIncompatible, d.Protocol, cfg.Protocol)
	}
	// Codex raw hosts predate this ACP compatibility contract and retain their
	// existing version/protocol fencing.
	if d.Protocol == ProtocolRaw {
		return nil
	}
	if cfg.OwnershipFingerprint == "" || d.OwnershipFingerprint != cfg.OwnershipFingerprint {
		return errors.Errorf("%w: provider launch configuration changed", ErrIncompatible)
	}
	return nil
}

// hostMayBeAlive is false when the descriptor's PID is gone or proven reused;
// an unavailable identity alone never proves a host dead.
func hostMayBeAlive(d Descriptor) bool {
	return processalive.Alive(d.PID) && !hostFromPreviousBoot(d.BootID, d.StartedAt) && !hostProcessReused(d.PID, d.ProcessIdentity)
}

// ConnectOrStart attaches to an existing compatible host or starts one with the
// current AO executable. Failed/incompatible probes never terminate that host.
func ConnectOrStart(ctx context.Context, cfg Config) (*Transport, error) {
	if d, err := readDescriptor(cfg.DataDir, cfg.SessionID); err == nil {
		if err := validateDescriptor(cfg, d); err != nil && hostMayBeAlive(d) {
			return nil, err
		}
		transport, attachErr := attachSession(ctx, d, true, cfg.newSession)
		if attachErr == nil {
			return transport, nil
		}
		if errors.Is(attachErr, ErrNotRunning) && cfg.newSession != nil {
			return nil, ErrNotRunning
		}
		if errors.Is(attachErr, ErrAttached) {
			// Desktop updater handoff can briefly start the replacement daemon
			// before the old controller has detached. Wait for exclusive ownership;
			// never turn that overlap into a competing provider process.
			deadline := time.Now().Add(startupTimeout)
			for time.Now().Before(deadline) && processalive.Alive(d.PID) {
				timer := time.NewTimer(20 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
				transport, attachErr = attachSession(ctx, d, true, cfg.newSession)
				if attachErr == nil {
					return transport, nil
				}
				if !errors.Is(attachErr, ErrAttached) {
					break
				}
			}
		}
		// A failed socket probe is not proof that a provider is dead. Only an OS
		// process observation permits clearing the descriptor and falling back to
		// native resume in a new host.
		if hostMayBeAlive(d) {
			return nil, fmt.Errorf("%w: %w", ErrOwnershipInconclusive, attachErr)
		}
		// Do not remove stale ownership files here. Another starter may have
		// already reclaimed the dead lock and published a replacement descriptor
		// since this client read d. The detached host's launch-lock acquisition is
		// the single authority for reclaiming dead ownership.
	} else if !errors.Is(err, os.ErrNotExist) {
		// A malformed or unreadable ownership record is not proof that no host
		// exists. Fail closed instead of launching a competing process.
		return nil, errors.Errorf("%w: %w", ErrOwnershipInconclusive, err)
	}
	if cfg.ReconnectOnly {
		return nil, ErrNotRunning
	}
	if !filepath.IsAbs(cfg.Workdir) {
		return nil, errors.New("chat host start requires an absolute workdir")
	}
	info, err := os.Stat(cfg.Workdir)
	if err != nil {
		return nil, hostStartError{err: errors.Errorf("chat host workdir %q: %w", cfg.Workdir, err)}
	}
	if !info.IsDir() {
		return nil, hostStartError{err: errors.Errorf("chat host workdir %q is not a directory", cfg.Workdir)}
	}
	share := cfg.ShareCodex
	if cfg.Prepare != nil {
		prepared, err := cfg.Prepare(ctx)
		if err != nil {
			return nil, err
		}
		share = share || prepared.ShareClaude
		cfg.Env = prepared.Env
		cfg.Argv = prepared.Argv
	}
	if len(cfg.Argv) == 0 {
		return nil, errors.New("chat host start requires provider argv")
	}
	if share {
		return connectPool(ctx, cfg)
	}
	if err := spawnDetached(ctx, cfg); err != nil {
		return nil, hostStartError{err: err}
	}
	deadline := time.Now().Add(startupTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		d, err := readDescriptor(cfg.DataDir, cfg.SessionID)
		if err == nil {
			if compatibleErr := validateDescriptor(cfg, d); compatibleErr != nil {
				return nil, compatibleErr
			}
			transport, attachErr := attachSession(ctx, d, false, cfg.newSession)
			if attachErr == nil {
				return transport, nil
			}
			lastErr = attachErr
		} else {
			lastErr = err
		}
		time.Sleep(5 * time.Millisecond)
	}
	if d, readErr := readDescriptor(cfg.DataDir, cfg.SessionID); readErr == nil && hostMayBeAlive(d) {
		return nil, fmt.Errorf("%w: %w", ErrOwnershipInconclusive, lastErr)
	}
	return nil, hostStartError{err: errors.Errorf("start chat host: %w", lastErr)}
}

// hostStartError marks a detached chat host that could not be launched or
// never published a reachable descriptor. Spawn telemetry reads FailureCause;
// the error reads and unwraps like err.
type hostStartError struct{ err error }

func (e hostStartError) Error() string        { return e.err.Error() }
func (e hostStartError) Unwrap() error        { return e.err }
func (e hostStartError) FailureCause() string { return "host_failed" }

// Reconcile terminates compatible authenticated hosts whose durable session no
// longer exists. Live-session hosts, incompatible hosts, and inconclusive probes
// are preserved.
func Reconcile(ctx context.Context, dataDir string, keep map[string]struct{}) error {
	root := filepath.Join(dataDir, "chat-hosts")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionID := entry.Name()
		if _, ok := keep[sessionID]; ok {
			continue
		}
		clearDeadSpawnRecords(dataDir, sessionID)
		d, readErr := readDescriptor(dataDir, sessionID)
		if runtime.GOOS == "linux" && errors.Is(readErr, os.ErrNotExist) {
			// A host can exit after taking the lock, before writing its descriptor.
			path, _ := lockPath(dataDir, sessionID)
			if _, err := os.Stat(path); err != nil {
				continue
			}
		} else if readErr != nil || d.Version != ProtocolVersion {
			continue
		}
		if !hostMayBeAlive(d) {
			// Claim the launch lock before cleaning a dead descriptor. If a new host
			// already owns it, preserve its descriptor instead of deleting ownership
			// state observed by a stale reconciler.
			release, lockErr := acquireHostLock(dataDir, sessionID)
			if lockErr != nil {
				continue
			}
			path, _ := descriptorPath(dataDir, sessionID)
			_ = os.Remove(path)
			release()
			continue
		}
		if shutdownErr := Shutdown(ctx, dataDir, sessionID); shutdownErr != nil {
			errs = append(errs, errors.Errorf("reap chat host %s: %w", sessionID, shutdownErr))
		}
	}
	return errors.Join(errs...)
}

func attachSession(ctx context.Context, d Descriptor, reconnected bool, newSession *poolRequest) (*Transport, error) {
	if d.Version != ProtocolVersion {
		return nil, errors.Errorf("%w: host=%d daemon=%d", ErrIncompatible, d.Version, ProtocolVersion)
	}
	if reconnected {
		if err := probeDeliverySupport(ctx, d); err != nil {
			return nil, err
		}
	}
	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(handshakeCtx, "tcp", d.Address)
	if err != nil {
		return nil, err
	}
	finishHandshake := bindConnToContext(handshakeCtx, conn)
	reader := bufio.NewReader(conn)
	if err := json.NewEncoder(conn).Encode(hello{Version: ProtocolVersion, Token: d.Token, Action: "attach", NewSession: newSession}); err != nil {
		_ = conn.Close()
		return nil, finishHandshake(err)
	}
	var response helloResponse
	line, err := reader.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, finishHandshake(err)
	}
	if err := finishHandshake(nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := json.Unmarshal(line, &response); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !response.OK {
		_ = conn.Close()
		switch response.Error {
		case ErrNotRunning.Error():
			return nil, ErrNotRunning
		case ErrAttached.Error():
			return nil, ErrAttached
		case ErrUnauthorized.Error():
			return nil, ErrUnauthorized
		default:
			return nil, errors.New(response.Error)
		}
	}
	return &Transport{
		Delivery:                 &DeliveryClient{descriptor: d},
		LaunchCapabilityVerifier: response.LaunchCapabilityVerifier,
		SharedClaude:             response.SharedClaude, SharedCodex: response.SharedCodex,
		Stdin: conn, Stdout: reader, Reconnected: reconnected && newSession == nil,
		NextRequestID: response.NextRequestID, AOMCPURL: response.AOMCPURL,
		ActiveTurn: response.ActiveTurn, ActiveTurnThreads: response.ActiveTurnThreads,
		HasDetachedReplay: response.HasDetachedReplay,
		ACPState:          response.ACPState,
	}, nil
}

// probeDeliverySupport refuses a surviving host that cannot answer delivery
// queries. Only its explicit unknown-action reply proves that; a failed or
// silent probe keeps the existing inconclusive path, and the host stays alive.
func probeDeliverySupport(ctx context.Context, d Descriptor) error {
	probeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	_, err := (&DeliveryClient{descriptor: d}).call(probeCtx, nil, "delivery-query")
	if errors.Is(err, errUnknownHostAction) {
		return fmt.Errorf("%w: host predates delivery evidence", ErrIncompatible)
	}
	if err != nil && !errors.Is(err, ports.ErrChatDeliveryUnverified) {
		return err
	}
	return nil
}

func bindConnToContext(ctx context.Context, conn net.Conn) func(error) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func(err error) error {
		stop()
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = conn.Close()
			return ctxErr
		}
		return err
	}
}

// HostPID returns the live provider host pid recorded for sessionID, for
// memory accounting of runtime-less Chat sessions. A missing descriptor or an
// exited host reports false; nothing is ever started or stopped here.
func HostPID(dataDir, sessionID string) (int, bool) {
	d, err := readDescriptor(dataDir, sessionID)
	if err != nil || d.PID <= 0 || !processalive.Alive(d.PID) {
		return 0, false
	}
	return d.PID, true
}

// HostState is what the recorded provider host for a session proves.
type HostState int

const (
	// HostUnknown is an unreadable, undecodable or invalid record.
	HostUnknown HostState = iota
	// HostAbsent is no record, or a record whose pid has exited.
	HostAbsent
	// HostRunning is a record whose pid is alive.
	HostRunning
)

// ProbeHost reads the host records for sessionID; nothing is ever started or
// stopped here. The spawn record names a detached host before it takes its
// launch lock, and the lock covers it until after host.json is removed, so the
// host is absent only when no record names a live owner and all could be read.
func ProbeHost(dataDir, sessionID string) HostState {
	states := []HostState{descriptorHostState(dataDir, sessionID), pidFileHostState(lockPath(dataDir, sessionID)), spawnHostState(dataDir, sessionID)}
	state := HostAbsent
	for _, s := range states {
		if s == HostRunning {
			return HostRunning
		}
		if s == HostUnknown {
			state = HostUnknown
		}
	}
	return state
}

func descriptorHostState(dataDir, sessionID string) HostState {
	d, err := readDescriptor(dataDir, sessionID)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return HostAbsent
	case err != nil || d.PID <= 0:
		return HostUnknown
	case hostMayBeAlive(d):
		return HostRunning
	default:
		return HostAbsent
	}
}

// pidFileHostState reads the launch lock's owner pid. An empty or unreadable
// lock may be one whose pid is not written yet, so it is unknown.
func pidFileHostState(path string, pathErr error) HostState {
	if pathErr != nil {
		return HostUnknown
	}
	owner, err := os.ReadFile(path) //nolint:gosec // AO-owned path derived from validated session id.
	if errors.Is(err, os.ErrNotExist) {
		return HostAbsent
	}
	// The lock holds the PID, followed by boot and process identities when available.
	fields := strings.Fields(string(owner))
	identity, valid := hostLockIdentity(fields)
	pid, parseErr := 0, errors.New("empty chat host lock")
	if len(fields) > 0 {
		pid, parseErr = strconv.Atoi(fields[0])
	}
	switch {
	case err != nil || parseErr != nil || pid <= 0 || !valid:
		return HostUnknown
	case processalive.Alive(pid) && !hostProcessReused(pid, identity):
		return HostRunning
	default:
		return HostAbsent
	}
}

// Shutdown terminates current session ownership and waits for it to end.
// Missing/dead hosts are harmless; unknown live owners fail closed.
// The protocol acknowledgement only confirms that shutdown was requested.
func Shutdown(ctx context.Context, dataDir, sessionID string) error {
	return shutdown(ctx, dataDir, sessionID, false, "")
}

// ShutdownQuick is Shutdown for a provider that gains nothing from the stdin
// grace (session closed, or deaf to stdin). An older host waits the full grace.
func ShutdownQuick(ctx context.Context, dataDir, sessionID string) error {
	return shutdown(ctx, dataDir, sessionID, true, "")
}

func readDescriptor(dataDir, sessionID string) (Descriptor, error) {
	return readDescriptorContext(context.Background(), dataDir, sessionID)
}

func readDescriptorContext(ctx context.Context, dataDir, sessionID string) (Descriptor, error) {
	d, err := readDescriptorOnce(dataDir, sessionID)
	if !isDescriptorSharingViolation(err) {
		return d, err
	}
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Descriptor{}, ctx.Err()
		case <-timeout.C:
			return Descriptor{}, err
		case <-ticker.C:
			d, err = readDescriptorOnce(dataDir, sessionID)
			if !isDescriptorSharingViolation(err) {
				return d, err
			}
		}
	}
}

func readShutdownDescriptor(ctx context.Context, dataDir, sessionID string) (Descriptor, error) {
	return readDescriptorContext(ctx, dataDir, sessionID)
}

// ShutdownForReplacement requires a matching live host and a post-cleanup
// authenticated receipt. A missing descriptor or an older host is not proof.
func ShutdownForReplacement(ctx context.Context, dataDir, sessionID, owner string, quick bool) error {
	if owner == "" {
		return ErrIncompatible
	}
	return shutdown(ctx, dataDir, sessionID, quick, owner)
}

// CheckReplacementShutdown verifies support without detaching or stopping a
// provider. In particular, hosts surviving an AO upgrade may lack the receipt.
func CheckReplacementShutdown(ctx context.Context, dataDir, sessionID, owner string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d, err := readDescriptorContext(ctx, dataDir, sessionID)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotRunning
	}
	if err != nil {
		return err
	}
	if owner == "" || d.Version != ProtocolVersion || !d.StopConfirmation || d.OwnershipFingerprint != owner {
		return ErrIncompatible
	}
	return nil
}

func shutdown(ctx context.Context, dataDir, sessionID string, quick bool, confirmedOwner string) error {
	d, err := readShutdownDescriptor(ctx, dataDir, sessionID)
	if errors.Is(err, os.ErrNotExist) {
		if confirmedOwner != "" {
			return ErrNotRunning
		}
		return nil
	}
	if err != nil {
		return err
	}
	if d.Version != ProtocolVersion {
		return ErrIncompatible
	}
	if confirmedOwner != "" && (!d.StopConfirmation || d.OwnershipFingerprint != confirmedOwner) {
		return ErrIncompatible
	}
	budget := handshakeTimeout
	if confirmedOwner != "" {
		budget = 10 * time.Second
	}
	handshakeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(handshakeCtx, "tcp", d.Address)
	if err != nil {
		if !processalive.Alive(d.PID) {
			if confirmedOwner != "" {
				return ErrNotRunning
			}
			return nil
		}
		return err
	}
	defer func() { _ = conn.Close() }()
	finishHandshake := bindConnToContext(handshakeCtx, conn)
	action := "shutdown"
	if confirmedOwner != "" {
		action = "shutdown-confirmed"
	}
	if err := json.NewEncoder(conn).Encode(hello{Version: ProtocolVersion, Token: d.Token, Action: action, QuickStop: quick}); err != nil {
		return finishHandshake(err)
	}
	var response helloResponse
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return finishHandshake(err)
	}
	handshakeErr := finishHandshake(nil)
	positiveStop := confirmedOwner != "" && response.OK && response.ProviderStopped
	if err := handshakeErr; err != nil && !positiveStop {
		return err
	}
	if !response.OK {
		if confirmedOwner != "" {
			return ErrOwnershipInconclusive
		}
		return errors.New(response.Error)
	}
	if confirmedOwner != "" && !response.ProviderStopped {
		return ErrOwnershipInconclusive
	}
	// The host's own shutdown can take about 6 s: 3 s for the provider to exit
	// once stdin closes, a 1 s reap, and 2 s for its process group to exit on
	// SIGTERM before SIGKILL. Wait past that, with room for a loaded machine.
	waitCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if positiveStop {
		waitCtx = handshakeCtx
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, readErr := readShutdownDescriptor(waitCtx, dataDir, sessionID)
		if readErr == nil && current.Token != d.Token {
			if confirmedOwner != "" {
				return ErrOwnershipInconclusive
			}
			return nil // A new owner could only publish after the old lock released.
		}
		// On Windows an open descriptor handle can leave host.json pending
		// deletion after Remove succeeds. New reads then return Access denied.
		// The released ownership lock, not that read error, proves shutdown.
		windowsPermissionError := runtime.GOOS == "windows" && errors.Is(readErr, os.ErrPermission)
		if errors.Is(readErr, os.ErrNotExist) || windowsPermissionError {
			path, _ := lockPath(dataDir, sessionID)
			if _, lockErr := os.Stat(path); errors.Is(lockErr, os.ErrNotExist) {
				return nil
			} else if lockErr != nil {
				return lockErr
			}
		} else if readErr != nil && !positiveStop && !hostFileBusy(readErr) {
			// A sharing violation may be the exiting host deleting its descriptor.
			return readErr
		}
		select {
		case <-waitCtx.Done():
			if positiveStop {
				return nil
			} // Cleanup must not erase authenticated stop proof.
			if windowsPermissionError {
				return fmt.Errorf("wait for chat host shutdown: %w (descriptor: %w)", waitCtx.Err(), readErr)
			}
			return fmt.Errorf("wait for chat host shutdown: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// Run owns the provider until it exits or an authenticated shutdown arrives.
func Run(ctx context.Context, cfg Config) error {
	if len(cfg.Argv) == 0 || !filepath.IsAbs(cfg.Workdir) {
		return errors.New("chat host requires provider argv and absolute workdir")
	}
	if os.Getenv(waitForSpawnRecordEnv) == "1" {
		var ready [1]byte
		_, err := io.ReadFull(os.Stdin, ready[:])
		_ = os.Stdin.Close()
		if err != nil {
			clearSpawnRecord(cfg.DataDir, cfg.SessionID, os.Getpid())
			return fmt.Errorf("wait for detached chat host spawn record: %w", err)
		}
		_ = os.Unsetenv(waitForSpawnRecordEnv)
		cfg.Env = slices.DeleteFunc(cfg.Env, func(entry string) bool {
			return strings.HasPrefix(entry, waitForSpawnRecordEnv+"=")
		})
	}
	releaseLock, err := acquireHostLock(cfg.DataDir, cfg.SessionID)
	if err != nil {
		clearSpawnRecord(cfg.DataDir, cfg.SessionID, os.Getpid())
		return err
	}
	defer releaseLock()
	defer clearSpawnRecord(cfg.DataDir, cfg.SessionID, os.Getpid())
	token, err := randomToken()
	if err != nil {
		return errors.WithStack(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errors.WithStack(err)
	}
	defer func() { _ = listener.Close() }()

	child := aoprocess.Command(cfg.Argv[0], cfg.Argv[1:]...) //nolint:gosec // provider argv is constructed by AO's driver.
	child.Dir = cfg.Workdir
	child.Env = cfg.Env
	// A helper the provider starts in its own session (Codex's npx MCP servers)
	// escapes the group signal and keeps the output pipes open, which held the
	// final Wait, and the host, forever: the host kept Codex's thread writer, so
	// a hibernated chat could not wake (#8632). Once the provider has exited,
	// Wait gives its output this long, then closes the pipes.
	child.WaitDelay = providerPipeDrainDelay
	configureProviderProcess(child)
	stdin, err := child.StdinPipe()
	if err != nil {
		return errors.WithStack(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		return errors.WithStack(err)
	}
	// The adapter's stderr is the only record of why a turn went silent. Keep it
	// beside the descriptor instead of discarding it.
	if dir, dirErr := hostDir(cfg.DataDir, cfg.SessionID); dirErr == nil {
		adapterLog := openAdapterLog(dir, adapterLogMaxBytes)
		defer func() { _ = adapterLog.Close() }()
		child.Stderr = adapterLog
	}
	closeProviderTree, err := startProviderProcess(child)
	if err != nil {
		return errors.WithStack(err)
	}
	// The job owns descendants even if the direct provider exits first. Close
	// it before waiting for inherited pipes and releasing the host lock.
	defer func() { _ = closeProviderTree(false) }()

	d := Descriptor{
		StopConfirmation: true,
		Version:          ProtocolVersion, SessionID: cfg.SessionID, Protocol: cfg.Protocol,
		OwnershipFingerprint: cfg.OwnershipFingerprint,
		Address:              listener.Addr().String(), Token: token, PID: os.Getpid(), StartedAt: time.Now().UTC(),
		BootID: currentBootID(),
	}
	d.ProcessIdentity = hostProcessIdentity(d.PID, d.BootID)
	if err := recordAdapterIdentity(cfg.DataDir, d, child.Process.Pid); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "chat adapter lifetime evidence unavailable")
	}
	if err := writeDescriptor(cfg.DataDir, d); err != nil {
		_ = killProviderProcess(context.WithoutCancel(ctx), child)
		return errors.WithStack(err)
	}
	path, _ := descriptorPath(cfg.DataDir, cfg.SessionID)
	defer func() {
		if current, err := readDescriptor(cfg.DataDir, cfg.SessionID); err == nil && current.Token == token {
			_ = os.Remove(path)
		}
	}()

	h := &host{
		launchCapabilityVerifier: capabilityVerifierForEnv(cfg.Env),
		ctx:                      ctx, listener: listener, child: child, stdin: stdin, token: token,
		detached: make([][]byte, 0, 64), pendingRequests: make(map[string]*pendingRequest),
		shutdown: make(chan struct{}),
	}
	h.delivery, err = newDeliveryJournal(filepath.Join(filepath.Dir(path), "delivery.journal"), deliveryEpoch(d))
	if err != nil {
		_ = killProviderProcess(context.WithoutCancel(ctx), child)
		return err
	}
	defer func() { _ = h.delivery.file.Close() }()
	if cfg.Protocol == ProtocolACP {
		h.acp, err = newACPRelay(ctx, filepath.Join(filepath.Dir(path), "acp-prompt.journal"))
		if err != nil {
			_ = killProviderProcess(context.WithoutCancel(ctx), child)
			return errors.WithStack(err)
		}
		h.acp.delivery = h.delivery
		defer func() { _ = h.acp.close(context.WithoutCancel(ctx)) }()
	}
	h.compactionDataDir = cfg.DataDir
	h.compaction = h.compactionScope(cfg.DataDir)
	if cfg.Protocol == protocolCodexPool || cfg.Protocol == protocolClaudePool {
		h.pool = newProviderPool(h, filepath.Dir(cfg.DataDir), d)
		defer h.pool.close()
	}
	h.cond = sync.NewCond(&h.mu)
	providerDone := make(chan error, 1)
	go func() { providerDone <- h.forwardProvider(stdout) }()
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	if h.pool == nil {
		go h.watchDetached(watchCtx, cfg.DataDir, cfg.SessionID, detachedCheckInterval)
	}
	if h.acp != nil {
		go h.watchPromptStall(watchCtx)
	}
	acceptDone := make(chan error, 1)
	go func() { acceptDone <- h.accept() }()

	wait := sync.OnceValue(child.Wait)
	// reapProvider waits up to a second for the provider to exit once its
	// output ended, so its zombie does not hold the process group open while
	// the group is asked to exit. A provider still running is left to the kill.
	reapProvider := func() {
		reaped := make(chan struct{})
		go func() { _ = wait(); close(reaped) }()
		select {
		case <-reaped:
		case <-time.After(time.Second):
		}
	}
	var cleanupErr error
	stopProvider := func() {
		_ = stdin.Close()
		deadline := time.After(providerStopDeadline)
		grace := providerStdinGrace
		if h.quickStop.Load() {
			grace = providerQuickGrace
		}
		select {
		case <-providerDone:
			// Wrapper adapters may exit before their provider child. The hosted
			// process tree is the ownership boundary, so explicit shutdown reaps
			// any descendant that did not follow stdin closure.
			reapProvider()
			cleanupErr = errors.Join(cleanupErr, killProviderProcess(context.WithoutCancel(ctx), child))
			return
		case <-time.After(grace):
		}
		// Some agents (Cursor) ignore stdin closing and only exit on a signal.
		cleanupErr = errors.Join(cleanupErr, terminateProviderProcess(child))
		// The provider's output can stay open after it exits when a helper it
		// started inherited the pipe, so its own exit also ends the wait.
		exited := time.NewTicker(100 * time.Millisecond)
		defer exited.Stop()
	wait:
		for {
			select {
			case <-providerDone:
				break wait
			case <-deadline:
				break wait
			case <-exited.C:
				if child.Process != nil && !processalive.Alive(child.Process.Pid) {
					break wait
				}
			}
		}
		reapProvider()
		cleanupErr = errors.Join(cleanupErr, killProviderProcess(context.WithoutCancel(ctx), child))
	}
	var runErr error
	select {
	case runErr = <-providerDone:
		h.beginShutdown()
		reapProvider()
		cleanupErr = errors.Join(cleanupErr, killProviderProcess(context.WithoutCancel(ctx), child))
	case <-h.shutdown:
		h.beginShutdown()
		stopProvider()
	case <-ctx.Done():
		h.beginShutdown()
		runErr = ctx.Err()
		stopProvider()
	case err := <-acceptDone:
		h.beginShutdown()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			_ = killProviderProcess(context.WithoutCancel(ctx), child)
			return errors.WithStack(err)
		}
	}
	_ = listener.Close()
	h.mu.Lock()
	h.finishing = true
	confirmation := h.stopConfirmation
	h.mu.Unlock()
	if confirmation != nil {
		response := confirmedProviderShutdown(runtime.GOOS, cleanupErr, wait, closeProviderTree)
		_ = confirmation.SetWriteDeadline(time.Now().Add(handshakeTimeout))
		_ = json.NewEncoder(confirmation).Encode(response)
		_ = confirmation.Close()
	} else {
		// Reap descendants before waiting for inherited stderr pipes.
		_ = closeProviderTree(false)
		_ = wait()
	}
	return runErr
}

func confirmedProviderShutdown(platform string, cleanupErr error, wait func() error, closeTree func(bool) error) helloResponse {
	if platform == "windows" {
		// Successful verification proves zero active processes and a closed
		// Job Object. Process-handle errors cannot invalidate that proof.
		if err := closeTree(true); err != nil {
			return helloResponse{}
		}
		_ = wait()
		return helloResponse{OK: true, ProviderStopped: true}
	}
	waitErr := wait()
	cleanupErr = errors.Join(cleanupErr, closeTree(true))
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		cleanupErr = errors.Join(cleanupErr, waitErr)
	}
	return helloResponse{OK: cleanupErr == nil, ProviderStopped: cleanupErr == nil}
}

type host struct {
	compactionMu      sync.Mutex
	compactionDataDir string
	compaction        ports.ChatCompactionScope
	delivery          *deliveryJournal

	launchCapabilityVerifier string     // Immutable launch evidence, sent only after authentication.
	admissionMu              sync.Mutex // Serializes stopping with attached-client registration, never data writes.
	stopping                 atomic.Bool
	activeClient             atomic.Pointer[hostClient]
	ctx                      context.Context
	listener                 net.Listener
	child                    *exec.Cmd
	stdin                    io.WriteCloser
	token                    string
	acp                      *acpRelay
	pool                     *providerPool

	mu               sync.Mutex
	cond             *sync.Cond
	client           net.Conn
	clientGeneration uint64
	detachedSince    time.Time
	detached         [][]byte
	detachedBytes    int
	pendingRequests  map[string]*pendingRequest
	pendingOrder     []string
	maxRequestID     int64
	aoMCPURL         string
	activeTurns      map[string]struct{}
	shutdown         chan struct{}
	shutdownOnce     sync.Once
	quickStop        atomic.Bool // set before shutdown closes; see ShutdownQuick
	stopConfirmation net.Conn    // authenticated receipt waits for process-tree cleanup
	finishing        bool        // protected by mu; no new confirmation after cleanup
}

type hostClient struct{ conn net.Conn }

func capabilityVerifierForEnv(env []string) string {
	var id, token string
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch name {
		case "AO_SESSION_ID":
			id = value
		case "AO_BROWSER_CAPABILITY":
			token = value
		}
	}
	return domain.BrowserCapabilityVerifier(domain.SessionID(id), token)
}

// Authentication happens before this admission. Do not take h.mu: replay may
// hold it while writing to the very connection we must close to make progress.
func (h *host) beginShutdown() {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.stopping.Store(true)
	if client := h.activeClient.Load(); client != nil {
		_ = client.conn.Close()
	}
}

type pendingRequest struct {
	frame    []byte
	buffered bool
}

func (h *host) accept() error {
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			return err
		}
		go h.handle(conn)
	}
}

func (h *host) handle(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	reader := bufio.NewReader(conn)
	var request hello
	if err := json.NewDecoder(reader).Decode(&request); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	_ = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	if request.Version != ProtocolVersion {
		_ = json.NewEncoder(conn).Encode(helloResponse{Error: ErrIncompatible.Error()})
		_ = conn.Close()
		return
	}
	if h.pool != nil {
		session, err := h.pool.session(request)
		if err != nil {
			_ = json.NewEncoder(conn).Encode(helloResponse{Error: err.Error()})
			_ = conn.Close()
			return
		}
		h = session
	} else if subtle.ConstantTimeCompare([]byte(request.Token), []byte(h.token)) != 1 {
		_ = json.NewEncoder(conn).Encode(helloResponse{Error: ErrUnauthorized.Error()})
		_ = conn.Close()
		return
	}
	if request.Action == "compaction-scope" {
		_ = json.NewEncoder(conn).Encode(helloResponse{OK: true, CompactionScope: h.currentCompactionScope()})
		_ = conn.Close()
		return
	}
	if request.Action == "delivery-query" || request.Action == "delivery-flush" || request.Action == "delivery-ack" {
		var response helloResponse
		if h.delivery != nil {
			if request.Action == "delivery-ack" {
				response.OK = h.delivery.acknowledge(request.Deliveries) == nil
				_ = json.NewEncoder(conn).Encode(response)
				_ = conn.Close()
				return
			}
			var flushErr error
			if request.Action == "delivery-flush" {
				flushCtx, cancel := context.WithTimeout(h.ctx, handshakeTimeout)
				flushErr = h.flushReplay(flushCtx)
				cancel()
			}
			if flushErr == nil {
				receipts, err := h.delivery.query(request.Deliveries, request.Action == "delivery-flush")
				response.OK = err == nil
				response.Deliveries = receipts
				if gap := (*ports.ChatDeliveryGapError)(nil); errors.As(err, &gap) {
					response.Error = deliveryGapPrefix + strings.Join(gap.Methods, ",")
				}
			}
		}
		_ = json.NewEncoder(conn).Encode(response)
		_ = conn.Close()
		return
	}
	if request.Action == "shutdown-confirmed" {
		h.beginShutdown()
		h.mu.Lock()
		if h.finishing || h.stopConfirmation != nil {
			h.mu.Unlock()
			_ = json.NewEncoder(conn).Encode(helloResponse{Error: ErrOwnershipInconclusive.Error()})
			_ = conn.Close()
			return
		}
		h.stopConfirmation = conn
		h.mu.Unlock()
		if request.QuickStop {
			h.quickStop.Store(true)
		}
		h.shutdownOnce.Do(func() { close(h.shutdown) })
		return // Run owns this connection until process-tree cleanup is verified.
	}
	if request.Action == "shutdown" {
		h.beginShutdown()
		_ = json.NewEncoder(conn).Encode(helloResponse{OK: true})
		_ = conn.Close()
		if request.QuickStop {
			h.quickStop.Store(true)
		}
		h.shutdownOnce.Do(func() { close(h.shutdown) })
		return
	}
	if request.Action != "attach" {
		_ = json.NewEncoder(conn).Encode(helloResponse{Error: "unknown chat host action"})
		_ = conn.Close()
		return
	}

	h.mu.Lock()
	if h.client != nil || h.stopping.Load() {
		h.mu.Unlock()
		_ = json.NewEncoder(conn).Encode(helloResponse{Error: ErrAttached.Error()})
		_ = conn.Close()
		return
	}
	h.admissionMu.Lock()
	// Shutdown may have won since the first check. Reject before registration
	// so it cannot close this connection before the ErrAttached reply.
	if h.stopping.Load() {
		h.admissionMu.Unlock()
		h.mu.Unlock()
		_ = json.NewEncoder(conn).Encode(helloResponse{Error: ErrAttached.Error()})
		_ = conn.Close()
		return
	}
	h.client = conn
	h.activeClient.Store(&hostClient{conn: conn})
	h.admissionMu.Unlock()
	h.clientGeneration++
	generation := h.clientGeneration
	_, shared := h.stdin.(*pooledSession)
	if shared {
		stop := context.AfterFunc(h.ctx, func() { _ = conn.Close() })
		defer stop()
	}
	var activeTurnThreads []string
	if len(h.activeTurns) > 0 {
		activeTurnThreads = make([]string, 0, len(h.activeTurns))
		for threadID := range h.activeTurns {
			activeTurnThreads = append(activeTurnThreads, threadID)
		}
		slices.Sort(activeTurnThreads)
	}
	response := helloResponse{
		OK: true, NextRequestID: h.maxRequestID, LaunchCapabilityVerifier: h.launchCapabilityVerifier,
		AOMCPURL: h.aoMCPURL, ActiveTurn: len(activeTurnThreads) > 0,
		ActiveTurnThreads: activeTurnThreads,
		HasDetachedReplay: len(h.detached) > 0,
		SharedCodex:       shared && h.acp == nil, SharedClaude: shared && h.acp != nil,
	}
	if h.acp != nil {
		response.ACPState = h.acp.snapshot()
	}
	writeErr := json.NewEncoder(conn).Encode(response)
	_ = conn.SetWriteDeadline(time.Time{})
	writer := attachedClientWriter{conn: conn}
	if writeErr == nil && h.acp != nil {
		writeErr = h.acp.replayTo(h.ctx, writer)
	}
	if writeErr == nil {
		for _, frame := range h.detached {
			if _, writeErr = writer.Write(frame); writeErr != nil {
				break
			}
		}
	}
	if writeErr == nil {
		h.detached = h.detached[:0]
		h.detachedBytes = 0
		for _, pending := range h.pendingRequests {
			pending.buffered = false
		}
		h.cond.Broadcast()
	}
	_ = conn.SetWriteDeadline(time.Time{})
	h.mu.Unlock()
	if writeErr != nil {
		h.detach(conn)
		return
	}

	for {
		frame, readErr := reader.ReadBytes('\n')
		if len(frame) > 0 {
			providerFrame := frame
			var clientFrame []byte
			if h.acp != nil {
				h.mu.Lock()
				var relayErr error
				var relayed acpClientFrames
				relayed, relayErr = h.acp.clientFrame(h.ctx, frame, generation)
				providerFrame = relayed.provider
				clientFrame = relayed.client
				if relayErr != nil {
					h.shutdownOnce.Do(func() { close(h.shutdown) })
					h.mu.Unlock()
					h.detach(conn)
					return
				}
			}
			var deliveryErr error
			if len(providerFrame) > 0 && h.delivery != nil {
				providerFrame, deliveryErr = h.delivery.prepareRequest(providerFrame, h.acp != nil)
			}
			if h.acp != nil {
				h.mu.Unlock()
			}
			if errors.Is(deliveryErr, errDuplicateDeliveryAttempt) {
				h.detach(conn)
				return
			}
			if deliveryErr != nil {
				_, _ = fmt.Fprintln(os.Stderr, "chat delivery evidence unavailable; provider forwarding continues")
			}
			if len(providerFrame) > 0 {
				if _, err := h.stdin.Write(providerFrame); err != nil {
					readErr = err
				} else {
					h.observeClientFrame(providerFrame)
				}
			}
			if readErr == nil && len(clientFrame) > 0 {
				// Serialize all writes/deadline resets for this attached client.
				// Otherwise a completed reply can clear a concurrent frame's deadline.
				h.mu.Lock()
				if h.client != conn {
					readErr = io.ErrClosedPipe
				} else {
					readErr = writeClientFrame(conn, clientFrame)
				}
				h.mu.Unlock()
			}
		}
		if readErr != nil {
			h.detach(conn)
			return
		}
	}
}

func (h *host) observeClientFrame(frame []byte) {
	var value struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(frame, &value) != nil || len(value.ID) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if value.Method != "" {
		var id int64
		if json.Unmarshal(value.ID, &id) == nil && id > h.maxRequestID {
			h.maxRequestID = id
		}
		if value.Method == "thread/start" || value.Method == "thread/resume" || value.Method == "thread/fork" {
			if aoURL, configured := codexAOMCPURL(value.Params); configured {
				h.aoMCPURL = aoURL
			}
		}
		return
	}
	requestID := string(value.ID)
	if _, ok := h.pendingRequests[requestID]; ok {
		delete(h.pendingRequests, requestID)
		for i, id := range h.pendingOrder {
			if id == requestID {
				h.pendingOrder = append(h.pendingOrder[:i], h.pendingOrder[i+1:]...)
				break
			}
		}
	}
}

func codexAOMCPURL(params json.RawMessage) (string, bool) {
	if len(params) == 0 {
		return "", false
	}
	var payload struct {
		Config struct {
			MCPServers map[string]struct {
				URL string `json:"url"`
			} `json:"mcp_servers"`
		} `json:"config"`
	}
	if json.Unmarshal(params, &payload) != nil || payload.Config.MCPServers == nil {
		return "", false
	}
	ao, ok := payload.Config.MCPServers["ao"]
	if !ok {
		return "", true
	}
	return strings.TrimSpace(ao.URL), true
}

func (h *host) observeProviderFrameLocked(frame []byte) {
	if !bytes.Contains(frame, []byte(`"turn/`)) && !bytes.Contains(frame, []byte(`"thread/closed"`)) {
		return
	}
	var value struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(frame, &value) != nil || value.Method == "" {
		return
	}
	var params struct {
		ThreadID string `json:"threadId"`
	}
	if json.Unmarshal(value.Params, &params) != nil || params.ThreadID == "" {
		return
	}
	switch value.Method {
	case "turn/started":
		if h.activeTurns == nil {
			h.activeTurns = make(map[string]struct{})
		}
		h.activeTurns[params.ThreadID] = struct{}{}
	case "turn/completed", "thread/closed":
		delete(h.activeTurns, params.ThreadID)
	}
}

func (h *host) detach(conn net.Conn) {
	h.mu.Lock()
	if h.client == conn {
		h.client = nil
		h.activeClient.Store(nil)
		h.bufferPendingRequestsLocked()
	}
	h.mu.Unlock()
	_ = conn.Close()
}

// watchDetached stops the host while no controller is attached, once its
// descriptor is gone or names another host, or after detachedLimit.
func (h *host) watchDetached(ctx context.Context, dataDir, sessionID string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	h.mu.Lock()
	if h.detachedSince.IsZero() {
		h.detachedSince = time.Now()
	}
	h.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		h.mu.Lock()
		attached := h.client != nil
		if attached {
			h.detachedSince = time.Now()
		}
		h.mu.Unlock()
		if attached {
			continue
		}
		d, err := readDescriptor(dataDir, sessionID)
		lost := errors.Is(err, os.ErrNotExist) || err == nil && d.Token != h.token
		h.mu.Lock()
		if h.client != nil {
			h.detachedSince = time.Now()
		} else if lost || time.Since(h.detachedSince) >= detachedLimit {
			h.shutdownOnce.Do(func() { close(h.shutdown) })
		}
		h.mu.Unlock()
	}
}

// deliverProviderFrameLocked routes one adapter frame to the attached
// controller, or buffers it for replay while detached. Callers must hold
// h.mu. retainedByACP marks frames the ACP relay owns for its own replay, so
// they must not also enter the generic detached buffer.
func (h *host) deliverProviderFrameLocked(frame []byte, retainedByACP bool) {
	if requestID, ok := serverRequestID(frame); ok && !retainedByACP {
		if _, exists := h.pendingRequests[requestID]; !exists {
			h.pendingRequests[requestID] = &pendingRequest{frame: append([]byte(nil), frame...)}
			h.pendingOrder = append(h.pendingOrder, requestID)
		}
	}
	for h.client == nil && h.detachedBytes+len(frame) > maxDetachedBytes {
		select {
		case <-h.shutdown:
			return
		default:
		}
		h.cond.Wait()
	}
	if h.client != nil {
		if writeErr := writeClientFrame(h.client, frame); writeErr != nil {
			_ = h.client.Close()
			h.client = nil
			h.activeClient.Store(nil)
			h.bufferPendingRequestsLocked()
			if _, pending := serverRequestID(frame); !pending && !retainedByACP {
				h.bufferFrameLocked(frame)
			}
		}
	} else if !retainedByACP {
		if requestID, pending := serverRequestID(frame); !pending || !h.pendingRequests[requestID].buffered {
			h.bufferFrameLocked(frame)
			if pending {
				h.pendingRequests[requestID].buffered = true
			}
		}
	}
}

// Callers hold h.mu to serialize attached-client writes and deadline resets.
// A stalled desktop cannot prevent shutdown or another controller attaching.
func writeClientFrame(conn net.Conn, frame []byte) error {
	_, err := (attachedClientWriter{conn: conn}).Write(frame)
	return err
}

// Replay may legitimately exceed a handshake budget while the client consumes
// it. Small writes bound the temporary slice without imposing an idle timeout.
// Data-stream backpressure is not evidence of a dead client. Lifecycle shutdown
// closes activeClient without taking mu, interrupting any blocked write. Unlike
// the bounded handshake, a valid attached reader may pause indefinitely.
type attachedClientWriter struct{ conn net.Conn }

func (w attachedClientWriter) Write(frame []byte) (int, error) {
	written := 0
	for len(frame) > 0 {
		n, err := w.conn.Write(frame[:min(len(frame), 4<<10)])
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return written, nil
}

// watchPromptStall terminates an in-flight prompt whose adapter went silent.
// Turn settlement lives inside the ACP adapter, and the host discards the
// adapter's stderr, so a lost completion (upstream claude-agent-acp#1145
// class) leaves the session's Working indicator hanging with nothing to
// observe. The watchdog gives such turns a terminal error and cancels the
// adapter's turn. It never races forwardProvider: both relay under h.mu.
func (h *host) watchPromptStall(ctx context.Context) {
	ticker := time.NewTicker(promptStallCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.mu.Lock()
			frames, err := h.acp.failStalledPrompt(ctx, h.clientGeneration, h.client != nil, time.Now())
			if err == nil && len(frames.client) > 0 {
				h.deliverProviderFrameLocked(frames.client, true)
			}
			h.mu.Unlock()
			// Like client frames, written outside h.mu: a full stdin pipe must
			// not stall the provider reader.
			if len(frames.provider) > 0 {
				_, _ = h.stdin.Write(frames.provider)
			}
		}
	}
}

func (h *host) forwardProvider(stdout io.Reader) error {
	reader := bufio.NewReader(stdout)
	for {
		frame, err := reader.ReadBytes('\n')
		if len(frame) > 0 && h.pool != nil {
			h.pool.dispatch(frame)
		} else if len(frame) > 0 {
			if receiveErr := h.receive(frame); receiveErr != nil {
				return receiveErr
			}
		}
		if err != nil {
			return err
		}
	}
}

func (h *host) receive(frame []byte) error {
	// ACP admission, raw evidence and the watchdog share this lock.
	// The order is h.mu then delivery.mu, with provider writes outside.
	if h.acp != nil {
		h.mu.Lock()
	}
	if h.delivery != nil {
		if err := h.delivery.observe(frame); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "chat delivery evidence unavailable; provider forwarding continues")
		}
	}
	if h.acp == nil {
		h.mu.Lock()
	}
	defer h.mu.Unlock()
	select {
	case <-h.shutdown:
		return nil
	default:
	}
	retained := false
	if h.acp != nil {
		var err error
		frame, retained, err = h.acp.providerFrame(h.ctx, frame, h.clientGeneration, h.client != nil)
		if err != nil {
			return err
		}
	} else {
		h.observeProviderFrameLocked(frame)
	}
	if len(frame) > 0 {
		h.deliverProviderFrameLocked(frame, retained)
	}
	return nil
}

func serverRequestID(frame []byte) (string, bool) {
	var value struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(frame, &value) != nil || len(value.ID) == 0 || value.Method == "" {
		return "", false
	}
	return string(value.ID), true
}

func (h *host) bufferPendingRequestsLocked() {
	for _, requestID := range h.pendingOrder {
		pending := h.pendingRequests[requestID]
		if pending == nil || pending.buffered {
			continue
		}
		h.bufferFrameLocked(pending.frame)
		pending.buffered = true
	}
}

func (h *host) bufferFrameLocked(frame []byte) {
	h.detached = append(h.detached, append([]byte(nil), frame...))
	h.detachedBytes += len(frame)
}

// hostArgs keeps the Unix and Windows detached entry points on one wire format.
func hostArgs(cfg Config) []string {
	args := []string{"chat-host", cfg.SessionID, cfg.DataDir, cfg.Workdir}
	if cfg.Protocol != ProtocolRaw {
		args = append(args, string(cfg.Protocol), cfg.OwnershipFingerprint)
	}
	return append(append(args, "--"), cfg.Argv...)
}
