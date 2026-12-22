package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.gutocarvalho.net/open/bolha/libretranslate-mcp/internal/relnotes"

	"gitlab.gutocarvalho.net/open/base/goweb/probe"
)

// maxBody bounds one MCP request. The text limit is in characters (maxChars, at most 4 bytes
// each in UTF-8, and JSON escaping can double that), so the body cap follows it.
func maxBody(maxChars int) int64 { return int64(maxChars)*8 + 16<<10 }

type server struct {
	cfg config
	lt  *ltClient
	mcp *mcp.Server

	probes *probe.Probes // /livez, /readyz and the stop
}

func newServer(cfg config) *server {
	s := &server{probes: probe.New(), cfg: cfg, lt: newLTClient(cfg)}
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: "libretranslate-mcp", Title: "LibreTranslate", Version: version}, &mcp.ServerOptions{
		Instructions: fmt.Sprintf("Machine translation with LibreTranslate, self-hosted by the bolha.io community. "+
			"Call languages to see which pairs exist. Texts are limited to %d characters per call; split longer ones. "+
			"Nothing is stored or logged.", cfg.maxChars),
	})
	s.addTools()
	return s
}

type translateIn struct {
	Text   string `json:"text" jsonschema:"the text to translate"`
	Source string `json:"source" jsonschema:"source language code (see languages), or auto to detect it"`
	Target string `json:"target" jsonschema:"target language code (see languages)"`
}

type detectIn struct {
	Text string `json:"text" jsonschema:"the text whose language to detect"`
}

type languagesOut struct {
	Languages []language `json:"languages"`
}

type detectOut struct {
	Detections []detection `json:"detections"`
}

// The tools mirror the official LibreTranslate MCP (names and arguments), written against the
// LibreTranslate REST API.
func (s *server) addTools() {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "translate",
		Description: fmt.Sprintf("Translate text from one language to another (up to %d characters per call). Returns the translation and up to 3 alternatives.", s.cfg.maxChars),
		Annotations: ro,
	}, s.translate)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "detect",
		Description: fmt.Sprintf("Detect the language of a text (up to %d characters).", s.cfg.maxChars),
		Annotations: ro,
	}, s.detect)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "languages",
		Description: "List the supported languages and which ones each can be translated to.",
		Annotations: ro,
	}, s.languages)
}

func ptr[T any](v T) *T { return &v }

// checkText applies the size limit before anything reaches LibreTranslate.
func (s *server) checkText(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("text is empty")
	}
	if n := utf8.RuneCountInString(text); n > s.cfg.maxChars {
		return fmt.Errorf("text has %d characters, the limit is %d per call: split it", n, s.cfg.maxChars)
	}
	return nil
}

// toolErr turns an error into a tool result the model can read. Only our own messages go out;
// anything else becomes a generic one.
func toolErr(err error) *mcp.CallToolResult {
	msg := err.Error()
	switch {
	case errors.Is(err, errBusy), errors.Is(err, context.DeadlineExceeded):
		msg = errBusy.Error()
	case errors.Is(err, errUpstream):
		msg = errUpstream.Error()
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// logCall records what was called, how it went and the size, never the text.
func logCall(tool string, chars int, start time.Time, err error) {
	status := "ok"
	if err != nil {
		status = "error"
		switch {
		case errors.Is(err, errBusy):
			status = "busy"
		case errors.Is(err, errUpstream):
			status = "upstream"
		}
	}
	log.Printf("tool=%s status=%s chars=%d ms=%d", tool, status, chars, time.Since(start).Milliseconds())
}

func (s *server) translate(ctx context.Context, _ *mcp.CallToolRequest, in translateIn) (*mcp.CallToolResult, translation, error) {
	start := time.Now()
	chars := utf8.RuneCountInString(in.Text)
	if err := s.checkText(in.Text); err != nil {
		logCall("translate", chars, start, err)
		return toolErr(err), translation{}, nil
	}
	if in.Source == "" || in.Target == "" {
		err := errors.New("source and target are required (use languages to list the codes)")
		logCall("translate", chars, start, err)
		return toolErr(err), translation{}, nil
	}
	out, err := s.lt.translate(ctx, in.Text, in.Source, in.Target)
	logCall("translate", chars, start, err)
	if err != nil {
		return toolErr(err), translation{}, nil
	}
	return nil, out, nil
}

func (s *server) detect(ctx context.Context, _ *mcp.CallToolRequest, in detectIn) (*mcp.CallToolResult, detectOut, error) {
	start := time.Now()
	chars := utf8.RuneCountInString(in.Text)
	if err := s.checkText(in.Text); err != nil {
		logCall("detect", chars, start, err)
		return toolErr(err), detectOut{}, nil
	}
	out, err := s.lt.detect(ctx, in.Text)
	logCall("detect", chars, start, err)
	if err != nil {
		return toolErr(err), detectOut{}, nil
	}
	return nil, detectOut{Detections: out}, nil
}

func (s *server) languages(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, languagesOut, error) {
	start := time.Now()
	out, err := s.lt.languages(ctx)
	logCall("languages", 0, start, err)
	if err != nil {
		return toolErr(err), languagesOut{}, nil
	}
	return nil, languagesOut{Languages: out}, nil
}

func (s *server) routes() http.Handler {
	// Stateless: no session to keep, any replica can answer, GET and DELETE get 405.
	// The SDK logs nothing unless given a logger, so message bodies never reach the logs.
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	limit := maxBody(s.cfg.maxChars)

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	}
	s.probes.Register(mux) // /livez and /readyz
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /health", ok)
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
	})
	mux.Handle("GET /release-notes.json", relnotes.JSONHandler("libretranslate-mcp", version, releases))
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		mcpHandler.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "libretranslate-mcp "+version+": an MCP server, POST /mcp. See https://mcp.bolha.io\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
	})
	return recoverPanics(securityHeaders(mux))
}

// securityHeaders go on every response. Nothing here is a page, so the CSP allows nothing.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// recoverPanics turns a panic in one request into a 500 for that request only, and logs the
// stack. The client never sees the panic text.
func recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("panic", "method", r.Method, "path", r.URL.Path, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
