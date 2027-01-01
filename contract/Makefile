# SDK compatibility tests. modeltap itself needs none of these tools. See README.md.
GO ?= go
export GOTOOLCHAIN := local
# SDKS names the suites to run, for example SDKS="python go". Empty: all suites.
SDKS ?=
# Each image can be another one with the same tools: PHP 8.1 or later with composer, a JDK 17 or later
# with Maven, Ruby 3.2 or later with bundler, and the .NET 10 SDK.
DEFAULT_PHP_IMAGE := modeltap-contract-php
PHP_IMAGE ?= $(DEFAULT_PHP_IMAGE)
JAVA_IMAGE ?= maven:3-eclipse-temurin-21-alpine
RUBY_IMAGE ?= ruby:3.4-alpine
DOTNET_IMAGE ?= mcr.microsoft.com/dotnet/sdk:10.0-alpine

.PHONY: test deps deps-python deps-ts deps-php deps-go deps-java deps-ruby deps-csharp php-image

# Runs the official Anthropic SDKs against modeltap with the fake CLIs (FR-001.3, NFR-006.1).
test:
	cd .. && MODELTAP_CONTRACT=1 MODELTAP_SDKS="$(SDKS)" MODELTAP_PHP_IMAGE=$(PHP_IMAGE) MODELTAP_JAVA_IMAGE=$(JAVA_IMAGE) \
		MODELTAP_RUBY_IMAGE=$(RUBY_IMAGE) MODELTAP_DOTNET_IMAGE=$(DOTNET_IMAGE) \
		$(GO) test -count=1 -v -run TestNFR006_1 ./internal/contract

# Installs the pinned Anthropic SDKs. Needs network access. deps-<sdk> installs one of them.
deps: deps-python deps-ts deps-php deps-go deps-java deps-ruby deps-csharp

deps-python:
	uv venv --allow-existing python/.venv
	uv pip install --python python/.venv/bin/python anthropic==2.17.0

deps-ts:
	cd ts && npm install --no-audit --no-fund

deps-php: php-image
	docker run --rm -v $(CURDIR)/php:/app -w /app $(PHP_IMAGE) composer install --no-interaction --no-progress

deps-go:
	cd go && $(GO) mod download

deps-java:
	docker run --rm -v $(CURDIR)/java:/app -w /app $(JAVA_IMAGE) \
		mvn -q -B dependency:copy-dependencies -DincludeScope=runtime -DoutputDirectory=lib

deps-ruby:
	docker run --rm -v $(CURDIR)/ruby:/app -w /app -e BUNDLE_PATH=vendor/bundle -e BUNDLE_FROZEN=1 $(RUBY_IMAGE) bundle install

deps-csharp:
	docker run --rm -v $(CURDIR)/csharp:/app -w /app -e DOTNET_CLI_TELEMETRY_OPTOUT=1 -e DOTNET_NOLOGO=1 $(DOTNET_IMAGE) \
		dotnet restore --locked-mode

# Builds the PHP image, also after a Docker cleanup removed it. Needs network access.
php-image:
	docker build -t $(DEFAULT_PHP_IMAGE) - < php/Dockerfile
