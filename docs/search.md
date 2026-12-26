# Search by meaning

Out of the box Holdfast embeds text with a built-in hashing embedder, so that
search works with no model, no API key and no network. It matches on shared
words and word fragments, not on meaning. For semantic recall, point Holdfast
at any OpenAI-compatible embeddings API (OpenAI, Ollama, vLLM, LM Studio). For
Ollama with Docker Compose, put this in a `.env` file next to
`docker-compose.yml`:

```dotenv
HOLDFAST_EMBEDDER=openai
HOLDFAST_EMBEDDER_URL=http://host.docker.internal:11434/v1
HOLDFAST_EMBEDDER_MODEL=nomic-embed-text
```

Without Docker, set the same variables in the environment of `make run` or
`holdfast serve`, with `HOLDFAST_EMBEDDER_URL=http://localhost:11434/v1`. With
no URL and no model, `openai` means OpenAI itself (`text-embedding-3-small`,
key in `HOLDFAST_EMBEDDER_API_KEY`). [`.env.example`](../.env.example) has the
details.
