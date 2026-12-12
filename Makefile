BINARY    := pve-appstore
HELPER    := pve-appstore-helper
MODULE    := github.com/battlewithbytes/pve-appstore
VERSION   := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT    := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
DATE      := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS   := -X $(MODULE)/internal/version.Version=$(VERSION) \
             -X $(MODULE)/internal/version.Commit=$(COMMIT) \
             -X $(MODULE)/internal/version.Date=$(DATE)

.PHONY: build build-helper test test-apps vet fmt lint fmt-check lint-go lint-python deadcode-report test-frontend check lint-baseline-update install deploy run-install run-serve clean deps tidy release frontend coverage race

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/pve-appstore/

build-helper:
	go build -ldflags "$(LDFLAGS)" -o $(HELPER) ./cmd/pve-appstore-helper/

test:
	go test -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

# --- Linting -------------------------------------------------------------
# Each linter's existing findings are recorded in scripts/lint/baselines/;
# a target fails only on findings that are not in its baseline.
# Pinned versions: bump deliberately, then refresh the baselines.
STATICCHECK_PKG := honnef.co/go/tools/cmd/staticcheck@v0.8.2
DEADCODE_PKG    := golang.org/x/tools/cmd/deadcode@v0.54.0
TOOLS           := $(CURDIR)/.tools
RUFF            ?= ruff
BASELINE        := python3 scripts/lint/baseline.py
GOFMT_FILES      = $$(git ls-files '*.go')
RUFF_CHECK       = $(RUFF) check --config sdk/python/ruff.toml --output-format concise sdk/python

$(TOOLS)/staticcheck:
	GOBIN=$(TOOLS) go install $(STATICCHECK_PKG)

$(TOOLS)/deadcode:
	GOBIN=$(TOOLS) go install $(DEADCODE_PKG)

lint: fmt-check lint-go

fmt-check:
	@out=$$(gofmt -l $(GOFMT_FILES)) || exit 1; printf '%s\n' "$$out" | $(BASELINE) check gofmt

# staticcheck exits 1 when it reports findings; anything else is a real failure.
# Packages that fail to load show up as "(compile)" findings and are never baselined.
lint-go: $(TOOLS)/staticcheck
	go vet ./...
	@out=$$($(TOOLS)/staticcheck ./...); rc=$$?; [ $$rc -le 1 ] || exit $$rc; \
	printf '%s\n' "$$out" | $(BASELINE) check staticcheck

# ruff exits 1 when it reports findings; anything else is a real failure.
lint-python:
	@out=$$($(RUFF_CHECK)); rc=$$?; [ $$rc -le 1 ] || exit $$rc; \
	printf '%s\n' "$$out" | grep -E '^[^ ]+:[0-9]+:[0-9]+:' | $(BASELINE) check ruff

# Report only: functions unreachable from any main or test, per architecture.
deadcode-report: $(TOOLS)/deadcode
	@set -e; : > deadcode-report.txt; for arch in amd64 arm64; do \
		echo "== GOARCH=$$arch" >> deadcode-report.txt; \
		GOARCH=$$arch $(TOOLS)/deadcode -test ./... >> deadcode-report.txt; \
	done; cat deadcode-report.txt

test-frontend:
	npm test --prefix web/frontend

check: lint lint-python test test-frontend

# Rewrite every baseline from the current findings. Review the diff: it should
# only ever shrink unless a linter version was bumped on purpose.
lint-baseline-update: $(TOOLS)/staticcheck
	gofmt -l $(GOFMT_FILES) | $(BASELINE) update gofmt
	$(TOOLS)/staticcheck ./... | grep -v '(compile)$$' | $(BASELINE) update staticcheck
	$(RUFF_CHECK) | grep -E '^[^ ]+:[0-9]+:[0-9]+:' | $(BASELINE) update ruff

coverage:
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

race:
	go test -race ./...

frontend:
	npm run build --prefix web/frontend

install: build build-helper
	cp $(BINARY) /opt/pve-appstore/$(BINARY)
	chmod 0755 /opt/pve-appstore/$(BINARY)
	cp $(HELPER) /opt/pve-appstore/$(HELPER)
	chmod 0755 /opt/pve-appstore/$(HELPER)

deploy: frontend build build-helper
	systemctl stop pve-appstore pve-appstore-helper 2>/dev/null || true
	cp $(BINARY) /opt/pve-appstore/$(BINARY)
	chmod 0755 /opt/pve-appstore/$(BINARY)
	cp $(HELPER) /opt/pve-appstore/$(HELPER)
	chmod 0755 /opt/pve-appstore/$(HELPER)
	@if id appstore >/dev/null 2>&1; then chown -R appstore:appstore /var/lib/pve-appstore; fi
	systemctl restart pve-appstore-helper 2>/dev/null || true
	systemctl restart pve-appstore
	@echo "Deployed $$(/opt/pve-appstore/pve-appstore version 2>&1 | head -1)"

run-install: build
	./$(BINARY) install

test-apps: build
	./$(BINARY) test-apps --catalog-dir testdata/catalog --verbose

run-serve: build
	./$(BINARY) serve --config dev-config.yml --catalog-dir testdata/catalog

clean:
	rm -f $(BINARY) $(HELPER)
	rm -f coverage.out coverage.html deadcode-report.txt
	rm -rf web/frontend/dist

deps:
	go mod download
	npm install --prefix web/frontend

tidy:
	go mod tidy

release: frontend
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS) -s -w" -o $(BINARY)-linux-amd64 ./cmd/pve-appstore/
	GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS) -s -w" -o $(BINARY)-linux-arm64 ./cmd/pve-appstore/
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS) -s -w" -o $(HELPER)-linux-amd64 ./cmd/pve-appstore-helper/
	GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS) -s -w" -o $(HELPER)-linux-arm64 ./cmd/pve-appstore-helper/
