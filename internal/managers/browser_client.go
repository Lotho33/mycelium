package managers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/core"
)

// BrowserAPIError is a structured non-2xx from the browser service
// ({"error","kind","domain"}).
type BrowserAPIError struct {
	Status int
	Kind   string
	Msg    string
	Domain string
}

// newBrowserAPIError builds the error for a non-2xx answer: the service's
// JSON {error, kind, domain} when it sent one, else the raw body.
func newBrowserAPIError(status int, body []byte) *BrowserAPIError {
	ae := &BrowserAPIError{Status: status, Msg: strings.TrimSpace(string(body))}
	var j struct{ Error, Kind, Domain string }
	if json.Unmarshal(body, &j) == nil {
		ae.Kind, ae.Domain = j.Kind, j.Domain
		if j.Error != "" {
			ae.Msg = j.Error
		}
	}
	return ae
}

func (e *BrowserAPIError) Error() string {
	if e.Kind != "" {
		return fmt.Sprintf("browser service: %s: %s", e.Kind, e.Msg)
	}
	return fmt.Sprintf("browser service: HTTP %d: %s", e.Status, e.Msg)
}

// browserClient is the process-wide client of the optional browser service,
// a separate process reached over HTTP/JSON: navigate/eval/sniff/fetch plus
// a readiness probe. It maps stipes-sdk's gen types to that API. Nil until
// ConnectBrowserClient; replaced at runtime when the dashboard changes the
// service address, hence atomic.
var browserClient atomic.Pointer[BrowserServiceClient]

// BrowserClient returns the current browser service client, nil when none
// is configured. Callers should read it once per operation.
func BrowserClient() *BrowserServiceClient { return browserClient.Load() }

// SetBrowserClient replaces the current client (nil = none); for tests.
func SetBrowserClient(c *BrowserServiceClient) { browserClient.Store(c) }

// Settings keys for the browser service, editable from the dashboard
// (Network tab). They take precedence over MYCELIUM_BROWSER_URL /
// MYCELIUM_BROWSER_API_KEY, so a deployment whose environment still carries
// outdated variable names can be fixed without editing the compose file.
const (
	BrowserURLSetting    = "browser_service_url"
	BrowserAPIKeySetting = "browser_service_api_key"
)

// BrowserServiceConfig returns the effective browser service URL and API
// key: the dashboard setting when set, else the environment.
func BrowserServiceConfig() (url, apiKey string) {
	url = strings.TrimSpace(Settings.GetString(BrowserURLSetting, ""))
	if url == "" {
		url = strings.TrimSpace(os.Getenv("MYCELIUM_BROWSER_URL"))
	}
	apiKey = strings.TrimSpace(Settings.GetString(BrowserAPIKeySetting, ""))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("MYCELIUM_BROWSER_API_KEY"))
	}
	return url, apiKey
}

// ApplyBrowserServiceConfig (re)connects the browser client from
// BrowserServiceConfig, or drops it when no URL is configured. Requests
// already in flight finish on the client they started with.
func ApplyBrowserServiceConfig() {
	url, apiKey := BrowserServiceConfig()
	if url == "" {
		browserClient.Store(nil)
		log.Printf("[server] servizio browser non configurato: mycelium.browser.* non disponibile, fetch upstream diretti")
		return
	}
	if err := ConnectBrowserClient(url, apiKey); err != nil {
		log.Printf("[server] browser service client setup failed: %v", err)
	}
}

// BrowserServiceClient is an HTTP client for the browser service's /v1 API.
type BrowserServiceClient struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// setAuth attaches the configured API key, if any, to req.
func (c *BrowserServiceClient) setAuth(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("X-Api-Key", c.apiKey)
	}
}

// ApplyAuth adds the API key to requests built outside this client (the HLS
// proxy's /v1/fetch relay). Safe on a nil client.
func (c *BrowserServiceClient) ApplyAuth(req *http.Request) {
	if c != nil {
		c.setAuth(req)
	}
}

// BaseURL is the browser service's base URL ("" on a nil client).
func (c *BrowserServiceClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// ConnectBrowserClient points BrowserClient at addr; apiKey is sent as
// X-Api-Key when set. It doesn't fail when the service is unreachable
// (calls fail on their own) but logs a background health check.
func ConnectBrowserClient(addr, apiKey string) error {
	client := &http.Client{Timeout: 65 * time.Second} // above the service's own per-call cap
	// The process-wide resolver only asks public DNS servers, which can't see
	// container names: in Docker, resolve through the container engine's DNS.
	if os.Getenv("MYCELIUM_DOCKER") == "1" {
		dockerResolver := &net.Resolver{PreferGo: true}
		dockerDialer := &net.Dialer{Timeout: 10 * time.Second, Resolver: dockerResolver}
		client.Transport = &http.Transport{
			DialContext: dockerDialer.DialContext,
		}
	}
	bc := &BrowserServiceClient{
		baseURL: strings.TrimSuffix(addr, "/"),
		apiKey:  apiKey,
		http:    client,
	}
	browserClient.Store(bc)
	core.SafeGo("managers/browser-client-health-check", func() {
		// Uses bc, not the package var a later call could replace.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if ready, engine, err := bc.Health(ctx); err != nil {
			log.Printf("[browser] extractor at %s not reachable yet: %v (will retry per-call)", addr, err)
		} else {
			log.Printf("[browser] extractor at %s: ready=%v engine=%s", addr, ready, engine)
		}
	})
	return nil
}

func (c *BrowserServiceClient) post(ctx context.Context, path string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("browser service %s: %w", path, err)
	}
	defer resp.Body.Close()
	// Generous cap: a trusted local sidecar, but never an unbounded read.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("browser service %s: %w", path, newBrowserAPIError(resp.StatusCode, respBody))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(respBody, out)
}

// NavigateVia navigates url, routing through proxyURL when non-empty.
func (c *BrowserServiceClient) NavigateVia(ctx context.Context, req *gen.NavigateRequest, proxyURL string) (*gen.NavigateResponse, error) {
	var out struct {
		HTML     string `json:"html"`
		FinalURL string `json:"final_url"`
	}
	body := map[string]any{
		"url": req.Url, "wait_for": req.WaitFor, "timeout_ms": req.TimeoutMs, "proxy_url": proxyURL,
	}
	if err := c.post(ctx, "/v1/navigate", body, &out); err != nil {
		return nil, err
	}
	return &gen.NavigateResponse{Html: out.HTML, FinalUrl: out.FinalURL}, nil
}

// EvalVia evaluates JS on url, routing through proxyURL when non-empty.
func (c *BrowserServiceClient) EvalVia(ctx context.Context, req *gen.EvalRequest, proxyURL string) (*gen.EvalResponse, error) {
	var out struct {
		Result string `json:"result"`
	}
	body := map[string]any{
		"url": req.Url, "js": req.Js, "timeout_ms": req.TimeoutMs, "proxy_url": proxyURL,
	}
	if err := c.post(ctx, "/v1/eval", body, &out); err != nil {
		return nil, err
	}
	return &gen.EvalResponse{Result: out.Result}, nil
}

// WaitInterceptVia sniffs network traffic, routing through proxyURL when
// non-empty; referer (optional) is sent as the Referer of the navigation.
func (c *BrowserServiceClient) WaitInterceptVia(ctx context.Context, req *gen.WaitInterceptRequest, proxyURL, referer string) (*gen.WaitInterceptResponse, error) {
	var out struct {
		InterceptedURL string            `json:"intercepted_url"`
		Headers        map[string]string `json:"headers"`
	}
	body := map[string]any{
		"trigger_url": req.TriggerUrl, "url_pattern": req.UrlPattern,
		"timeout_ms": req.TimeoutMs, "proxy_url": proxyURL,
	}
	if referer != "" {
		// An older cobweb ignores the unknown field (serde default).
		body["referer"] = referer
	}
	if err := c.post(ctx, "/v1/sniff", body, &out); err != nil {
		return nil, err
	}
	return &gen.WaitInterceptResponse{InterceptedUrl: out.InterceptedURL, Headers: out.Headers}, nil
}

// Health reports whether the browser service is ready and which engine it
// runs (dashboard status).
func (c *BrowserServiceClient) Health(ctx context.Context) (ready bool, engine string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return false, "", err
	}
	c.setAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	// Generous cap: a trusted local sidecar, but never an unbounded read.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false, "", newBrowserAPIError(resp.StatusCode, respBody)
	}
	var out struct {
		Ready  bool   `json:"ready"`
		Engine string `json:"engine"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return false, "", err
	}
	return out.Ready, out.Engine, nil
}
