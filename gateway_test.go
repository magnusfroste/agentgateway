package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadProviders(t *testing.T) {
	env := map[string]string{
		"LITEIT_API_KEY":      "k1",
		"LITEIT_BASE_URL":     "https://api.liteit.se/v1/",
		"LITEIT_MODELS":       "auto, qwen38-27b",
		"OPENROUTER_API_KEY":  "k2",
		"OPENAI_API_KEY":      "k1",
		"OPENAI_BASE_URL":     "https://api.liteit.se/v1", // a custom provider in the fallback slot
		"HOTEL_API_KEY":       "self",
		"HOTEL_BASE_URL":      "http://gw:8080/v1",
		"UNKNOWN_API_KEY":     "k3", // no address: skipped
		"ELEVEN_LABS_API_KEY": "k4",
		"EMPTY_API_KEY":       "",
	}
	ps := loadProviders(env, "hotel", nil)
	if got := strings.Join(sortedSlugs(ps), ","); got != "liteit,openrouter" {
		t.Fatalf("providers = %s", got)
	}
	if ps["liteit"].BaseURL != "https://api.liteit.se/v1" || len(ps["liteit"].Models) != 2 || ps["liteit"].Models[1] != "qwen38-27b" {
		t.Fatalf("liteit = %+v", ps["liteit"])
	}
	if ps["openrouter"].BaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("openrouter = %+v", ps["openrouter"])
	}
	if got := strings.Join(sortedSlugs(loadProviders(env, "hotel", []string{" LiteIt "})), ","); got != "liteit" {
		t.Fatalf("allowlist = %s", got)
	}
	env["OPENAI_BASE_URL"] = ""
	if _, ok := loadProviders(env, "hotel", nil)["openai"]; !ok {
		t.Fatal("a real OpenAI key without an address should be OpenAI")
	}
}

func TestGuestName(t *testing.T) {
	cases := map[string]string{
		"agenthotel-hermes-magnus-1793224092038.agenthotel_agenthotel.":       "magnus",
		"agenthotel-hermes-hermes-agent-1793280536534.agenthotel_agenthotel.": "hermes-agent",
		"agenthotel-git-app-agent-take-1793302556366.agenthotel_agenthotel":   "agent-take",
		"agenthotel-docker-app-zeroclaw-1795531165222.x":                      "zeroclaw",
		"agenthotel-backend.agenthotel_agenthotel.":                           "agenthotel-backend",
	}
	for in, want := range cases {
		if got := guestName(in); got != want {
			t.Errorf("guestName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCallerCache(t *testing.T) {
	c := newCallerCache()
	calls := 0
	c.lookup = func(ctx context.Context, ip string) ([]string, error) {
		calls++
		if ip == "172.18.0.9" {
			return []string{"agenthotel-hermes-magnus-1793224092038.net."}, nil
		}
		return nil, errors.New("no name")
	}
	if n := c.name("172.18.0.9:5555"); n != "magnus" {
		t.Fatal(n)
	}
	c.name("172.18.0.9:6666")
	if calls != 1 {
		t.Fatalf("lookups = %d, want cached", calls)
	}
	if n := c.name("10.0.0.1:1"); n != "10.0.0.1" {
		t.Fatal(n)
	}
}

func TestRedact(t *testing.T) {
	s := redact(`{"error":"Invalid key=sk-abcdef123456 for Bearer xyz7890abc"}`)
	if strings.Contains(s, "abcdef") || strings.Contains(s, "xyz7890") {
		t.Fatal(s)
	}
}

type fixture struct {
	g        *Gateway
	srv      *httptest.Server
	upstream *httptest.Server
	got      chan *http.Request
	gotBody  chan map[string]any
	dir      string
}

func newFixture(t *testing.T, handler http.HandlerFunc) *fixture {
	t.Helper()
	f := &fixture{got: make(chan *http.Request, 4), gotBody: make(chan map[string]any, 4), dir: t.TempDir()}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			f.got <- r
			f.gotBody <- b
		}
		handler(w, r)
	}))
	t.Cleanup(f.upstream.Close)
	cc := newCallerCache()
	cc.lookup = func(ctx context.Context, ip string) ([]string, error) {
		return []string{"agenthotel-hermes-magnus-1793224092038.net."}, nil
	}
	f.g = &Gateway{
		providers: map[string]*Provider{
			"up":   {Slug: "up", BaseURL: f.upstream.URL + "/v1", Key: "upstream-key", Models: []string{"fallback-model"}},
			"down": {Slug: "down", BaseURL: "http://127.0.0.1:1/v1", Key: "k", Models: []string{"m1"}},
		},
		token: "gateway-token-123456", maxBody: 1 << 20, client: newClient(5 * time.Second),
		usage: &usageLog{dir: f.dir}, callers: cc, now: time.Now,
	}
	f.srv = httptest.NewServer(f.g)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) post(t *testing.T, path, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gateway-token-123456")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (f *fixture) records(t *testing.T) []Record {
	t.Helper()
	b, _ := os.ReadFile(f.g.usage.file(time.Now()))
	var out []Record
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		var r Record
		json.Unmarshal([]byte(l), &r)
		out = append(out, r)
	}
	return out
}

func TestProxyPlain(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hej <b>"}}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`)
	})
	resp := f.post(t, "/v1/chat/completions", `{"model":"up/org/model-x","messages":[{"role":"user","content":"a<b>&c"}]}`, map[string]string{"User-Agent": "Hermes/1"})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "hej <b>") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	r := <-f.got
	b := <-f.gotBody
	if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer upstream-key" || r.Header.Get(loopHeader) != "1" || r.Header.Get("User-Agent") != "Hermes/1" {
		t.Fatalf("upstream got %s %v", r.URL.Path, r.Header)
	}
	if b["model"] != "org/model-x" {
		t.Fatalf("model = %v", b["model"])
	}
	if c := b["messages"].([]any)[0].(map[string]any)["content"]; c != "a<b>&c" {
		t.Fatalf("content = %v", c)
	}
	recs := f.records(t)
	if len(recs) != 1 || recs[0].Caller != "magnus" || recs[0].PromptTokens != 11 || recs[0].CompletionTokens != 3 || recs[0].Provider != "up" || recs[0].Status != 200 {
		t.Fatalf("records = %+v", recs)
	}
}

func TestProxyStream(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		fl.Flush()
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,")
		fl.Flush()
		io.WriteString(w, "\"completion_tokens\":7}}\n\ndata: [DONE]\n\n")
	})
	f.g.streamUsage = true
	resp := f.post(t, "/v1/chat/completions", `{"model":"up/m","stream":true,"messages":[]}`, nil)
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "[DONE]") || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%s", body)
	}
	<-f.got
	b := <-f.gotBody
	if so, _ := b["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("stream_options = %v", b["stream_options"])
	}
	recs := f.records(t)
	if len(recs) != 1 || !recs[0].Stream || recs[0].PromptTokens != 5 || recs[0].CompletionTokens != 7 {
		t.Fatalf("records = %+v", recs)
	}
}

func TestProxyErrors(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"No deployments available, key=sk-secret123456"}}`)
	})
	// Upstream error passes through, logged without the key.
	resp := f.post(t, "/v1/chat/completions", `{"model":"up/m"}`, nil)
	if resp.StatusCode != 429 {
		t.Fatal(resp.StatusCode)
	}
	<-f.got
	<-f.gotBody
	// Unknown provider, loop, no model, provider down.
	for _, c := range []struct {
		body   string
		hdr    map[string]string
		status int
	}{
		{`{"model":"nope/m"}`, nil, 404},
		{`{"model":"up/m"}`, map[string]string{loopHeader: "1"}, 508},
		{`{"messages":[]}`, nil, 400},
		{`not json`, nil, 400},
		{`{"model":"down/m1"}`, nil, 502},
	} {
		resp := f.post(t, "/v1/chat/completions", c.body, c.hdr)
		var e struct {
			Error struct{ Message string } `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&e)
		if resp.StatusCode != c.status || e.Error.Message == "" {
			t.Errorf("%s: %d %q", c.body, resp.StatusCode, e.Error.Message)
		}
	}
	recs := f.records(t)
	if len(recs) != 6 || recs[0].Status != 429 || strings.Contains(recs[0].Error, "secret123") || !strings.Contains(recs[0].Error, "No deployments") {
		t.Fatalf("records = %+v", recs)
	}
	s := f.g.usage.summary(time.Now().Add(-time.Hour), time.Now())
	if s.Total.Requests != 6 || s.Total.Errors != 6 || s.ByCaller["magnus"].Requests != 6 {
		t.Fatalf("summary = %+v", s.Total)
	}
}

func TestAuthAndModels(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.Header.Get("Authorization") == "Bearer upstream-key" {
			io.WriteString(w, `{"data":[{"id":"b"},{"id":"a"}]}`)
			return
		}
		w.WriteHeader(500)
	})
	resp, _ := http.Get(f.srv.URL + "/v1/models")
	if resp.StatusCode != 401 {
		t.Fatal("models without a key", resp.StatusCode)
	}
	resp, _ = http.Get(f.srv.URL + "/health")
	if resp.StatusCode != 200 {
		t.Fatal("health", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/v1/models", nil)
	req.Header.Set("X-Api-Key", "gateway-token-123456")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Data []modelEntry `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&v)
	var ids []string
	for _, m := range v.Data {
		ids = append(ids, m.ID)
	}
	if got := strings.Join(ids, ","); got != "down/m1,up/a,up/b" {
		t.Fatalf("models = %s", got)
	}
	bad := f.post(t, "/v1/chat/completions", `{"model":"up/m"}`, map[string]string{"Authorization": "Bearer wrong"})
	if bad.StatusCode != 401 {
		t.Fatal("wrong key", bad.StatusCode)
	}
}
