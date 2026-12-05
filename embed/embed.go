// Package embed turns text into vectors.
//
// Holdfast does not ship a neural network. An Embedder is the seam where one
// plugs in:
//
//   - Hash is the built-in default. It needs no model, no network and no API
//     key, so search works the moment the server starts. It measures lexical
//     similarity (shared words and word fragments), not meaning.
//   - OpenAI calls any OpenAI-compatible /embeddings endpoint: OpenAI itself,
//     Ollama, vLLM, LM Studio, LiteLLM and most hosted providers. Use it for
//     true semantic recall.
//
// Vectors from different embedders are not comparable. Each embedder reports
// an ID naming its vector space; the engine records that ID per namespace and
// refuses to mix spaces.
package embed

import (
	"context"
	"fmt"
	"strings"
)

// Embedder converts texts to embedding vectors. Implementations must be safe
// for concurrent use.
type Embedder interface {
	// ID names the vector space, for example "hash-v1:256" or
	// "openai:text-embedding-3-small". Two embedders with the same ID must
	// produce comparable vectors.
	ID() string
	// Dims returns the vector dimensionality, or 0 if it is not known until
	// the first call to Embed.
	Dims() int
	// Embed returns one vector per input text, in the same order.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Config selects and configures an embedder. The zero value selects Hash.
type Config struct {
	// Provider is "hash" (default), "openai" (any OpenAI-compatible endpoint)
	// or "none" (disable embeddings; search is keyword-only).
	Provider string
	// URL is the base URL of the embeddings API, without the /embeddings
	// suffix. Used by the openai provider.
	URL string
	// Model is the embedding model name. Used by the openai provider.
	Model string
	// APIKey is sent as a bearer token. Optional for local endpoints.
	APIKey string
	// Dims is the vector size. For hash it sets the size (default 256). For
	// openai it is sent as the "dimensions" parameter when non-zero.
	Dims int
}

// New builds the embedder described by cfg. It returns a nil Embedder and a
// nil error for the "none" provider.
func New(cfg Config) (Embedder, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "hash":
		return NewHash(cfg.Dims), nil
	case "openai":
		return NewOpenAI(OpenAIConfig{BaseURL: cfg.URL, Model: cfg.Model, APIKey: cfg.APIKey, Dims: cfg.Dims})
	case "none", "off", "disabled":
		return nil, nil
	}
	return nil, fmt.Errorf("unknown embedder %q (want hash, openai or none)", cfg.Provider)
}
