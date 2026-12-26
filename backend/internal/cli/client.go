package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
)

// commandTimeout bounds a mutating daemon call. Calls do real work (terminal
// launch, hook install), so it is generous compared to the status probe
// timeout. A spawn or a restore runs the project's Setup and has no client
// timeout (postSetupJSON).
const commandTimeout = 2 * time.Minute

// maxDrainedBodyBytes bounds how much of an unused response body the CLI
// discards for keep-alive reuse without an unbounded read.
const maxDrainedBodyBytes = 4 << 10

// apiError is the subset of the daemon's JSON error envelope the CLI surfaces.
// RequestID is surfaced so a failed command can be correlated with daemon logs.
type apiError struct {
	Message   string          `json:"message"`
	Code      string          `json:"code"`
	RequestID string          `json:"requestId"`
	Details   json.RawMessage `json:"details"`
}

type apiResponseError struct {
	StatusCode int
	ErrorBody  apiError
}

// daemonRequestError distinguishes a business API attempt from a failed probe.
// Its underlying error remains available to envelope and transport callers.
type daemonRequestError struct{ cause error }

func (e daemonRequestError) Error() string { return e.cause.Error() }
func (e daemonRequestError) Unwrap() error { return e.cause }

var errDaemonUnavailable = errors.New("the Orchestrator daemon is unavailable")

const startDaemonHint = "start it with `ao start`"

// errDaemonNotRunning distinguishes a missing/stale run file from transport
// failures so hooks can keep expected restart noise out of the agent's stderr.
var errDaemonNotRunning = errors.New("the Orchestrator daemon is not running")

// daemonUnavailableError keeps the established user-facing diagnostics while
// giving the few idempotent CLI operations that can safely retry a typed signal.
// Most commands continue returning this error immediately through doJSON.
type daemonUnavailableError struct {
	message string
	cause   error
	hint    string
}

func (e daemonUnavailableError) Error() string     { return e.message }
func (e daemonUnavailableError) errorHint() string { return e.hint }

func (e daemonUnavailableError) Unwrap() error { return e.cause }

func (e daemonUnavailableError) Is(target error) bool {
	return target == errDaemonUnavailable || errors.Is(e.cause, target)
}

// daemonResponseBody marks read failures for retry by idempotent calls. Keeping
// the marker at the reader boundary leaves JSON syntax and value errors intact.
type daemonResponseBody struct{ io.ReadCloser }

func (b daemonResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, daemonUnavailableError{message: err.Error(), cause: err}
	}
	return n, err
}

var apiErrorHints = map[string]string{ // #nosec G101 -- daemon error codes, not credentials
	"SESSION_NOT_FOUND":    "list session ids with `ao session ls`",
	"PROJECT_NOT_FOUND":    "list project ids with `ao project ls`",
	"AUTOMATION_NOT_FOUND": "list automation ids with `ao automation ls`",
}

func (e apiResponseError) errorHint() string { return apiErrorHints[e.ErrorBody.Code] }

func (e apiResponseError) Error() string {
	if e.ErrorBody.Message == "" {
		return fmt.Sprintf("daemon returned HTTP %d", e.StatusCode)
	}
	return e.ErrorBody.String()
}

// String renders the envelope for the user: "<message> (<code>) [request <id>]",
// omitting whichever parts the daemon left empty.
func (e apiError) String() string {
	msg := e.Message
	if e.Code != "" {
		msg = fmt.Sprintf("%s (%s)", msg, e.Code)
	}
	if e.RequestID != "" {
		msg = fmt.Sprintf("%s [request %s]", msg, e.RequestID)
	}
	var details struct {
		OperationID string `json:"operationId"`
	}
	if json.Unmarshal(e.Details, &details) == nil {
		if id, err := uuid.Parse(details.OperationID); err == nil && id != uuid.Nil && id.String() == details.OperationID {
			msg = fmt.Sprintf("%s [operation %s]", msg, details.OperationID)
		}
	}
	return msg
}

// getJSON sends GET /api/v1/<path> to the running daemon and decodes a 2xx
// response into out. A missing daemon or non-2xx API envelope is rendered the
// same way as mutating calls.
func (c *commandContext) getJSON(ctx context.Context, path string, out any) error {
	return c.doJSON(ctx, http.MethodGet, path, nil, out)
}

// postJSON verifies daemon HTTP identity/readiness before sending the body to
// POST /api/v1/<path>. A non-2xx response preserves the API error envelope.
func (c *commandContext) postJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPost, path, body, out)
}

// postStream streams body to POST /api/v1/<path> on the running daemon without
// buffering it in memory and decodes a 2xx JSON response into out.
func (c *commandContext) postStream(ctx context.Context, path string, body io.Reader, contentType string, out any) error {
	st, err := c.inspectDaemonConnection(ctx)
	if err != nil {
		return err
	}
	if st.State == stateStopped {
		return daemonUnavailableError{message: "AO daemon is not running: no run-file", cause: errDaemonNotRunning, hint: startDaemonHint}
	}
	if st.State != stateReady {
		return daemonUnavailableError{message: fmt.Sprintf("AO daemon endpoint is %s: %s", st.State, st.Error), cause: st.probeErr}
	}
	fullPath := "/api/v1/" + strings.TrimPrefix(path, "/")
	url := fmt.Sprintf("http://%s:%d%s", config.LoopbackHost, st.Port, fullPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body) // #nosec G704 -- daemon host is fixed loopback; path is an internal API route.
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if callerID := callerSession(); callerID != "" {
		req.Header.Set(caller.Header, callerID)
	}
	if sideID := os.Getenv("AO_SIDE_CONVERSATION_ID"); sideID != "" {
		req.Header.Set("X-AO-Side-Conversation", sideID)
	}
	// No total timeout, which would cut off a large upload; a stalled daemon
	// is still bounded once the body is sent.
	client := c.daemonHTTPClient(0)
	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.ResponseHeaderTimeout = 2 * time.Minute
		defer transport.CloseIdleConnections()
	}
	resp, err := client.Do(req) // #nosec G704 -- request target is the fixed loopback daemon URL above.
	if err != nil {
		return daemonUnavailableError{message: fmt.Sprintf("call daemon: %v", err), cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e apiError
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return apiResponseError{StatusCode: resp.StatusCode, ErrorBody: e}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainedBodyBytes)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// postSetupJSON is postJSON for a call that runs the project's Setup (a spawn,
// a restore) with no client timeout. The daemon bounds the call by the Setup
// steps' own time limits, and any client limit would be a ceiling under them:
// hanging up cancels the call and its Setup. Interrupting the command closes
// the connection, which cancels it on the daemon.
func (c *commandContext) postSetupJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSONPathWithHeadersAndTimeout(ctx, http.MethodPost, "/api/v1/"+path, body, out, nil, 0)
}

// patchJSON sends body as JSON to PATCH /api/v1/<path> on the running daemon
// and decodes a 2xx response into out.
func (c *commandContext) patchJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPatch, path, body, out)
}

// putJSON sends body as JSON to PUT /api/v1/<path> on the running daemon and
// decodes a 2xx response into out.
func (c *commandContext) putJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPut, path, body, out)
}

// deleteJSON sends DELETE /api/v1/<path> to the running daemon and decodes a
// 2xx response into out.
func (c *commandContext) deleteJSON(ctx context.Context, path string, out any) error {
	return c.doJSON(ctx, http.MethodDelete, path, nil, out)
}

func (c *commandContext) doJSON(ctx context.Context, method, path string, body, out any) error {
	return c.doJSONPath(ctx, method, "/api/v1/"+path, body, out)
}

func (c *commandContext) postLoopbackJSON(ctx context.Context, path string, body any) error {
	return c.doJSONPath(ctx, http.MethodPost, path, body, nil)
}

func (c *commandContext) doJSONPath(ctx context.Context, method, path string, body, out any) error {
	return c.doJSONPathWithHeaders(ctx, method, path, body, out, nil)
}

func (c *commandContext) doJSONPathWithHeaders(
	ctx context.Context,
	method, path string,
	body, out any,
	headers map[string]string,
) error {
	return c.doJSONPathWithHeadersAndTimeout(ctx, method, path, body, out, headers, commandTimeout)
}

func (c *commandContext) doJSONPathWithHeadersAndTimeout(
	ctx context.Context,
	method, path string,
	body, out any,
	headers map[string]string,
	timeout time.Duration,
) (retErr error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	var resp *http.Response
	if c.local != nil {
		// Inside the daemon (the task status route): serve the call in process.
		if body != nil {
			headers = maps.Clone(headers)
			if headers == nil {
				headers = map[string]string{}
			}
			headers["Content-Type"] = "application/json"
		}
		var err error
		if resp, err = c.local.send(ctx, method, path, payload, headers, timeout); err != nil {
			return err
		}
	} else {
		st, err := c.inspectDaemonConnection(ctx)
		if err != nil {
			return err
		}
		if st.State == stateStopped {
			return daemonUnavailableError{message: "AO daemon is not running: no run-file — start it with `ao start`", cause: errDaemonNotRunning}
		}
		if st.State != stateReady {
			return daemonUnavailableError{message: fmt.Sprintf("AO daemon endpoint is %s: %s", st.State, st.Error), cause: st.probeErr}
		}

		var reader io.Reader = http.NoBody
		if body != nil {
			reader = bytes.NewReader(payload)
		}
		url := fmt.Sprintf("http://%s:%d%s", config.LoopbackHost, st.Port, path)
		req, err := http.NewRequestWithContext(ctx, method, url, reader) // #nosec G704 -- daemon host is fixed loopback; path is an internal API route.
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		applySettingsIdentity(req, os.Getenv)

		if callerID := callerSession(); callerID != "" {
			req.Header.Set(caller.Header, callerID)
		}
		if sideID := os.Getenv("AO_SIDE_CONVERSATION_ID"); sideID != "" {
			req.Header.Set("X-AO-Side-Conversation", sideID)
		}

		client := c.daemonHTTPClient(timeout)
		if transport, ok := client.Transport.(*http.Transport); ok {
			defer transport.CloseIdleConnections()
		}
		defer func() {
			if retErr != nil {
				retErr = daemonRequestError{cause: retErr}
			}
		}()
		resp, err = client.Do(req) // #nosec G704 -- request target is the fixed loopback daemon URL above.
		if err != nil {
			return daemonUnavailableError{message: fmt.Sprintf("call daemon: %v", err), cause: err}
		}
	}
	resp.Body = daemonResponseBody{ReadCloser: resp.Body}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e apiError
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return apiResponseError{StatusCode: resp.StatusCode, ErrorBody: e}
	}
	if out == nil {
		// Explicitly bodyless call (telemetry/activity hooks, fire-and-forget
		// posts). Drain only a bounded remainder so the connection can be
		// reused without an unbounded read.
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainedBodyBytes)
		return nil
	}
	// A streaming caller receives the successful response bytes directly.
	if writer, ok := out.(io.Writer); ok {
		_, err := io.Copy(writer, resp.Body)
		return err
	}
	// A 204 carries no body by contract; a zero-value out is the legitimate
	// result. Any other 2xx with a required decoded result must carry a
	// JSON document — an empty body is a broken contract, not success.
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainedBodyBytes)
		return nil
	}
	// Peek at the first non-whitespace byte before decoding: an empty body
	// surfaces as io.EOF, but a literal JSON null decodes successfully into
	// a zero value. Both are a broken contract for a required result, so
	// both are rejected here rather than silently succeeding.
	br := bufio.NewReader(resp.Body)
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): %w", resp.StatusCode, method, path, err)
			}
			return fmt.Errorf("decode response: %w", err)
		}
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
			continue
		}
		if b == 'n' {
			if rest, err := br.Peek(3); err == nil && string(rest) == "ull" {
				return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): null response body", resp.StatusCode, method, path)
			}
		}
		if err := br.UnreadByte(); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		break
	}
	if err := json.NewDecoder(br).Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): %w", resp.StatusCode, method, path, err)
		}
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// callerSession is the agent session running this command, so the daemon can
// file the action it takes under that agent's running turn. A shell the user
// opened in the session's terminal tab has none.
func callerSession() string {
	if os.Getenv(caller.ShellTerminalEnv) != "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
}
