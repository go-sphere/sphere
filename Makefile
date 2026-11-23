GO ?= go
GOLANGCI_LINT ?= golangci-lint
NILAWAY ?= nilaway

export GOWORK := off

DIRECT_DEPS_TEMPLATE := {{if and (not .Main) (not .Indirect) (not .Replace)}}{{.Path}}{{end}}

# Resolve go-sphere modules straight from GitHub, bypassing the module proxy
# and its cached "@latest", which lags behind freshly pushed tags.
DIRECT_ORIGIN := GOPRIVATE=github.com/go-sphere/*

.DEFAULT_GOAL := check

.PHONY: deps-update tidy tidy-check fmt build test lint check verify cover api-compat add-tags del-tags

deps-update:
	@GOWORK=off $(DIRECT_ORIGIN) $(GO) mod tidy; \
	deps="$$(GOWORK=off $(DIRECT_ORIGIN) $(GO) list -m -f '$(DIRECT_DEPS_TEMPLATE)' all)"; \
	if [ -n "$$deps" ]; then GOWORK=off $(DIRECT_ORIGIN) $(GO) get -u $$deps; fi
	GOWORK=off $(DIRECT_ORIGIN) $(GO) mod tidy

tidy:
	GOWORK=off $(GO) mod tidy

# Non-mutating counterpart of tidy, for CI: fails if go.mod/go.sum are not
# what a consumer would resolve.
tidy-check:
	GOWORK=off $(GO) mod tidy -diff

fmt:
	$(GO) fmt ./...
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports

build:
	$(GO) build ./...

test:
	$(GO) test ./...

lint:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports --diff
	$(GO) vet ./...
	$(GOLANGCI_LINT) run --no-config
	# Tests deliberately exercise nil inputs, which produces false positives
	# when nilaway merges constructor summaries across call sites.
	$(NILAWAY) -include-pkgs="$$(GOWORK=off $(GO) list -m)" -exclude-test-files ./...

check: tidy-check
	$(MAKE) lint
	$(MAKE) test

verify: check
	$(GO) test -race ./...

# Contract suites live in separate packages (cache/test, mq/test,
# scheduler/test, storage/test), so plain `go test -cover` reports the drivers
# they exercise at 0%. -coverpkg credits every test binary's hits to the
# library packages; test-support packages are excluded so they do not dilute
# the total.
COVER_PROFILE ?= coverage.out
COVER_PKGS = $(shell $(GO) list ./... | grep -Ev '/test(/|$$)|/tasktest$$|/scripttask$$|/internal/(compatconsumer|qiniuplain|fake[^/]*)$$' | paste -sd, -)

cover:
	$(GO) test -coverpkg=$(COVER_PKGS) -coverprofile=$(COVER_PROFILE) ./...
	$(GO) tool cover -func=$(COVER_PROFILE)

api-compat:
	./scripts/check-api-compat.sh

add-tags:
	@test -n "$(TAG)" || { echo "TAG is required: make add-tags TAG=v0.0.1"; exit 1; }
	git tag -s "$(TAG)" -m "$(TAG)"
	git push origin "refs/tags/$(TAG)"
	@echo "GOPROXY=direct GONOSUMDB=github.com/go-sphere/sphere go get github.com/go-sphere/sphere@$(TAG)"

del-tags:
	@test -n "$(TAG)" || { echo "TAG is required: make del-tags TAG=v0.0.1"; exit 1; }
	-git tag -d "$(TAG)"
