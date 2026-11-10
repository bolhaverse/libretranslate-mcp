package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// errBusy means every slot stayed taken for the whole wait.
var errBusy = errors.New("the translation service is busy, try again in a moment")

// errUpstream hides LibreTranslate's own error text: it can echo the input.
var errUpstream = errors.New("the translation service could not handle this request")

// ltClient calls the LibreTranslate REST API. It is the only place that talks to the instance,
// and it owns the limits: one semaphore for every call, a wait for a slot, a timeout per call
// and bounded response reads.
type ltClient struct {
	base    string
	key     string
	http    *http.Client
	slots   chan struct{}
	wait    time.Duration
	timeout time.Duration
}

func newLTClient(cfg config) *ltClient {
	return &ltClient{
		base:    strings.TrimRight(cfg.apiURL, "/"),
		key:     cfg.apiKey,
		http:    &http.Client{Timeout: cfg.timeout},
		slots:   make(chan struct{}, cfg.concurrency),
		wait:    cfg.wait,
		timeout: cfg.timeout,
	}
}

// acquire takes a slot or gives up after the wait (or when the caller goes away).
func (c *ltClient) acquire(ctx context.Context) (func(), error) {
	t := time.NewTimer(c.wait)
	defer t.Stop()
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-t.C:
		return nil, errBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// call sends one request and decodes the JSON answer into out. LibreTranslate errors become
// errUpstream with the status only; the body is never passed on.
func (c *ltClient) call(ctx context.Context, method, path string, form url.Values, out any) error {
	release, err := c.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var body io.Reader
	if form != nil {
		if c.key != "" {
			form.Set("api_key", c.key)
		}
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req) // #nosec G704 -- base URL is the operator's LIBRETRANSLATE_MCP_API_URL, paths are constants
	if err != nil {
		if ctx.Err() != nil {
			return errBusy
		}
		return errUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // #nosec G104 -- draining only
		return fmt.Errorf("%w (status %d)", errUpstream, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
		return errUpstream
	}
	return nil
}

type language struct {
	Code    string   `json:"code" jsonschema:"language code, e.g. pt"`
	Name    string   `json:"name" jsonschema:"language name in English"`
	Targets []string `json:"targets,omitempty" jsonschema:"codes this language can be translated to"`
}

func (c *ltClient) languages(ctx context.Context) ([]language, error) {
	var out []language
	err := c.call(ctx, http.MethodGet, "/languages", nil, &out)
	return out, err
}

type detection struct {
	Language   string  `json:"language" jsonschema:"detected language code"`
	Confidence float64 `json:"confidence" jsonschema:"confidence from 0 to 100"`
}

func (c *ltClient) detect(ctx context.Context, text string) ([]detection, error) {
	var out []detection
	err := c.call(ctx, http.MethodPost, "/detect", url.Values{"q": {text}}, &out)
	return out, err
}

type translation struct {
	TranslatedText   string     `json:"translatedText"`
	Alternatives     []string   `json:"alternatives,omitempty"`
	DetectedLanguage *detection `json:"detectedLanguage,omitempty"`
}

func (c *ltClient) translate(ctx context.Context, text, source, target string) (translation, error) {
	var out translation
	form := url.Values{"q": {text}, "source": {source}, "target": {target}, "format": {"text"}, "alternatives": {"3"}}
	err := c.call(ctx, http.MethodPost, "/translate", form, &out)
	return out, err
}
