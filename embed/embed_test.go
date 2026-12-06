package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func cosine(a, b []float32) float64 {
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot // both are unit length
}

func embedOne(t *testing.T, e Embedder, text string) []float32 {
	t.Helper()
	vecs, err := e.Embed(context.Background(), []string{text})
	if err != nil || len(vecs) != 1 {
		t.Fatalf("Embed(%q) = %d vectors, err %v", text, len(vecs), err)
	}
	return vecs[0]
}

func TestHashProperties(t *testing.T) {
	h := NewHash(0)
	if h.Dims() != DefaultHashDims || h.ID() != "hash-v1:256" {
		t.Fatalf("defaults: dims %d, id %q", h.Dims(), h.ID())
	}

	a := embedOne(t, h, "The deploy script failed on the staging cluster")
	if len(a) != DefaultHashDims {
		t.Fatalf("vector has %d dimensions", len(a))
	}
	var norm float64
	for _, x := range a {
		norm += float64(x) * float64(x)
	}
	if math.Abs(norm-1) > 1e-5 {
		t.Fatalf("vector length² = %v, want 1", norm)
	}

	// Deterministic, including across instances.
	b := embedOne(t, NewHash(256), "The deploy script failed on the staging cluster")
	for i := range a {
		if a[i] != b[i] {
			t.Fatal("the same text produced different vectors")
		}
	}

	// Text with no usable features yields a zero vector, not NaN.
	for _, x := range embedOne(t, h, "the of and !!!") {
		if x != 0 {
			t.Fatal("stopword-only text should embed to the zero vector")
		}
	}
}

// The hash embedder's contract: lexical overlap means similarity, including
// across inflections of the same word.
func TestHashSimilarityOrdering(t *testing.T) {
	h := NewHash(0)
	query := embedOne(t, h, "deploying the staging cluster")
	related := embedOne(t, h, "The deploy script failed on the staging cluster")
	unrelated := embedOne(t, h, "Grandma's recipe uses two cups of flour")

	sr, su := cosine(query, related), cosine(query, unrelated)
	if sr < 0.3 {
		t.Errorf("related similarity = %.3f, want a clear match", sr)
	}
	if math.Abs(su) > 0.2 {
		t.Errorf("unrelated similarity = %.3f, want near zero", su)
	}
	if sr <= su {
		t.Errorf("related (%.3f) should outrank unrelated (%.3f)", sr, su)
	}

	// Inflections share character trigrams even though the words differ.
	infl := cosine(embedOne(t, h, "deployment"), embedOne(t, h, "deployed"))
	other := cosine(embedOne(t, h, "deployment"), embedOne(t, h, "breakfast"))
	if infl < 0.1 || infl < other+0.1 {
		t.Errorf("inflection similarity %.3f should clearly exceed unrelated word %.3f", infl, other)
	}
}

func TestNewSelectsProvider(t *testing.T) {
	e, err := New(Config{})
	if err != nil || e.ID() != "hash-v1:256" {
		t.Fatalf("default provider: %v, %v", e, err)
	}
	e, err = New(Config{Provider: "hash", Dims: 64})
	if err != nil || e.Dims() != 64 {
		t.Fatalf("hash with dims: %v, %v", e, err)
	}
	e, err = New(Config{Provider: "openai", URL: "http://localhost:11434/v1/", Model: "nomic-embed-text"})
	if err != nil || e.ID() != "openai:nomic-embed-text" {
		t.Fatalf("openai provider: %v, %v", e, err)
	}
	e, err = New(Config{Provider: "none"})
	if err != nil || e != nil {
		t.Fatalf("none provider: %v, %v", e, err)
	}
	if _, err = New(Config{Provider: "telepathy"}); err == nil {
		t.Fatal("unknown provider was accepted")
	}
	if _, err = New(Config{Provider: "openai", URL: "localhost:11434"}); err == nil {
		t.Fatal("URL without a scheme was accepted")
	}
}

// roundTripper lets tests answer HTTP requests in-process, with no sockets.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestOpenAIEmbed(t *testing.T) {
	var got struct {
		path, auth string
		body       openAIRequest
	}
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		got.path, got.auth = r.URL.String(), r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&got.body); err != nil {
			t.Errorf("request body: %v", err)
		}
		// Answer out of order: the client must sort by index.
		return response(200, `{"data":[
			{"index":1,"embedding":[0,1,0]},
			{"index":0,"embedding":[1,0,0]}]}`), nil
	})}

	o, err := NewOpenAI(OpenAIConfig{BaseURL: "http://embed.test/v1/", Model: "m1", APIKey: "sk-test", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if o.Dims() != 0 {
		t.Fatalf("Dims before first call = %d, want 0", o.Dims())
	}
	vecs, err := o.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Fatalf("vectors out of order: %v", vecs)
	}
	if got.path != "http://embed.test/v1/embeddings" {
		t.Errorf("request URL = %q", got.path)
	}
	if got.auth != "Bearer sk-test" {
		t.Errorf("Authorization = %q", got.auth)
	}
	if got.body.Model != "m1" || len(got.body.Input) != 2 || got.body.Dimensions != 0 {
		t.Errorf("request body = %+v", got.body)
	}
	if o.Dims() != 3 {
		t.Errorf("Dims after first call = %d, want 3", o.Dims())
	}

	if vecs, err := o.Embed(context.Background(), nil); vecs != nil || err != nil {
		t.Errorf("Embed(nil) = %v, %v", vecs, err)
	}
}

func TestOpenAIRetriesTransientErrors(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return response(429, `{"error":{"message":"slow down"}}`), nil
		}
		return response(200, `{"data":[{"index":0,"embedding":[1,2]}]}`), nil
	})}
	o, _ := NewOpenAI(OpenAIConfig{BaseURL: "http://embed.test", HTTPClient: client})
	if _, err := o.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed after one 429: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("made %d calls, want 2", calls.Load())
	}
}

func TestOpenAIErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		dims      int
		wantCalls int32
		wantErr   string
	}{
		{"client error is not retried", 401, `{"error":{"message":"bad key"}}`, 0, 1, "bad key"},
		{"server error is retried then reported", 503, `overloaded`, 0, 2, "overloaded"},
		{"wrong vector count", 200, `{"data":[]}`, 0, 1, "0 vectors for 1 inputs"},
		{"empty vector", 200, `{"data":[{"index":0,"embedding":[]}]}`, 0, 1, "empty vector"},
		{"bad index", 200, `{"data":[{"index":5,"embedding":[1]}]}`, 0, 1, "invalid or repeated index"},
		{"unreadable body", 200, `<html>`, 0, 1, "unreadable response"},
		{"dimension mismatch", 200, `{"data":[{"index":0,"embedding":[1,2,3]}]}`, 8, 1, "8 were requested"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return response(tc.status, tc.body), nil
			})}
			o, _ := NewOpenAI(OpenAIConfig{BaseURL: "http://embed.test", Dims: tc.dims, HTTPClient: client, MaxAttempts: 2})
			_, err := o.Embed(context.Background(), []string{"x"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			if calls.Load() != tc.wantCalls {
				t.Fatalf("made %d calls, want %d", calls.Load(), tc.wantCalls)
			}
		})
	}
}

func TestOpenAIHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		cancel() // the caller gives up while the first attempt is failing
		return response(500, `boom`), nil
	})}
	o, _ := NewOpenAI(OpenAIConfig{BaseURL: "http://embed.test", HTTPClient: client})
	if _, err := o.Embed(ctx, []string{"x"}); err != context.Canceled {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// Embedding errors reach API and MCP callers, so they name the embedder
// without its credentials: no password or query string from the URL, and
// not the API key even when the upstream answer quotes it.
func TestOpenAIErrorsHideCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		rt   roundTripper
	}{
		{"upstream answer", func(*http.Request) (*http.Response, error) {
			return response(401, `{"error":{"message":"Incorrect API key provided: sk-embedder-secret"}}`), nil
		}},
		{"unreachable", func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("dial tcp: connection refused")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := NewOpenAI(OpenAIConfig{
				BaseURL:     "http://user:urlpassword@embed.test/v1?api-key=querysecret",
				APIKey:      "sk-embedder-secret",
				HTTPClient:  &http.Client{Transport: tc.rt},
				MaxAttempts: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = o.Embed(context.Background(), []string{"x"})
			if err == nil {
				t.Fatal("no error")
			}
			msg := err.Error()
			for _, secret := range []string{"urlpassword", "querysecret", "sk-embedder-secret"} {
				if strings.Contains(msg, secret) {
					t.Errorf("error shows %q: %s", secret, msg)
				}
			}
			if !strings.Contains(msg, "embed.test") {
				t.Errorf("error does not name the embedder: %s", msg)
			}
		})
	}
}

// Some providers need a query parameter on every request (for example
// ?api-version=...). The base URL's query stays a query: "/embeddings" goes
// on the path, not after the query string.
func TestOpenAIKeepsTheBaseURLsQuery(t *testing.T) {
	for base, want := range map[string]string{
		"http://embed.test/v1?api-version=2024-02-01":  "http://embed.test/v1/embeddings?api-version=2024-02-01",
		"http://embed.test/v1/?api-version=2024-02-01": "http://embed.test/v1/embeddings?api-version=2024-02-01",
		"http://embed.test/v1/":                        "http://embed.test/v1/embeddings",
		"http://embed.test":                            "http://embed.test/embeddings",
	} {
		var got string
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			got = r.URL.String()
			return response(200, `{"data":[{"index":0,"embedding":[1,0]}]}`), nil
		})}
		o, err := NewOpenAI(OpenAIConfig{BaseURL: base, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Embed(context.Background(), []string{"x"}); err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		if got != want {
			t.Errorf("base %s: requested %s, want %s", base, got, want)
		}
	}
}
