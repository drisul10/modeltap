GO ?= go
export GOTOOLCHAIN := local

.PHONY: test test-sdk build vet release

test:
	$(GO) test -race ./...

build:
	CGO_ENABLED=0 $(GO) build -o bin/modeltap ./cmd/modeltap

vet:
	$(GO) vet ./...

# Optional: checks that the official Anthropic SDKs work with modeltap. See contract/README.md.
test-sdk:
	$(MAKE) -C contract test

# Builds the files of a release in dist/. It publishes nothing.
release:
	python3 scripts/release.py
