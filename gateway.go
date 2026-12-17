package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Set on every forwarded request and refused on arrival, so a provider that
// points back at the gateway fails at once instead of looping.
const loopHeader = "X-Agentgateway"

type Gateway struct {
	providers       map[string]*Provider
	token           string
	defaultProvider string
	streamUsage     bool
	maxBody         int64
	client          *http.Client
	usage           *usageLog
	callers         *callerCache
	now             func() time.Time

	modelsMu  sync.Mutex
	modelsAt  time.Time
	modelsOut []modelEntry
}

type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

func newClient(headerTimeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
	}
	// No overall timeout: a stream lasts as long as the model writes. A
	// caller that goes away cancels the upstream request with it.
	return &http.Client{Transport: tr}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		writeJSON(w, 200, map[string]any{"ok": true, "version": version, "providers": sortedSlugs(g.providers)})
		return
	}
	if !g.authorized(r) {
		writeErr(w, 401, "authentication_error", "Missing or wrong gateway key")
		return
	}
	switch {
	case r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || r.URL.Path == "/models"):
		g.models(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/usage":
		g.usageSummary(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/"):
		g.proxy(w, r)
	default:
		writeErr(w, 404, "not_found", "Not found: "+r.Method+" "+r.URL.Path)
	}
}

func (g *Gateway) authorized(r *http.Request) bool {
	got := ""
	if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
		got = strings.TrimSpace(a[7:])
	} else if k := r.Header.Get("X-Api-Key"); k != "" {
		got = strings.TrimSpace(k)
	}
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(g.token)) == 1
}

// resolve splits "provider/model" at the first slash. The rest may hold
// slashes of its own: "liteit/openrouter/deepseek/x" is model
// "openrouter/deepseek/x" at liteit.
func (g *Gateway) resolve(model string) (*Provider, string, error) {
	if i := strings.IndexByte(model, '/'); i > 0 {
		if p, ok := g.providers[model[:i]]; ok {
			return p, model[i+1:], nil
		}
	}
	if p, ok := g.providers[g.defaultProvider]; ok && g.defaultProvider != "" {
		return p, model, nil
	}
	return nil, "", fmt.Errorf("model %q names no provider here; write it as provider/model, with provider one of: %s",
		model, strings.Join(sortedSlugs(g.providers), ", "))
}

func (g *Gateway) proxy(w http.ResponseWriter, r *http.Request) {
	start := g.now()
	rec := Record{Time: start, Caller: g.callers.name(r.RemoteAddr), Path: r.URL.Path}
	defer func() {
		rec.Ms = g.now().Sub(start).Milliseconds()
		g.usage.write(rec)
	}()
	fail := func(status int, typ, msg string) {
		rec.Status, rec.Error = status, msg
		writeErr(w, status, typ, msg)
	}

	if r.Header.Get(loopHeader) != "" {
		fail(508, "loop_detected", "This request already passed the gateway once: a provider points back at it")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.maxBody))
	if err != nil {
		fail(413, "invalid_request_error", "Request body too large or unreadable")
		return
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		fail(400, "invalid_request_error", "Request body is not a JSON object")
		return
	}
	var model string
	_ = json.Unmarshal(req["model"], &model)
	rec.Model = model
	if model == "" {
		fail(400, "invalid_request_error", "Request has no model")
		return
	}
	p, upstreamModel, err := g.resolve(model)
	if err != nil {
		fail(404, "model_not_found", err.Error())
		return
	}
	rec.Provider = p.Slug
	req["model"], _ = json.Marshal(upstreamModel)
	var stream bool
	_ = json.Unmarshal(req["stream"], &stream)
	rec.Stream = stream
	if stream && g.streamUsage {
		if _, ok := req["stream_options"]; !ok {
			req["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		fail(400, "invalid_request_error", "Request could not be re-encoded")
		return
	}

	target := p.BaseURL + strings.TrimPrefix(r.URL.Path, "/v1")
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	ureq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(bytes.TrimRight(out.Bytes(), "\n")))
	if err != nil {
		fail(500, "gateway_error", "Could not build the upstream request")
		return
	}
	ureq.Header.Set("Content-Type", "application/json")
	ureq.Header.Set("Authorization", "Bearer "+p.Key)
	ureq.Header.Set(loopHeader, "1")
	if a := r.Header.Get("Accept"); a != "" {
		ureq.Header.Set("Accept", a)
	}
	// The caller's own User-Agent: some providers sit behind Cloudflare,
	// which turns away library defaults.
	ua := r.Header.Get("User-Agent")
	if ua == "" {
		ua = "agentgateway/" + version
	}
	ureq.Header.Set("User-Agent", ua)

	resp, err := g.client.Do(ureq)
	if err != nil {
		if errors.Is(r.Context().Err(), context.Canceled) {
			rec.Status, rec.Error = 499, "caller went away before the provider answered"
			return
		}
		fail(502, "upstream_error", "Provider "+p.Slug+" could not be reached: "+redact(err.Error()))
		return
	}
	defer resp.Body.Close()
	rec.Status = resp.StatusCode

	for k, vs := range resp.Header {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	tap := &usageTap{sse: strings.Contains(resp.Header.Get("Content-Type"), "event-stream"), keepErr: resp.StatusCode >= 400}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if rec.FirstByteMs == 0 {
				rec.FirstByteMs = g.now().Sub(start).Milliseconds()
			}
			tap.feed(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				rec.Error = "caller went away mid-answer"
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if rerr != io.EOF && rec.Error == "" {
				rec.Error = "upstream stream broke: " + redact(rerr.Error())
			}
			break
		}
	}
	tap.finish()
	rec.PromptTokens, rec.CompletionTokens = tap.prompt, tap.completion
	if tap.keepErr && rec.Error == "" {
		rec.Error = redact(string(tap.errBody))
	}
}

var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Content-Length": true,
}

// usageTap reads the token counts out of an answer as it passes, without
// holding up the bytes: from the last SSE event that has "usage", or from the
// JSON body of a plain answer.
type usageTap struct {
	sse        bool
	keepErr    bool
	line       []byte
	body       []byte
	errBody    []byte
	prompt     int
	completion int
}

const maxTapBody = 8 << 20

func (t *usageTap) feed(b []byte) {
	if t.keepErr && len(t.errBody) < 512 {
		t.errBody = append(t.errBody, b[:min(len(b), 512-len(t.errBody))]...)
	}
	if !t.sse {
		if len(t.body)+len(b) <= maxTapBody {
			t.body = append(t.body, b...)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(t.line)+len(b) <= 1<<20 {
				t.line = append(t.line, b...)
			} else {
				t.line = t.line[:0]
			}
			return
		}
		t.line = append(t.line, b[:i]...)
		t.event(t.line)
		t.line = t.line[:0]
		b = b[i+1:]
	}
}

func (t *usageTap) event(line []byte) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) || !bytes.Contains(line, []byte(`"usage"`)) {
		return
	}
	t.read(bytes.TrimSpace(line[5:]))
}

func (t *usageTap) read(js []byte) {
	var v struct {
		Usage *struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Input      int `json:"input_tokens"`
			Output     int `json:"output_tokens"`
		} `json:"usage"`
		// The Responses API puts it inside the finished response.
		Response *struct {
			Usage *struct {
				Input  int `json:"input_tokens"`
				Output int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(js, &v) != nil {
		return
	}
	if u := v.Usage; u != nil && (u.Prompt+u.Completion+u.Input+u.Output) > 0 {
		t.prompt, t.completion = max(u.Prompt, u.Input), max(u.Completion, u.Output)
	} else if v.Response != nil && v.Response.Usage != nil {
		t.prompt, t.completion = v.Response.Usage.Input, v.Response.Usage.Output
	}
}

func (t *usageTap) finish() {
	if t.sse {
		if len(t.line) > 0 {
			t.event(t.line)
		}
		return
	}
	t.read(t.body)
}

// models lists every provider's models with the provider in front, read
// from each provider's /models and kept five minutes. A provider whose list
// cannot be read gives the panel's list instead.
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	g.modelsMu.Lock()
	defer g.modelsMu.Unlock()
	if g.modelsOut == nil || g.now().Sub(g.modelsAt) > 5*time.Minute {
		g.modelsOut = g.fetchModels(r.Context())
		g.modelsAt = g.now()
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": g.modelsOut})
}

func (g *Gateway) fetchModels(ctx context.Context) []modelEntry {
	var mu sync.Mutex
	var wg sync.WaitGroup
	all := []modelEntry{}
	for _, p := range g.providers {
		wg.Add(1)
		go func(p *Provider) {
			defer wg.Done()
			ids, err := g.providerModels(ctx, p)
			if err != nil || len(ids) == 0 {
				if err != nil {
					fmt.Printf("models: %s: %s\n", p.Slug, redact(err.Error()))
				}
				ids = p.Models
			}
			mu.Lock()
			for _, id := range ids {
				all = append(all, modelEntry{ID: p.Slug + "/" + id, Object: "model", OwnedBy: p.Slug})
			}
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all
}

func (g *Gateway) providerModels(ctx context.Context, p *Provider) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if p.Slug == "anthropic" {
		req.Header.Set("X-Api-Key", p.Key)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+p.Key)
	}
	req.Header.Set("User-Agent", "agentgateway/"+version)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var v struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&v); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(v.Data))
	for _, d := range v.Data {
		id := d.ID
		if p.Slug == "gemini" {
			id = strings.TrimPrefix(id, "models/")
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (g *Gateway) usageSummary(w http.ResponseWriter, r *http.Request) {
	days := 7
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 && d <= 366 {
		days = d
	}
	now := g.now().UTC()
	writeJSON(w, 200, g.usage.summary(now.AddDate(0, 0, -days), now))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// Errors in the shape OpenAI clients expect, so an agent shows the message.
func writeErr(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": status}})
}
