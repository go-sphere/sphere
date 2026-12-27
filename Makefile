GO ?= go
GOLANGCI_LINT ?= golangci-lint
NILAWAY ?= nilaway

# Build against the versions in go.mod, not a surrounding go.work.
export GOWORK := off

.DEFAULT_GOAL := check

.PHONY: deps-update tidy tidy-check fmt build test lint check verify cover api-compat add-tags del-tags

# GOPRIVATE skips the module proxy, which lags behind freshly pushed tags.
deps-update: export GOPRIVATE := github.com/go-sphere/*
deps-update:
	$(GO) mod tidy
	$(GO) list -m -f '{{if not (or .Main .Indirect .Replace)}}{{.Path}}{{end}}' all | xargs -r $(GO) get -u
	$(GO) mod tidy

tidy:
	$(GO) mod tidy

# Changes nothing: fails if go.mod or go.sum is not tidy.
tidy-check:
	$(GO) mod tidy -diff

fmt:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports

build:
	$(GO) build ./...

test:
	$(GO) test ./...

# nilaway skips the tests: they exercise nil inputs on purpose, which produces
# false positives when it merges constructor summaries across call sites.
lint:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports --diff
	$(GO) vet ./...
	$(GOLANGCI_LINT) run --no-config
	$(NILAWAY) -include-pkgs="$$($(GO) list -m)" -exclude-test-files ./...

check: tidy-check lint test

verify: check
	$(GO) test -race ./...

# Contract suites live in separate packages (cache/test, storage/test), so
# plain `go test -cover` reports the drivers they exercise at 0%. -coverpkg credits every test binary's hits to the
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
