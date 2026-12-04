# Development tasks; make help lists them. Releases are built by GoReleaser
# from a pushed vX.Y.Z tag, and snapshot builds the same archives locally.

GO            ?= go
GOLANGCI_LINT ?= golangci-lint
GORELEASER    ?= goreleaser
SHELLCHECK    ?= shellcheck

# The systems cluede builds for; vet and lint type-check each one, because
# the syscall code differs between them.
OSES := linux darwin

.PHONY: all help build install check fmt fmt-check vet lint shellcheck test \
	tidy tidy-check snapshot clean

all: check build ## Run every check, then build

help: ## List the targets
	@awk -F ':.*## ' '/^[a-z-]+:.*## / { printf "  %-12s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

# build and install use CGO_ENABLED=0, as releases do.
build: ## Build build/bin/cluede
	CGO_ENABLED=0 $(GO) build -o build/bin/ ./cmd/cluede

install: ## Install cluede with go install
	CGO_ENABLED=0 $(GO) install ./cmd/cluede

check: fmt-check vet lint shellcheck test tidy-check ## Run every check

fmt: ## Format every Go file
	gofmt -w .

fmt-check: ## Fail if a Go file is not formatted
	@files=$$(gofmt -l .) || exit; \
	if [ -n "$$files" ]; then echo "gofmt -w needed:" >&2; echo "$$files" >&2; exit 1; fi

vet: ## Vet every package for each OS
	for os in $(OSES); do GOOS=$$os $(GO) vet ./... || exit; done

lint: ## Run golangci-lint with every linter, for each OS
	for os in $(OSES); do GOOS=$$os $(GOLANGCI_LINT) run --default=all ./... || exit; done

shellcheck: ## Lint install.sh
	$(SHELLCHECK) install.sh

test: ## Run the tests with the race detector
	$(GO) test -race ./...

tidy: ## Tidy go.mod and go.sum
	$(GO) mod tidy

tidy-check: ## Fail if go.mod or go.sum is not tidy
	$(GO) mod tidy -diff

snapshot: ## Build every release archive into dist/, publishing nothing
	$(GORELEASER) check
	$(GORELEASER) release --snapshot --clean

clean: ## Remove build/ and dist/
	rm -rf build dist
