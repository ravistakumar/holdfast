package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Defaults for the OpenAI-compatible embedder.
const (
	DefaultOpenAIURL   = "https://api.openai.com/v1"
	DefaultOpenAIModel = "text-embedding-3-small"
)

// OpenAIConfig configures an OpenAI-compatible embeddings client.
type OpenAIConfig struct {
	// BaseURL is the API root, for example "https://api.openai.com/v1" or
	// "http://localhost:11434/v1" for Ollama. Empty means DefaultOpenAIURL.
	BaseURL string
	// Model is the embedding model. Empty means DefaultOpenAIModel.
	Model string
	// APIKey is sent as a bearer token when set.
	APIKey string
	// Dims, when non-zero, is sent as the "dimensions" request parameter,
	// which some models use to return shorter vectors.
	Dims int
	// HTTPClient overrides the HTTP client. Nil means a client with a
	// 30-second timeout.
	HTTPClient *http.Client
	// MaxAttempts bounds retries on rate limits, server errors and network
	// errors. Zero means 3.
	MaxAttempts int
}

// OpenAI embeds text by calling an OpenAI-compatible /embeddings endpoint.
type OpenAI struct {
	url      string
	shown    string // url as error messages show it: no credentials
	model    string
	apiKey   string
	dims     int
	client   *http.Client
	attempts int
	learned  atomic.Int64 // dimensionality seen in the first response
}

// NewOpenAI returns a client for an OpenAI-compatible embeddings API.
func NewOpenAI(cfg OpenAIConfig) (*OpenAI, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultOpenAIURL
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, fmt.Errorf("embedder URL %q must start with http:// or https://", cfg.BaseURL)
	}
	endpoint, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("embedder URL is not valid: %v", errors.Unwrap(err)) // the full error repeats the URL, credentials included
	}
	// The endpoint is the base path plus /embeddings. A query string some
	// providers require (such as ?api-version=) stays on the request.
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/embeddings"
	endpoint.RawPath = ""
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultOpenAIModel
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	attempts := cfg.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	return &OpenAI{
		url:      endpoint.String(),
		shown:    showURL(endpoint.String()),
		model:    model,
		apiKey:   cfg.APIKey,
		dims:     cfg.Dims,
		client:   client,
		attempts: attempts,
	}, nil
}

// ID names the vector space by model, plus the dimensionality when it was
// explicitly requested. The endpoint is deliberately not part of the ID: the
// same model served from two places produces the same vectors.
func (o *OpenAI) ID() string {
	if o.dims > 0 {
		return fmt.Sprintf("openai:%s:%d", o.model, o.dims)
	}
	return "openai:" + o.model
}

// Dims returns the configured dimensionality, or the one observed in the
// first response, or 0 before any call.
func (o *OpenAI) Dims() int {
	if o.dims > 0 {
		return o.dims
	}
	return int(o.learned.Load())
}

type openAIRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	Dimensions     int      `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format"`
}

type openAIResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// Embed sends all texts in one request and returns their vectors in order.
func (o *OpenAI) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(openAIRequest{Model: o.model, Input: texts, Dimensions: o.dims, EncodingFormat: "float"})
	if err != nil {
		return nil, err
	}

	var lastErr error
	for attempt := 0; attempt < o.attempts; attempt++ {
		if attempt > 0 {
			// Exponential backoff: 250ms, 500ms, 1s, ...
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond << (attempt - 1)):
			}
		}
		vecs, retry, err := o.call(ctx, body, len(texts))
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return nil, lastErr
}

// showURL returns u without the parts that may hold credentials (user
// information and query string), for error messages, which reach callers.
func showURL(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return "the configured embedding URL"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	return parsed.String()
}

// scrub removes the API key from text an embedding API sent back; some quote
// a rejected key in their error message.
func (o *OpenAI) scrub(text string) string {
	if o.apiKey == "" {
		return text
	}
	return strings.ReplaceAll(text, o.apiKey, "[the configured key]")
}

// call makes one HTTP request. retry reports whether the failure is worth
// another attempt.
func (o *OpenAI) call(ctx context.Context, body []byte, want int) (vecs [][]float32, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // its message repeats the URL, query string included
		}
		return nil, true, fmt.Errorf("embedding request to %s failed: %w", o.shown, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, retry, fmt.Errorf("embedding API %s returned %s: %s",
			o.shown, resp.Status, o.scrub(strings.TrimSpace(string(snippet))))
	}

	var parsed openAIResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(&parsed); err != nil {
		return nil, false, fmt.Errorf("embedding API %s returned an unreadable response: %w", o.shown, err)
	}
	if len(parsed.Data) != want {
		return nil, false, fmt.Errorf("embedding API returned %d vectors for %d inputs", len(parsed.Data), want)
	}

	vecs = make([][]float32, want)
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= want || vecs[d.Index] != nil {
			return nil, false, errors.New("embedding API returned an invalid or repeated index")
		}
		if len(d.Embedding) == 0 {
			return nil, false, errors.New("embedding API returned an empty vector")
		}
		vecs[d.Index] = d.Embedding
	}
	dims := len(vecs[0])
	for _, v := range vecs {
		if len(v) != dims {
			return nil, false, errors.New("embedding API returned vectors of different sizes")
		}
	}
	if o.dims > 0 && dims != o.dims {
		return nil, false, fmt.Errorf("embedding API returned %d dimensions but %d were requested; this model may not support the dimensions parameter", dims, o.dims)
	}
	o.learned.Store(int64(dims))
	return vecs, false, nil
}
