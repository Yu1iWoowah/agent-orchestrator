package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// This is the stdio MCP server AO passes to every chat session (ao-mcp, or
// `ao mcp` without it), so the agent sees html_preview and html_render in its
// tool list, media_post (media.go), the design canvas tools when the canvas
// is on (canvas.go), and the computer use tools when the session has computer
// use (cua.go). The agent's harness spawns it outside the shell sandbox, so it
// reaches the loopback daemon even when the agent's own shell commands cannot.
// The protocol (framing, version negotiation, lifecycle, errors) is the
// official MCP Go SDK's; this package only defines the tools.

const (
	// maxMCPHTMLChars caps a tool's html argument.
	maxMCPHTMLChars = 512_000
)

// Version is the ao-mcp build's version, set at link time.
var Version = "dev"

// Daemon is the daemon API the tools call. Paths are relative to /api/v1/.
type Daemon interface {
	GetJSON(ctx context.Context, path string, out any) error
	PostJSON(ctx context.Context, path string, body, out any) error
}

type server struct {
	daemon Daemon
	mcp    *mcp.Server

	// cuaMu guards the computer-use tools, which are added to mcp the first
	// time the daemon can list them.
	cuaMu     sync.Mutex
	cuaLoaded bool
	cuaNames  map[string]bool
}

// Serve answers MCP messages from in on out until in ends.
func Serve(ctx context.Context, in io.Reader, out io.Writer, daemon Daemon, version string) error {
	return newServer(daemon, version).serve(ctx, in, out)
}

func (s *server) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	transport := &mcp.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}}
	return s.mcp.Run(ctx, transport)
}

func newServer(daemon Daemon, version string) *server {
	s := &server{daemon: daemon}
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: "ao", Version: version}, &mcp.ServerOptions{
		// Tools only; the SDK's default would also advertise logging.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}},
	})
	if strings.TrimSpace(os.Getenv("AO_SESSION_ID")) != "" {
		s.mcp.AddTool(htmlPreviewTool, s.callHTMLPreview)
		s.mcp.AddTool(htmlRenderTool, s.callHTMLRender)
		s.mcp.AddTool(mediaPostTool, s.callMediaPost)
	}
	s.addCanvasTools()
	// Computer use tools come from the daemon, so they are listed lazily: each
	// tools/list, or call of a tool that is not one of the HTML tools, tries
	// again until the daemon can list them. HTML calls never wait on it.
	s.mcp.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if needsCuaTools(method, req) {
				s.loadCuaTools(ctx)
			}
			return next(ctx, method, req)
		}
	})
	return s
}

// IsFixedTool reports whether name is one of the MCP server's built-in tools.
func IsFixedTool(name string) bool {
	return name == htmlPreviewTool.Name || name == htmlRenderTool.Name || name == mediaPostTool.Name || isCanvasTool(name)
}

// needsCuaTools reports whether a request may need the computer-use tools:
// a tools/list, or a tools/call of a tool that is not an HTML, media or
// canvas tool.
func needsCuaTools(method string, req mcp.Request) bool {
	switch method {
	case "tools/list":
		return true
	case "tools/call":
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || call.Params == nil {
			return true
		}
		return !IsFixedTool(call.Params.Name)
	}
	return false
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type mcpToolArgs struct {
	HTML     string `json:"html"`
	Title    string `json:"title"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Artifact bool   `json:"artifact"`
}

// readMCPToolArgs decodes a call's arguments and returns the session it acts in.
func readMCPToolArgs(req *mcp.CallToolRequest) (mcpToolArgs, string, error) {
	raw := req.Params.Arguments
	var args mcpToolArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return args, "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if utf8.RuneCountInString(args.HTML) > maxMCPHTMLChars || len(args.HTML) > MaxRenderFileBytes {
		return args, "", fmt.Errorf("html is too long; the limit is %d characters and %d bytes", maxMCPHTMLChars, MaxRenderFileBytes)
	}
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	if sessionID == "" {
		return args, "", errors.New("ao mcp must run inside an Orchestrator chat session (AO_SESSION_ID is not set)")
	}
	return args, sessionID, nil
}

// postRender inlines a page's local images and shows it in the session's
// thread.
func (s *server) postRender(ctx context.Context, sessionID, html, title string, height int, artifact bool) (RenderResponse, error) {
	var resp RenderResponse
	html, missing, err := InlineLocalImages(html)
	if err != nil {
		return resp, err
	}
	if len(missing) > 0 {
		return resp, MissingImagesError(missing)
	}
	path := "sessions/" + url.PathEscape(sessionID) + "/renders"
	err = s.daemon.PostJSON(ctx, path, RenderRequest{HTML: html, Title: title, Height: height, Artifact: artifact}, &resp)
	return resp, err
}

// postRenderCheck inlines a page's local images and has the desktop app
// screenshot it; missing lists the images it could not read.
func (s *server) postRenderCheck(ctx context.Context, sessionID, html string, width int) (resp RenderCheckResponse, missing []string, err error) {
	html, missing, err = InlineLocalImages(html)
	if err != nil {
		return resp, nil, err
	}
	path := "sessions/" + url.PathEscape(sessionID) + "/renders/check"
	err = s.daemon.PostJSON(ctx, path, RenderCheckRequest{HTML: html, Width: width}, &resp)
	return resp, missing, err
}

// Every failure is a tool result the agent can read and act on, never a
// protocol error.
func mcpToolError(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{mcpText(err.Error())}, IsError: true}
}

func mcpText(text string) *mcp.TextContent {
	return &mcp.TextContent{Text: text}
}

func (s *server) callHTMLPreview(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, sessionID, err := readMCPToolArgs(req)
	if err != nil {
		return mcpToolError(err), nil
	}
	if args.Width == 0 {
		args.Width = DefaultRenderWidth
	}
	resp, missing, err := s.postRenderCheck(ctx, sessionID, args.HTML, args.Width)
	if err != nil {
		return mcpToolError(err), nil
	}
	screenshot, err := base64.StdEncoding.DecodeString(resp.Screenshot.Data)
	if err != nil {
		return mcpToolError(fmt.Errorf("decode screenshot: %w", err)), nil
	}
	note := ""
	if resp.Network == "none" {
		note = CheckOfflineNote
	}
	report, err := json.Marshal(struct {
		Width           int      `json:"width"`
		ContentHeight   int      `json:"contentHeight"`
		ConsoleMessages any      `json:"consoleMessages"`
		MissingImages   []string `json:"missingImages,omitempty"`
		Note            string   `json:"note,omitempty"`
	}{args.Width, resp.ContentHeight, resp.ConsoleMessages, missing, note})
	if err != nil {
		return mcpToolError(err), nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.ImageContent{MIMEType: "image/png", Data: screenshot},
		mcpText(string(report)),
	}}, nil
}

func (s *server) callHTMLRender(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, sessionID, err := readMCPToolArgs(req)
	if err != nil {
		return mcpToolError(err), nil
	}
	if args.Height == 0 {
		args.Height = DefaultRenderHeight
	}
	resp, err := s.postRender(ctx, sessionID, args.HTML, args.Title, args.Height, args.Artifact)
	if err != nil {
		return mcpToolError(err), nil
	}
	text := ShownText(resp.RenderID)
	if line := ArtifactLine(resp); line != "" {
		text += "\n" + line
	}
	return &mcp.CallToolResult{Content: []mcp.Content{mcpText(text)}}, nil
}

// The tool text follows T3's html tools, with AO's own rules from
// skillassets/using-ao/commands/render.md.
const (
	mcpPageRules = `Write one self-contained HTML document with inline <style> and <script>. ` +
		`Remote https:// resources, such as a CDN chart library, load as they are; relative URLs do not resolve. ` +
		`A local image written as an absolute path (src="/abs/shot.png", CSS url(/abs/bg.webp), or a JS string) ` +
		`is put into the page: PNG, JPEG, GIF, WebP, AVIF, SVG, BMP, or ICO, up to 10 MiB each.`
	mcpLayoutGuide = `The frame is borderless on the thread background, as wide as the reply column, and its left edge lines up with your text. ` +
		`Use a fluid width with no outer padding, card, border, or banner title: the page is part of your reply. ` +
		`An expanded page opens in a dialog up to 1024 px wide that fits its height, and Orchestrator centers a top-level block that has a maximum width. ` +
		`Give charts fixed pixel heights. Do not size html or body with 100vh or height: 100%; the frame grows to fit the page, and viewport heights make it grow again. ` +
		`Scripts run in a sandbox with no access to Orchestrator, cookies, or storage. Links open in the user's browser.`
	mcpThemeGuide = `Orchestrator injects its active theme as CSS custom properties on :root, and they follow light/dark mode live: ` +
		`--background (identical to the thread), --foreground, --muted, --muted-foreground, --card, --card-foreground, --popover, ` +
		`--border, --border-strong, --primary, --primary-foreground, --accent, --accent-foreground, --success, --warning, ` +
		`--destructive, --code, --link, --chart-1 ... --chart-6 (categorical series), --radius, --font-sans, --font-mono. ` +
		`The base stylesheet sets the page background, text color, and font from these, sets body margin to 0, and hides the page scrollbar. ` +
		`Use the variables, not hard-coded colors, so the page reads correctly in both themes.`
)

var mcpHTMLSchema = map[string]any{
	"type": "string", "minLength": 1, "maxLength": maxMCPHTMLChars,
	"description": "A complete, self-contained HTML document.",
}

func boolPtr(v bool) *bool { return &v }

var htmlPreviewTool = &mcp.Tool{
	Name:  "html_preview",
	Title: "Preview HTML",
	Description: "Load an HTML page in the Orchestrator desktop app the way readers see it. Returns a PNG screenshot, " +
		"contentHeight (the height the page needs at this width), and the page's console messages. " +
		"Call it before html_render. Read the screenshot, and fix every console error. " +
		"The check needs the Orchestrator desktop app; without it, publish without a check. " +
		mcpPageRules + " The page gets the theme variables and layout described in html_render.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"html": mcpHTMLSchema,
			"width": map[string]any{
				"type": "integer", "minimum": 240, "maximum": 1600,
				"description": "Viewport width in CSS pixels, 240-1600. Defaults to 720, the reply column; use 390 to check phones.",
			},
		},
		"required": []string{"html"},
	},
	Annotations: &mcp.ToolAnnotations{
		Title: "Preview HTML", ReadOnlyHint: true, DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(true),
	},
}

var htmlRenderTool = &mcp.Tool{
	Name:  "html_render",
	Title: "Render HTML",
	Description: "Show a finished HTML page (chart, table, diagram, image collage, mockup) inline in this chat thread, " +
		"above your final reply. Preview it with html_preview first, then call this before you write the reply. " +
		"The reader already sees the page, so the reply must not announce it, say where it is, or restate it: " +
		"add only what the page does not say. Use this tool, not a built-in visualize skill: Orchestrator does not show those. " +
		mcpPageRules + " " + mcpLayoutGuide + " " + mcpThemeGuide,
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"html": mcpHTMLSchema,
			"title": map[string]any{
				"type": "string", "minLength": 1, "maxLength": 200, "description": "Short name for the page.",
			},
			"height": map[string]any{
				"type": "integer", "minimum": 80, "maximum": 2000,
				"description": "Frame height in CSS pixels, 80-2000; defaults to 400. Orchestrator measures the page when " +
					"you publish it, so this is used only when the desktop app is not running. The frame then fits the page.",
			},
			"artifact": map[string]any{
				"type": "boolean",
				"description": "Also keep the page as a session artifact, a deliverable the user keeps. " +
					"Set it only when the user asks to keep the page, then run ao artifact add on the path this " +
					"returns, or the page may not be listed as an artifact.",
			},
		},
		"required": []string{"html", "title"},
	},
	// Not read-only: with artifact it writes a file to the artifact directory.
	Annotations: &mcp.ToolAnnotations{
		Title: "Render HTML", ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: false, OpenWorldHint: boolPtr(true),
	},
}
