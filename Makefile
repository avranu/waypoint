
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

GOLANGCI_VERSION ?= v2.14.0
GOSEC_VERSION ?= v2.29.0
GOSEC_XTOOLS_VERSION ?= v0.52.0
GOVULNCHECK_VERSION ?= v1.9.0
ACTIONLINT_VERSION ?= v1.7.12
KUBECONFORM_VERSION ?= v0.8.0

.PHONY: e2e e2e-webkit all build web server cli cross-check test test-all lint golint wplint wplint-code wplint-repo coremap coremap-upward sast vuln check check-all prepush prepush-go prepush-ops prepush-web tools ci-image ops-lint dev docker deploy deploy-remote rollback-remote deploy-status restart-remote need-deploy-host release-dry-run clean help

all: build

help: ## list targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-9s %s\n", $$1, $$2}'

build: web server cli ## web app + server binary into bin/waypoint, CLI into bin/cli

web: ## build the React app into web/dist
	cd web && npm ci --no-audit --no-fund && npm run build

server: ## build bin/waypoint (embeds whatever is in web/dist)
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/waypoint ./cmd/waypoint

cli: ## cross-compile wp (linux/darwin/windows amd64+arm64; WP_TARGETS="os/arch ..." narrows) + SHA256SUMS into bin/cli
	cmd/wp/build-all.sh bin/cli $(VERSION)

GOPKGS := ./cmd/... ./internal/... ./web
# What golint formats and wplint analyzes; .waypoint/test narrows both to the changed packages.
GOFMTPATHS := cmd internal
WPLINTPKGS := ./cmd/... ./internal/...

GOTOOLS = PATH="$$(go env GOPATH)/bin:$$PATH"
WEBDEPS = { [ -x node_modules/.bin/tsc ] || npm ci --no-audit --no-fund; }

# Under a tests slot (SLOT or WAYPOINT_SLOTS_HELD), bound golangci-lint to
# --concurrency=2 (saturates the default 150% slot quota, ceil(1.5)=2, without
# spawning NumCPU workers) and Go's soft GOMEMLIMIT=4GiB target (not a hard RSS
# cap). Measured 2026-12-17 on a 1-line ./internal/core edit (489k lines,
# golangci-lint v2.16.0, --concurrency=2, CPUQuota=150%, GODEBUG=gctrace=1):
# live heap peaks at 2.38-2.63 GB on ./internal/core (2.93 GB on ./cmd/wp
# ./internal/core), so 2GiB fell below live heap and GC-thrashed (43% GC CPU,
# >10m timeout; 23-33m live on a busy runner host) and 3500MiB (which CI uses in its
# tighter-RAM, unthrottled container) still spent 25% GC CPU under local 150%
# slot contention (>10m timeout); 4GiB completed cleanly in 9m26s (16% GC CPU,
# 3.99 GiB Max RSS, 4 major faults) vs unbounded 9m37s (13% GC CPU, 5.54 GiB
# Max RSS; WP-2542, following WP-2423). Unslotted callers (e.g. GitHub CI) run
# unthrottled. --allow-parallel-runners avoids lock failures across concurrent
# worktrees (WP-2117). The 2 is a fixed default for the default 150% slot
# quota; it does not follow WAYPOINT_SLOT_CPU, so set GOLANGCI_CONCURRENCY to
# match when that is changed. An exported GOMEMLIMIT wins over
# GOLANGCI_MEMLIMIT (empty disables it).
SLOT ?= $(shell echo ",$$WAYPOINT_SLOTS_HELD" | grep -q ",tests=" || { wp slot -h >/dev/null 2>&1 && echo wp slot run tests --; })
SLOTTED := $(or $(SLOT),$(WAYPOINT_SLOTS_HELD))
GOLANGCI_CONCURRENCY ?= $(if $(SLOTTED),2,)
GOLANGCI_MEMLIMIT ?= $(if $(SLOTTED),4GiB,)
# Bound gosec concurrency (default 2) so CI containers with 3-core cgroup
# quotas do not spawn runtime.NumCPU() (24-64) goroutines and burn 11x CPU /
# 2.95 GiB RSS alongside wplint and cross-check (WP-2308).
GOSEC_CONCURRENCY ?= 2
# These two narrow what golint checks, so only a make command line (as
# .waypoint/test passes them) sets them; a stale value exported in a shell or
# CI environment must not skip vet or scope the lint unnoticed.
# GOLANGCI_FLAGS=--new-from-rev=BASE reports only issues on changed lines:
# findings a change causes on lines it left alone (an unused helper after its
# last caller is removed) show up in CI's full lint, not in wp test.
GOLANGCI_FLAGS :=
GOLINT_SKIP_VET :=
GOLANGCI_RUN = $(GOTOOLS) $(if $(GOLANGCI_MEMLIMIT),GOMEMLIMIT="$${GOMEMLIMIT-$(GOLANGCI_MEMLIMIT)}") $(SLOT) golangci-lint run --allow-parallel-runners $(if $(GOLANGCI_CONCURRENCY),--concurrency=$(GOLANGCI_CONCURRENCY)) $(GOLANGCI_FLAGS)

TESTSUM ?= $(if $(SLOT),$(shell wp testsum -h >/dev/null 2>&1 && echo wp testsum -- || echo '$(SLOT)'))

# check and test run wp test, the scoped check (.waypoint/test, WP-ADR161), when this wp has it;
# check-all and test-all are the whole tree.
# WP_TEST_ALL=1 keeps the tests slot from narrowing their go test to the diff (WP-1877).
check-all test-all: export WP_TEST_ALL = 1

WPTEST = wp test -h >/dev/null 2>&1

test: ## tests of what changed against the base (wp test); test-all is the whole tree
	@if $(WPTEST); then wp test; else echo "make test: wp is missing or too old for wp test; running test-all (the whole tree)" >&2; $(MAKE) --no-print-directory test-all; fi

# internal/core is one test binary here: 10-17m on 8 CPUs, and past 30m at a
# load of 22-50 (WP-1857).
test-all: ## the whole tree: backend tests + frontend typecheck (CI runs this on the pull request; about 20 minutes or more)
	$(SLOT) go vet $(GOPKGS)
	$(TESTSUM) go test -count=1 -timeout 60m -cover $(GOPKGS)
	cd web && $(WEBDEPS) && npm run typecheck

tools: ## install pinned Go QA binaries
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	d=$$(mktemp -d) && cd $$d && go mod init gosecbuild >/dev/null 2>&1 && \
	  go get github.com/securego/gosec/v2/cmd/gosec@$(GOSEC_VERSION) golang.org/x/tools@$(GOSEC_XTOOLS_VERSION) && \
	  go build -o "$$(go env GOPATH)/bin/gosec" github.com/securego/gosec/v2/cmd/gosec && rm -rf $$d
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	go install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)
	go install github.com/yannh/kubeconform/cmd/kubeconform@$(KUBECONFORM_VERSION)

ci-image: ## build and push CI's job image if the registry lacks it, and pin ci.yml to it
	.forgejo/ci-image/build.sh

lint: cross-check golint ## vet + format check + full lint + wplint + wp cross-builds
	$(MAKE) wplint

golint: ## go vet, gofmt check and golangci-lint over GOPKGS
	$(if $(GOLINT_SKIP_VET),,$(SLOT) go vet $(GOPKGS))
	test -z "$$(gofmt -l $(GOFMTPATHS))"
	$(GOLANGCI_RUN) $(GOPKGS)

wplint: wplint-code wplint-repo ## Waypoint's own analyzers + the migration and e2e-wait checks against origin/main

wplint-repo: ## the migration and e2e-wait checks against origin/main
	$(SLOT) go run ./cmd/wplint repo -base origin/main

wplint-code: ## Waypoint's own analyzers over cmd and internal (WPLINTPKGS narrows)
	$(SLOT) go run ./cmd/wplint $(WPLINTPKGS)

coremap: ## map the references between internal/core's file groups (CORE_ARGS="-group pr" or "-edge 'pr>issues'"; see internal/coremap/doc.go)
	$(SLOT) go run ./cmd/coremap $(CORE_ARGS)

coremap-upward: ## regenerate internal/coremap/upward.txt, the baseline of upward group pairs TestNoNewUpwardReferences compares against (pass CORE_ARGS=-allow-new-upward after reordering groups.txt)
	$(SLOT) go run ./cmd/coremap -write-upward $(CORE_ARGS)

cross-check: ## build wp for windows/amd64 and darwin/arm64 (no output)
	@# Run sequentially: cmd/wp imports internal/core (4.33 GiB RSS per compile), so
	@# parallel cross-compiles risk OOM on CI containers (warm-cache delta +6.0s:
	@# 16.0s sequential vs 10.0s parallel, WP-2937). -trimpath shares compiled
	@# packages across worktrees and runner checkouts (WP-2810).
	@CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o /dev/null ./cmd/wp
	@CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o /dev/null ./cmd/wp

prepush: prepush-go prepush-ops prepush-web ## CI's lint job, as the pre-push hook runs it

prepush-go: cross-check
	$(SLOT) go vet $(GOPKGS)
	test -z "$$(gofmt -l cmd internal)"
	$(GOLANGCI_RUN) $(GOPKGS)
	$(SLOT) go run ./cmd/wplint ./cmd/... ./internal/...
	$(SLOT) go run ./cmd/wplint repo -base origin/main

prepush-ops:
	$(GOTOOLS) actionlint -config-file .forgejo/actionlint.yaml .forgejo/workflows/ci.yml .forgejo/workflows/advisories.yml
	$(GOTOOLS) actionlint .github/workflows/*.yml
	$(GOTOOLS) kubeconform -strict -summary deploy/k8s/waypoint.yaml
	@go run ./cmd/wp ci lint || true

prepush-web:
	cd web && $(WEBDEPS) && npm run typecheck && npm run format:check

sast: ## gosec SAST (accepted findings are marked `#nosec <rule> -- why`)
	$(GOTOOLS) $(SLOT) gosec $(if $(GOSEC_CONCURRENCY),-concurrency=$(GOSEC_CONCURRENCY)) -exclude=G104 -exclude-dir=testdata $(GOPKGS)

vuln: ## govulncheck: fails only for called vulnerabilities this tree adds over origin/main (deploy/advisories.sh)
	$(GOTOOLS) deploy/advisories.sh check go pr

check: ## lint, vet, tests and guards for what changed against the base (wp test); check-all is the whole tree
	@if $(WPTEST); then wp test; else echo "make check: wp is missing or too old for wp test; running check-all (the whole tree)" >&2; $(MAKE) --no-print-directory check-all; fi

check-all: ## the whole tree, backend; CI runs this on the pull request; about 20 minutes or more; web: cd web && npm run typecheck && npm run format:check && npm run audit && npm run build (lint dormant, see README)
	@failed=; passed=; for s in lint sast vuln test-all; do \
	  if $(MAKE) --no-print-directory -k $$s; then passed="$$passed $$s"; else failed="$$failed $$s"; fi; \
	done; \
	passed=$$(echo $$passed | sed 's/ /, /g'); failed=$$(echo $$failed | sed 's/ /, /g'); \
	if [ -n "$$failed" ]; then echo "make check-all: failed: $$failed; passed: $${passed:-none}" >&2; exit 1; fi; \
	echo "make check-all: passed: $$passed" >&2

e2e: build ## browser checks (Playwright) against a throwaway server, all four looks; ARGS="05 07" picks suites, E2E_LOOKS=one does one look each
	cd e2e && $(SLOT) ./run.sh $(ARGS)

e2e-webkit: build ## the rich editor suites under WebKit in Docker (e2e/webkit.sh); ARGS="83 84 85", default 85
	cd e2e && $(SLOT) ./webkit.sh $(ARGS)

dev: ## API on :8080 + Vite on :5173 with live reload
	@echo "API on :8080, app on http://localhost:5173"
	trap 'kill 0' EXIT INT TERM; \
	WAYPOINT_BASE_URL=http://localhost:5173 WAYPOINT_LOG_FORMAT=text go run ./cmd/waypoint & \
	cd web && npm run dev

# hadolint is not a Go tool, so it runs from its pinned image.
HADOLINT_IMAGE ?= hadolint/hadolint:v2.14.0

ops-lint: ## lint CI workflow, k8s manifest, shell scripts (+ Dockerfile via docker)
	actionlint -config-file .forgejo/actionlint.yaml .forgejo/workflows/ci.yml .forgejo/workflows/advisories.yml
	actionlint .github/workflows/*.yml
	kubeconform -strict -summary deploy/k8s/waypoint.yaml
	@if git ls-files '*.sh' | grep -q .; then shellcheck $$(git ls-files '*.sh'); fi
	@if command -v docker >/dev/null; then for f in deploy/Dockerfile .forgejo/ci-image/Dockerfile; do docker run --rm -i $(HADOLINT_IMAGE) < $$f || exit 1; done; else echo "skip hadolint (no docker)"; fi
	@if git ls-files '*.sh' | grep -q .; then shellcheck $$(git ls-files '*.sh'); fi

docker: ## build the image as waypoint:$(VERSION) and waypoint:latest
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t waypoint:$(VERSION) -t waypoint:latest .

deploy: ## rebuild and (re)start the compose deployment
	WAYPOINT_VERSION=$(VERSION) docker compose -p waypoint -f deploy/compose.yaml up -d --build

-include deploy/site.mk
export SITE_NAMES
DEPLOY_HOST ?=
DEPLOY_VERSION ?= $(shell git describe --tags --always 2>/dev/null)
need-deploy-host:
	@test -n "$(DEPLOY_HOST)" || { echo 'set DEPLOY_HOST, the production host'"'"'s ssh name (environment or deploy/site.mk)' >&2; exit 2; }

deploy-remote: need-deploy-host ## ship HEAD to $(DEPLOY_HOST) and deploy it there (health-checked, rolls back on failure)
	git archive --format=tar HEAD | ssh $(DEPLOY_HOST) 'set -e; rm -rf waypoint.new; mkdir waypoint.new; tar -x -C waypoint.new; \
	  bash waypoint.new/deploy/remote-deploy.sh deploy $(DEPLOY_VERSION) --staged'

rollback-remote: need-deploy-host ## swap $(DEPLOY_HOST) back to its previous deploy
	ssh $(DEPLOY_HOST) 'bash waypoint/deploy/remote-deploy.sh rollback'

deploy-status: need-deploy-host ## the version and containers running on $(DEPLOY_HOST), and what its deployer will do next
	ssh $(DEPLOY_HOST) 'bash waypoint/deploy/remote-deploy.sh status; if [ -x bin/waypoint-deployer ]; then bin/waypoint-deployer status; else echo "no deployer installed (deploy/setup-cd.sh)"; fi'

restart-remote: need-deploy-host ## restart one helper service on $(DEPLOY_HOST): make restart-remote SERVICE=meaning (or opencode)
	$(if $(filter-out 1,$(words $(SERVICE)))$(filter-out meaning opencode,$(SERVICE)),$(error say SERVICE=meaning or SERVICE=opencode))
	ssh $(DEPLOY_HOST) 'bash waypoint/deploy/remote-deploy.sh restart $(filter meaning opencode,$(SERVICE))'

release-dry-run: ## the next version and release notes CI would publish
	deploy/release.sh --dry-run

clean: ## remove build output (keeps data/; bin/ includes bin/cli)
	rm -rf bin waypoint web/.vite
	find web/dist -mindepth 1 ! -name .gitkeep -delete
