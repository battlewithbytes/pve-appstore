BINARY    := pve-appstore
HELPER    := pve-appstore-helper
MODULE    := github.com/battlewithbytes/pve-appstore
VERSION   := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT    := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
DATE      := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS   := -X $(MODULE)/internal/version.Version=$(VERSION) \
             -X $(MODULE)/internal/version.Commit=$(COMMIT) \
             -X $(MODULE)/internal/version.Date=$(DATE)

.PHONY: build build-helper test test-apps vet fmt lint lint-selftest fmt-check lint-go lint-python deadcode-report test-frontend check lint-baseline-update install deploy run-install run-serve clean deps tidy release frontend coverage race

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
# scripts/lint/lint.py runs each linter and fails only on findings missing
# from scripts/lint/baselines/ (see the script for how findings are matched).
# A linter that fails to run is an error, never "no findings".
# Pinned versions: bump deliberately, then run lint-baseline-update.
STATICCHECK_VERSION := v0.8.2
DEADCODE_VERSION    := v0.54.0
RUFF_VERSION        := 0.17.7
# Versioned install paths, so changing a pin installs the new version.
STATICCHECK := $(CURDIR)/.tools/staticcheck-$(STATICCHECK_VERSION)/staticcheck
DEADCODE    := $(CURDIR)/.tools/deadcode-$(DEADCODE_VERSION)/deadcode
RUFF        ?= ruff
LINT         = STATICCHECK=$(STATICCHECK) RUFF="$(RUFF)" RUFF_VERSION=$(RUFF_VERSION) python3 scripts/lint/lint.py

$(STATICCHECK):
	GOBIN=$(@D) go install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)

$(DEADCODE):
	GOBIN=$(@D) go install golang.org/x/tools/cmd/deadcode@$(DEADCODE_VERSION)

lint: lint-selftest fmt-check lint-go

# Tests for the lint runner itself.
lint-selftest:
	@python3 -m unittest discover -s scripts/lint -p 'test_*.py' -q

fmt-check:
	@$(LINT) check gofmt

lint-go: $(STATICCHECK)
	go vet ./...
	@$(LINT) check staticcheck

lint-python:
	@$(LINT) check ruff

# Report only: functions unreachable from the programs alone (production) and
# from programs plus tests (-test), for each architecture we ship.
deadcode-report: $(DEADCODE)
	@set -e; : > deadcode-report.txt; \
	for arch in amd64 arm64; do for mode in production test; do \
		flag=; [ $$mode = test ] && flag=-test; \
		echo "== GOARCH=$$arch, reachable from $$mode code" >> deadcode-report.txt; \
		GOARCH=$$arch $(DEADCODE) $$flag ./... >> deadcode-report.txt; \
	done; done; cat deadcode-report.txt

test-frontend:
	npm test --prefix web/frontend

check: lint lint-python test test-frontend

# Rewrite every baseline from the current findings. Nothing is written unless
# every linter ran cleanly. Review the diff: it should only shrink unless a
# linter version was bumped on purpose.
lint-baseline-update: $(STATICCHECK)
	@$(LINT) update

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
