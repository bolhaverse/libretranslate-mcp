package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.gutocarvalho.net/open/bolha/libretranslate-mcp/internal/relnotes"
)

// fakeLT stands in for LibreTranslate. block, when set, holds /translate until closed.
type fakeLT struct {
	calls  atomic.Int32
	status int
	block  chan struct{}
}

func (f *fakeLT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if f.block != nil {
		<-f.block
	}
	if f.status != 0 {
		// LibreTranslate errors can echo the input: it must never reach the client.
		r.ParseForm()
		w.WriteHeader(f.status)
		json.NewEncoder(w).Encode(map[string]string{"error": "bad input: " + r.Form.Get("q")})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/languages":
		json.NewEncoder(w).Encode([]language{{Code: "en", Name: "English", Targets: []string{"pt"}}, {Code: "pt", Name: "Portuguese", Targets: []string{"en"}}})
	case "/detect":
		json.NewEncoder(w).Encode([]detection{{Language: "pt", Confidence: 90}})
	case "/translate":
		r.ParseForm()
		json.NewEncoder(w).Encode(translation{TranslatedText: "EN(" + r.Form.Get("q") + ")" + r.Form.Get("source") + "-" + r.Form.Get("target")})
	default:
		http.NotFound(w, r)
	}
}

func testConfig(lt string) config {
	return config{listen: ":0", apiURL: lt, maxChars: 50, concurrency: 2, wait: 200 * time.Millisecond, timeout: 2 * time.Second}
}

// setup runs the real routes against a fake LibreTranslate and returns an MCP client session.
func setup(t *testing.T, f *fakeLT, mod func(*config)) (*httptest.Server, *mcp.ClientSession) {
	t.Helper()
	lt := httptest.NewServer(f)
	t.Cleanup(lt.Close)
	cfg := testConfig(lt.URL)
	if mod != nil {
		mod(&cfg)
	}
	ts := httptest.NewServer(newServer(cfg).routes())
	t.Cleanup(ts.Close)
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return ts, cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return res, b.String()
}

// The tools keep the official LibreTranslate MCP's names and arguments.
func TestToolsMirrorTheOfficialServer(t *testing.T) {
	_, cs := setup(t, &fakeLT{}, nil)
	if got := cs.InitializeResult().ServerInfo.Version; got != version {
		t.Fatalf("serverInfo.version %q, want %q (the showcase reads it)", got, version)
	}
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"translate": {"text", "source", "target"}, "detect": {"text"}, "languages": nil}
	if len(res.Tools) != len(want) {
		t.Fatalf("%d tools", len(res.Tools))
	}
	for _, tool := range res.Tools {
		args, ok := want[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool %s", tool.Name)
		}
		schema, _ := json.Marshal(tool.InputSchema)
		for _, a := range args {
			if !strings.Contains(string(schema), `"`+a+`"`) {
				t.Errorf("%s: no argument %q in %s", tool.Name, a, schema)
			}
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked read-only", tool.Name)
		}
	}
}

func TestToolsCallLibreTranslate(t *testing.T) {
	_, cs := setup(t, &fakeLT{}, nil)
	if res, text := call(t, cs, "translate", map[string]any{"text": "olá", "source": "pt", "target": "en"}); res.IsError || !strings.Contains(text, "EN(olá)pt-en") {
		t.Fatalf("translate: %v %s", res.IsError, text)
	}
	if res, text := call(t, cs, "detect", map[string]any{"text": "olá"}); res.IsError || !strings.Contains(text, `"language":"pt"`) {
		t.Fatalf("detect: %s", text)
	}
	if res, text := call(t, cs, "languages", map[string]any{}); res.IsError || !strings.Contains(text, "Portuguese") {
		t.Fatalf("languages: %s", text)
	}
}

// Over the limit, empty or incomplete calls never reach LibreTranslate.
func TestLimitsAreCheckedFirst(t *testing.T) {
	f := &fakeLT{}
	_, cs := setup(t, f, nil)
	for _, args := range []map[string]any{
		{"text": strings.Repeat("á", 51), "source": "pt", "target": "en"},
		{"text": "   ", "source": "pt", "target": "en"},
		{"text": "olá", "source": "", "target": "en"},
	} {
		if res, text := call(t, cs, "translate", args); !res.IsError || text == "" {
			t.Fatalf("accepted %v", args)
		}
	}
	if res, _ := call(t, cs, "translate", map[string]any{"text": strings.Repeat("á", 50), "source": "pt", "target": "en"}); res.IsError {
		t.Fatal("exactly the limit was refused")
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("LibreTranslate called %d times, want 1", n)
	}
}

// A body far over the limit is cut at the HTTP layer, before the JSON is even parsed.
func TestBodyIsCapped(t *testing.T) {
	f := &fakeLT{}
	ts, _ := setup(t, f, nil)
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"translate","arguments":{"text":"` +
		strings.Repeat("a", int(maxBody(50))+10) + `","source":"pt","target":"en"}}}`
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode == 200 && !strings.Contains(string(body), "error") {
		t.Fatalf("big body accepted: %d %.200s", res.StatusCode, body)
	}
	if f.calls.Load() != 0 {
		t.Fatal("big body reached LibreTranslate")
	}
}

// With every slot taken for the whole wait, the call answers "busy" instead of piling up.
func TestBusyWhenSlotsAreTaken(t *testing.T) {
	f := &fakeLT{block: make(chan struct{})}
	_, cs := setup(t, f, func(c *config) { c.concurrency = 1 })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		call(t, cs, "translate", map[string]any{"text": "um", "source": "pt", "target": "en"})
	}()
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	res, text := call(t, cs, "translate", map[string]any{"text": "dois", "source": "pt", "target": "en"})
	close(f.block)
	wg.Wait()
	if !res.IsError || !strings.Contains(text, "busy") {
		t.Fatalf("second call: %v %q", res.IsError, text)
	}
}

// LibreTranslate's error body (which can echo the input) never goes back to the client.
func TestUpstreamErrorsAreGeneric(t *testing.T) {
	_, cs := setup(t, &fakeLT{status: 400}, nil)
	res, text := call(t, cs, "translate", map[string]any{"text": "segredo", "source": "pt", "target": "en"})
	if !res.IsError || strings.Contains(text, "segredo") || strings.Contains(text, "400") {
		t.Fatalf("got %q", text)
	}
}

// The log has the tool, the status and the size, never the text.
func TestLogsNeverHoldTheText(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	_, cs := setup(t, &fakeLT{}, nil)
	call(t, cs, "translate", map[string]any{"text": "texto-privado", "source": "pt", "target": "en"})
	call(t, cs, "detect", map[string]any{"text": "texto-privado"})
	call(t, cs, "translate", map[string]any{"text": strings.Repeat("texto-privado", 10), "source": "pt", "target": "en"})
	out := buf.String()
	if strings.Contains(out, "texto-privado") || !strings.Contains(out, "tool=translate status=ok chars=13") {
		t.Fatalf("log: %s", out)
	}
}

// In the cluster the gateway connects from a pod address with Host: mcp.bolha.io, which the SDK
// accepts. From a loopback address it refuses a foreign Host (DNS rebinding protection), so a
// local probe must use the real host: this test pins both halves.
func TestAnswersTheGatewayHost(t *testing.T) {
	ts, _ := setup(t, &fakeLT{}, nil)
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(init))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), `"version":"`+version+`"`) {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if g, _ := http.Get(ts.URL + "/mcp"); g.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp: %d (stateless servers answer 405)", g.StatusCode)
	}
	req, _ = http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(init))
	req.Host = "evil.example"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if r2, err := http.DefaultClient.Do(req); err != nil || r2.StatusCode != http.StatusForbidden {
		t.Fatalf("loopback with a foreign Host must be refused")
	}
}

func TestSecurityHeadersEverywhere(t *testing.T) {
	ts, _ := setup(t, &fakeLT{}, nil)
	for _, p := range []string{"/", "/healthz", "/health", "/release-notes.json", "/nope", "/mcp"} {
		res, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: missing headers", p)
		}
	}
	res, _ := http.Get(ts.URL + "/release-notes.json")
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), `"app": "libretranslate-mcp"`) {
		t.Fatalf("/release-notes.json: %s", body)
	}
}

// Every VERSION needs its CHANGELOG.md entry: the release notes come from it.
func TestChangelogHasVersion(t *testing.T) {
	if err := relnotes.Check(changelog, versionFile); err != nil {
		t.Fatal(err)
	}
}

func TestPanicIsContained(t *testing.T) {
	h := recoverPanics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret detail") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("panic: %d %q", rec.Code, rec.Body.String())
	}
}

// The container healthcheck must follow LIBRETRANSLATE_MCP_LISTEN, whatever form it takes.
func TestHealthURL(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		"[::]:9000":      "http://127.0.0.1:9000/healthz",
		"127.0.0.1:7000": "http://127.0.0.1:7000/healthz",
		"[::1]:7000":     "http://[::1]:7000/healthz",
	} {
		got, err := healthURL(listen)
		if err != nil || got != want {
			t.Errorf("healthURL(%q) = %q, %v; want %q", listen, got, err, want)
		}
	}
	if _, err := healthURL("8080"); err == nil {
		t.Error("a bare port without ':' must be rejected")
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("LIBRETRANSLATE_MCP_API_URL", "")
	if _, err := loadConfig(); err == nil {
		t.Fatal("missing API URL accepted")
	}
	for _, bad := range []string{"libretranslate", "ftp://x", "http://"} {
		t.Setenv("LIBRETRANSLATE_MCP_API_URL", bad)
		if _, err := loadConfig(); err == nil {
			t.Fatalf("API URL %q accepted", bad)
		}
	}
	t.Setenv("LIBRETRANSLATE_MCP_API_URL", "http://libretranslate.bolha-tools.svc.cluster.local")
	c, err := loadConfig()
	if err != nil || c.maxChars != 5000 || c.concurrency != 2 || c.timeout != 30*time.Second {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for k, v := range map[string]string{"LIBRETRANSLATE_MCP_MAX_CHARS": "0", "LIBRETRANSLATE_MCP_CONCURRENCY": "x", "LIBRETRANSLATE_MCP_TIMEOUT": "2m", "LIBRETRANSLATE_MCP_LISTEN": "8080"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
}

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	m.Run()
}
