# Holdfast needs only the Go toolchain. `make help` lists the targets.

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
MODULE_NOW := github.com/ravistakumar/holdfast

.DEFAULT_GOAL := help
.PHONY: help build run test lint fmt docs sdk check e2e docker clean rename-module demo usage bench release-check dist

help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-z0-9-]+:.*## / {printf "  %-15s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the binary into ./bin/holdfast
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/holdfast ./cmd/holdfast

run: build ## Build and run the server on localhost:4653, data in ./holdfast-data
	./bin/holdfast serve

bench: ## Run the benchmarks behind docs/benchmarks.md (slow; run it on an idle machine)
	@git rev-parse --short HEAD; go version; uptime
	go test -run '^$$' -bench 'AddMemory|SearchMemories|StatePutAndGet|AppendEvent|Entities' -benchtime 2000x -count 3 ./engine/
	go test -run '^$$' -bench 'OpenNamespace|Snapshot' -benchtime 10x -count 3 -timeout 60m ./engine/
	go test -run '^$$' -bench 'BenchmarkIVF' -benchtime 200x -v ./internal/vector/
	go test -count=1 -run 'TestIVFRecall' -v ./internal/vector/
	@uptime

release-check: ## Check that the SDKs, server.json, the Dockerfile label and CHANGELOG agree on the version
	python3 scripts/release_check.py

dist: ## Build the release archives and SHA256SUMS into ./dist, as the release workflow does
	python3 scripts/release_build.py $(patsubst v%,%,$(VERSION))

demo: ## Kill an agent mid-task with SIGKILL and watch the next session resume it (no network)
	go run ./examples/demo

usage: build ## Regenerate docs/usage.md by running every example in it
	python3 scripts/usage_doc.py bin/holdfast > docs/usage.md.tmp && mv docs/usage.md.tmp docs/usage.md

test: ## Run every test, with the race detector
	go test -race -count=1 ./...

lint: ## Check formatting and run go vet
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then \
		echo "These files need gofmt (run: make fmt):"; echo "$$unformatted"; exit 1; fi
	go vet ./...

fmt: ## Format the code
	gofmt -w .

docs: sdk ## Regenerate docs/api.md and the SDKs' generated code from the operation registry
	go run ./cmd/holdfast ops --markdown > docs/api.md

sdk: ## Regenerate the typed layer of the Python and TypeScript clients in sdk/
	go run ./cmd/holdfast ops --sdk python > sdk/python/holdfast/_generated.py
	go run ./cmd/holdfast ops --sdk typescript > sdk/typescript/src/generated.ts

check: lint test ## Formatting, vet and every test; run this before opening a pull request

e2e: build ## Run the real binary on localhost and execute the documentation's commands as printed
	python3 -B scripts/e2e.py

docker: ## Build the image and start it with Docker Compose
	docker compose up --build

clean: ## Remove build output
	rm -rf bin dist

rename-module: ## Change the Go module path: make rename-module MODULE=github.com/you/holdfast
	@test -n "$(MODULE)" || { echo "usage: make rename-module MODULE=github.com/you/holdfast"; exit 1; }
	@grep -rl --exclude-dir=.git --exclude=Makefile "$(MODULE_NOW)" . | xargs perl -pi -e 's{\Q$(MODULE_NOW)\E}{$(MODULE)}g'
	@perl -pi -e 's{^(MODULE_NOW := ).*}{$$1$(MODULE)}' Makefile
	@gofmt -w . && go build ./... && echo "module is now $(MODULE)"
