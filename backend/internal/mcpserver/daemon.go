package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/daemonprobe"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

// NewDaemonClient calls the daemon the run file names, as the ao CLI does.
func NewDaemonClient() Daemon {
	return daemonClient{http: daemonprobe.Client(&http.Client{}, 2*time.Minute)}
}

type daemonClient struct{ http *http.Client }

func (d daemonClient) GetJSON(ctx context.Context, path string, out any) error {
	return d.do(ctx, http.MethodGet, path, nil, out)
}

func (d daemonClient) PostJSON(ctx context.Context, path string, body, out any) error {
	return d.do(ctx, http.MethodPost, path, body, out)
}

// streamDaemon is implemented by daemonClient to stream raw file bytes to the
// daemon without buffering large files in memory.
type streamDaemon interface {
	PostStream(ctx context.Context, path string, body io.Reader, contentType string, out any) error
}

func (d daemonClient) PostStream(ctx context.Context, path string, body io.Reader, contentType string, out any) error {
	resp, err := d.send(ctx, http.MethodPost, path, body, contentType, 0)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeDaemonResponse(resp, out)
}

func (d daemonClient) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader = http.NoBody
	contentType := ""
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
		contentType = "application/json"
	}
	resp, err := d.send(ctx, method, path, reader, contentType, d.http.Timeout)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeDaemonResponse(resp, out)
}

// send verifies the daemon the run file names, then sends one request. A zero
// timeout is a streamed upload: it only bounds the wait for response headers.
func (d daemonClient) send(ctx context.Context, method, path string, body io.Reader, contentType string, timeout time.Duration) (*http.Response, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	info, err := runfile.Read(cfg.RunFilePath)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, errors.New("the Orchestrator daemon is not running")
	}
	if info.PID <= 0 || info.Port <= 0 || info.Port > 65535 {
		return nil, errors.New("invalid daemon run-file: pid must be positive and port must be between 1 and 65535")
	}
	for _, probe := range []struct{ path, want string }{{"healthz", "ok"}, {"readyz", "ready"}} {
		probeCtx, cancel := context.WithTimeout(ctx, daemonprobe.Timeout)
		response, err := daemonprobe.Read(probeCtx, d.http, info.Port, probe.path)
		cancel()
		if err != nil {
			return nil, err
		}
		if err := daemonprobe.VerifyOwner(response, info.PID, probe.path); err != nil {
			return nil, err
		}
		if response.Status != probe.want {
			return nil, fmt.Errorf("%s: status %q", probe.path, response.Status)
		}
	}
	url := fmt.Sprintf("http://%s:%d/api/v1/%s", config.LoopbackHost, info.Port, path)
	req, err := http.NewRequestWithContext(ctx, method, url, body) // #nosec G704 -- daemon host is fixed loopback; path is an internal API route.
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if id := strings.TrimSpace(os.Getenv("AO_SESSION_ID")); id != "" && os.Getenv(caller.ShellTerminalEnv) == "" {
		req.Header.Set(caller.Header, id)
	}
	if side := os.Getenv("AO_SIDE_CONVERSATION_ID"); side != "" {
		req.Header.Set("X-AO-Side-Conversation", side)
	}
	client := *d.http
	client.Timeout = timeout
	if timeout == 0 {
		// Bound stalled daemon responses after the upload body finishes without
		// imposing a total request timeout that would cut off large uploads.
		base, ok := client.Transport.(*http.Transport)
		if !ok || base == nil {
			base, _ = http.DefaultTransport.(*http.Transport)
		}
		if base != nil {
			tr := base.Clone()
			tr.ResponseHeaderTimeout = 2 * time.Minute
			client.Transport = tr
		}
	}
	resp, err := client.Do(req) // #nosec G704 -- request target is the fixed loopback daemon URL above.
	if err != nil {
		return nil, fmt.Errorf("call daemon: %w", err)
	}
	return resp, nil
}

func decodeDaemonResponse(resp *http.Response, out any) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct{ Message, Code, RequestID string }
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Message == "" {
			return fmt.Errorf("daemon returned HTTP %d", resp.StatusCode)
		}
		msg := e.Message
		if e.Code != "" {
			msg += " (" + e.Code + ")"
		}
		if e.RequestID != "" {
			msg += " [request " + e.RequestID + "]"
		}
		return errors.New(msg)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
