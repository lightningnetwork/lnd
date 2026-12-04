PKG := github.com/lightningnetwork/lnd
MOBILE_PKG := $(PKG)/mobile
TOOLS_DIR := tools
TOOLS_MOD := $(TOOLS_DIR)/go.mod

GOCC ?= go
PREFIX ?= /usr/local

GOTOOL := GOWORK=off $(GOCC) tool -modfile=$(TOOLS_MOD)


BTCD_PKG := github.com/btcsuite/btcd
GOIMPORTS_PKG := github.com/rinchsan/gosimports/cmd/gosimports
GOLINT_PKG := github.com/golangci/golangci-lint/v2/cmd/golangci-lint

GO_BIN := ${GOPATH}/bin
BTCD_BIN := $(GO_BIN)/btcd
GOMOBILE_BIN := $(GO_BIN)/gomobile

MOBILE_BUILD_DIR :=${GOPATH}/src/$(MOBILE_PKG)/build
IOS_BUILD_DIR := $(MOBILE_BUILD_DIR)/ios
IOS_BUILD := $(IOS_BUILD_DIR)/Lndmobile.xcframework
ANDROID_BUILD_DIR := $(MOBILE_BUILD_DIR)/android
ANDROID_BUILD := $(ANDROID_BUILD_DIR)/Lndmobile.aar
# For Android, set max page size to 16KB to support devices using 16KB memory pages.
# Reference: https://developer.android.com/guide/practices/page-sizes
ANDROID_MAX_PAGE_SIZE := 16384
ANDROID_EXTLDFLAGS := -extldflags '-Wl,-z,max-page-size=$(ANDROID_MAX_PAGE_SIZE)'

COMMIT := $(shell git describe --tags --dirty)

# Determine the minor version of the active Go installation.
ACTIVE_GO_VERSION := $(shell $(GOCC) version | sed -nre 's/^[^0-9]*(([0-9]+\.)*[0-9]+).*/\1/p')
ACTIVE_GO_VERSION_MINOR := $(shell echo $(ACTIVE_GO_VERSION) | cut -d. -f2)

# GO_VERSION is the Go version used for the release build, docker files, and
# GitHub Actions. This is the reference version for the project. All other Go
# versions are checked against this version.
GO_VERSION = 1.27.3

GOBUILD := $(GOCC) build -v
GOINSTALL := $(GOCC) install -v
GOTEST := $(GOCC) test

GOFILES_NOVENDOR = $(shell find . -type f -name '*.go' -not -path "./vendor/*" -not -name "*pb.go" -not -name "*pb.gw.go" -not -name "*.pb.json.go")

RM := rm -f
CP := cp
MAKE := make
XARGS := xargs -L 1

include make/testing_flags.mk
include make/release_flags.mk
include make/fuzz_flags.mk

DEV_TAGS := $(if ${tags},$(DEV_TAGS) ${tags},$(DEV_TAGS))

# We only return the part inside the double quote here to avoid escape issues
# when calling the external release script. The second parameter can be used to
# add additional ldflags if needed (currently only used for the release).
make_ldflags = $(1) -X $(PKG)/build.Commit=$(COMMIT)

DEV_GCFLAGS := -gcflags "all=-N -l"
DEV_LDFLAGS := -ldflags "$(call make_ldflags)"
# For the release, we want to remove the symbol table and debug information (-s)
# and omit the DWARF symbol table (-w). Also we clear the build ID.
RELEASE_LDFLAGS := $(call make_ldflags, -s -w -buildid=)

# Linting uses a lot of memory, so keep it under control by limiting the number
# of workers if requested.
ifneq ($(workers),)
LINT_WORKERS = --concurrency=$(workers)
endif

# CI sets the checked-out merge's base so only issues on changed lines are
# reported. Other runs retain the baseline configured in .golangci.yml.
ifneq ($(LINT_BASE),)
LINT_DIFF = --new-from-rev=$(LINT_BASE)
endif

# Docker cache mounting strategy:
# - CI (GitHub Actions): Use bind mounts to host paths that GA caches persist.
# - Local: Use Docker named volumes (much faster on macOS/Windows due to
#   avoiding slow host-syncing overhead).
# Paths inside container must match GOCACHE/GOMODCACHE in tools/Dockerfile.
ifdef CI
# In CI, build the tools image through BuildKit with the GitHub Actions
# cache backend, so the expensive layer that compiles the custom linter
# is restored from the cache store instead of being rebuilt on every
# cold runner. Only the nightly run writes a new snapshot: an exported
# image is roughly 650 MiB, and exporting from every PR would evict the
# shared Go build caches. The runner exposes the required credentials;
# see the lint job in .github/workflows/main.yml. Local builds (no CI)
# keep the default local layer cache and don't need the flags.
export DOCKER_BUILD_ARGS = --load --progress=plain --cache-from type=gha
ifdef LINT_WRITE_CACHE
# A cache export is only an optimization. If GitHub's cache service is
# unavailable or rate-limits us, keep the lint result green.
DOCKER_BUILD_ARGS += --cache-to type=gha,mode=min,ignore-error=true
endif
# CI mode: bind mount to host paths that GitHub Actions caches.
DOCKER_TOOLS_BASE = docker run \
  --rm \
  -v "$${HOME}/.cache/go-build:/tmp/build/.cache" \
  -v "$${HOME}/go/pkg/mod:/tmp/build/.modcache" \
  -v "$${HOME}/.cache/golangci-lint:/root/.cache/golangci-lint" \
  -v "$$(pwd):/build"
DOCKER_TOOLS = $(DOCKER_TOOLS_BASE) lnd-tools
DOCKER_TOOLS_LINT_BASE = $(DOCKER_TOOLS_BASE) -e GOGC
DOCKER_TOOLS_LINT = $(DOCKER_TOOLS_LINT_BASE) lnd-tools
else
# Local mode: Docker named volumes for fast macOS/Windows performance.
# Detect if we're in a git worktree. Use git rev-parse --git-common-dir to get
# the path to the main git directory for the linter's diff processor to work
# correctly with the new-from-rev setting.
GIT_COMMON_DIR := $(shell \
  common_dir="$$(git rev-parse --git-common-dir 2>/dev/null)"; \
  if [ "$$common_dir" != ".git" ] && [ -n "$$common_dir" ]; then \
    echo "$$common_dir"; \
  fi)
GIT_VOLUME := $(if $(GIT_COMMON_DIR),-v "$(GIT_COMMON_DIR):$(GIT_COMMON_DIR):ro",)
DOCKER_TOOLS_BASE = docker run \
  --rm \
  -v lnd-go-build-cache:/tmp/build/.cache \
  -v lnd-go-mod-cache:/tmp/build/.modcache \
  -v lnd-go-lint-cache:/root/.cache/golangci-lint \
  -v "$$(pwd):/build"
DOCKER_TOOLS = $(DOCKER_TOOLS_BASE) lnd-tools
DOCKER_TOOLS_LINT_BASE = $(DOCKER_TOOLS_BASE) $(GIT_VOLUME) -e GOGC
DOCKER_TOOLS_LINT = $(DOCKER_TOOLS_LINT_BASE) lnd-tools
endif

GREEN := "\\033[0;32m"
NC := "\\033[0m"
define print
	echo $(GREEN)$1$(NC)
endef

default: scratch

all: scratch check install

# ============
# DEPENDENCIES
# ============
$(BTCD_BIN):
	@$(call print, "Installing btcd.")
	cd $(TOOLS_DIR); $(GOCC) install -trimpath $(BTCD_PKG)

# ============
# INSTALLATION
# ============

#? build: Build lnd and lncli binaries, place them in project directory
build:
	@$(call print, "Building debug lnd and lncli.")
	$(GOBUILD) -tags="$(DEV_TAGS)" -o lnd-debug $(DEV_GCFLAGS) $(DEV_LDFLAGS) $(PKG)/cmd/lnd
	$(GOBUILD) -tags="$(DEV_TAGS)" -o lncli-debug $(DEV_GCFLAGS) $(DEV_LDFLAGS) $(PKG)/cmd/lncli

#? build-itest: Build integration test binaries, place them in itest directory
build-itest:
	@$(call print, "Building itest btcd and lnd.")
	CGO_ENABLED=0 $(GOBUILD) -tags="integration" -o itest/btcd-itest$(EXEC_SUFFIX) $(DEV_LDFLAGS) $(BTCD_PKG)
	CGO_ENABLED=0 $(GOBUILD) -tags="$(ITEST_TAGS)" $(ITEST_COVERAGE) -o itest/lnd-itest$(EXEC_SUFFIX) $(DEV_LDFLAGS) $(PKG)/cmd/lnd

	@$(call print, "Building itest binary for ${backend} backend.")
	CGO_ENABLED=0 $(GOTEST) -v ./itest -tags="$(DEV_TAGS) $(RPC_TAGS) integration $(backend)" -c -o itest/itest.test$(EXEC_SUFFIX)

#? build-itest-race: Build integration test binaries in race detector mode, place them in itest directory
build-itest-race:
	@$(call print, "Building itest btcd and lnd with race detector.")
	CGO_ENABLED=0 $(GOBUILD) -tags="integration" -o itest/btcd-itest$(EXEC_SUFFIX) $(DEV_LDFLAGS) $(BTCD_PKG)
	CGO_ENABLED=1 $(GOBUILD) -race -tags="$(ITEST_TAGS)" -o itest/lnd-itest$(EXEC_SUFFIX) $(DEV_LDFLAGS) $(PKG)/cmd/lnd

	@$(call print, "Building itest binary for ${backend} backend.")
	CGO_ENABLED=0 $(GOTEST) -v ./itest -tags="$(DEV_TAGS) $(RPC_TAGS) integration $(backend)" -c -o itest/itest.test$(EXEC_SUFFIX)

#? install-binaries: Build and install lnd and lncli binaries, place them in $GOPATH/bin
install-binaries:
	@$(call print, "Installing lnd and lncli.")
	$(GOINSTALL) -tags="${tags}" -ldflags="$(RELEASE_LDFLAGS)" $(PKG)/cmd/lnd
	$(GOINSTALL) -tags="${tags}" -ldflags="$(RELEASE_LDFLAGS)" $(PKG)/cmd/lncli

#? manpages: generate and install man pages
manpages:
	@$(call print, "Generating man pages lncli.1 and lnd.1.")
	./scripts/gen_man_pages.sh $(DESTDIR) $(PREFIX)

#? install: Build and install lnd and lncli binaries and place them in $GOPATH/bin.
install: install-binaries

#? install-all: Performs all the same tasks as the install command along with generating and installing the man pages for the lnd and lncli binaries. This command is useful in an environment where a user has root access and so has write access to the man page directory.
install-all: install manpages

#? release-install: Build and install lnd and lncli release binaries, place them in $GOPATH/bin
release-install:
	@$(call print, "Installing release lnd and lncli.")
	env CGO_ENABLED=0 $(GOINSTALL) -v -trimpath -ldflags="$(RELEASE_LDFLAGS)" -tags="$(RELEASE_TAGS)" $(PKG)/cmd/lnd
	env CGO_ENABLED=0 $(GOINSTALL) -v -trimpath -ldflags="$(RELEASE_LDFLAGS)" -tags="$(RELEASE_TAGS)" $(PKG)/cmd/lncli

# Default output directory for cross-release-install. CI overrides this to
# $RUNNER_TEMP so large cross-compiled binaries do not fill Ubuntu's /tmp tmpfs.
CROSS_OUT_DIR ?= /tmp

#? cross-release-install: Build lnd and lncli release binaries for single/all supported platforms to $(CROSS_OUT_DIR) (default /tmp, useful for checking cross compilation or priming release build cache).
# The loop enables set -e so the first failing platform fails CI immediately
# instead of being masked by later iterations, and sets GOOS/GOARCH/GOARM per
# command so GOARM resets cleanly across mixed ARMv6, ARMv7, and non-ARM runs.
cross-release-install:
	@$(call print, "Cross compiling release lnd and lncli.")
	set -e; \
	mkdir -p "$(CROSS_OUT_DIR)"; \
	for sys in $(BUILD_SYSTEM); do \
		echo "Building lnd and lncli for $$sys"; \
		os=$$(echo $$sys | cut -d- -f1); \
		arch=$$(echo $$sys | cut -d- -f2); \
		arm=""; \
		if [ "$$arch" = "armv6" ]; then \
			arch=arm; arm=6; \
		elif [ "$$arch" = "armv7" ]; then \
			arch=arm; arm=7; \
		fi; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=$$arm $(GOBUILD) -trimpath -ldflags="$(RELEASE_LDFLAGS)" -tags="$(RELEASE_TAGS)" -o "$(CROSS_OUT_DIR)/lnd-$$sys" $(PKG)/cmd/lnd; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=$$arm $(GOBUILD) -trimpath -ldflags="$(RELEASE_LDFLAGS)" -tags="$(RELEASE_TAGS)" -o "$(CROSS_OUT_DIR)/lncli-$$sys" $(PKG)/cmd/lncli; \
		echo; \
	done

#? release: Build the full set of reproducible release binaries for all supported platforms. Make sure the generated mobile RPC stubs don't influence our vendor package by removing them first in the clean-mobile target.
release: clean-mobile
	@$(call print, "Releasing lnd and lncli binaries.")
	$(VERSION_CHECK)
	./scripts/release.sh build-release "$(VERSION_TAG)" "$(BUILD_SYSTEM)" "$(RELEASE_TAGS)" "$(RELEASE_LDFLAGS)" "$(GO_VERSION)"

#? docker-release: Same as release but within a docker container to support reproducible builds on BSD/MacOS platforms
docker-release-cache:
	$(call check_docker_release_cache,$(DOCKER_RELEASE_GOCACHE))
	$(call check_docker_release_cache,$(DOCKER_RELEASE_GOMODCACHE))

docker-release: docker-release-cache
	@$(call print, "Building release helper docker image.")
	if [ "$(tag)" = "" ]; then echo "Must specify tag=<commit_or_tag>!"; exit 1; fi

	docker build -t lnd-release-helper -f make/builder.Dockerfile make/

	# Run the actual compilation inside the docker image. We pass in all flags
	# that we might want to overwrite in manual tests.
	$(DOCKER_RELEASE_HELPER) make release tag="$(tag)" sys="$(sys)" COMMIT="$(COMMIT)"

#? release-notes: Fold the release note fragments into the release notes of version=<major>.<minor>.<patch>, listing the contributors since from=<tag> (defaults to the newest release tag below version)
release-notes:
	@$(call print, "Folding release note fragments.")
	if [ "$(version)" = "" ]; then echo "Must specify version=<major>.<minor>.<patch>!"; exit 1; fi
	$(GOCC) run ./scripts/release-notes "$(version)" $(from)

docker-tools:
	@$(call print, "Building tools docker image.")
	docker build -t lnd-tools $(DOCKER_BUILD_ARGS) $(TOOLS_DIR)

# Short commit hash of the working tree, with a `-dirty` suffix if there are
# uncommitted changes. Unlike $(COMMIT), this never picks up submodule tags
# like `kvdb/v1.5.1` — `/` is not a valid character in a docker image tag.
# `--match='__no_such_tag__'` forces `git describe` to ignore all tags so
# `--always` falls back to the short hash.
DOCKER_DEV_COMMIT := $(shell git describe --always --dirty --match='__no_such_tag__')

# Image (name:tag) produced by `docker-dev-build`. Also consumed by
# `docker-dev-lndinit-build` so the lndinit image is always layered on
# whatever `docker-dev-build` just built. Defaults to `lnd-dev:<short-hash>`
# (e.g. `lnd-dev:f5a093c1f` on commit f5a093c1f).
DOCKER_DEV_IMAGE ?= lnd-dev:$(DOCKER_DEV_COMMIT)

# Repository name for the lndinit dev image; the tag is always
# `lnd-dev-$(DOCKER_DEV_COMMIT)` so it's obvious which docker-dev-build image
# the lndinit image was layered on.
LNDINIT_REPO ?= lndinit

# Build context (path or git URL with optional #ref) for lndinit's dev.Dockerfile.
# NOTE: `#` is escaped as `\#` so make doesn't treat the ref as a comment.
LNDINIT_CONTEXT ?= https://github.com/lightninglabs/lndinit.git\#main

# Full lndinit image name:tag, derived from LNDINIT_REPO and DOCKER_DEV_COMMIT.
LNDINIT_IMAGE := $(LNDINIT_REPO):lnd-dev-$(DOCKER_DEV_COMMIT)

# dev.Dockerfile uses BuildKit cache mounts unconditionally, so these targets
# always go through `docker buildx build`.
#? docker-dev-build: Build a development docker image from dev.Dockerfile (override DOCKER_DEV_IMAGE=<name:tag>)
docker-dev-build:
	@$(call print, "Building dev docker image $(DOCKER_DEV_IMAGE).")
	docker buildx build -t $(DOCKER_DEV_IMAGE) -f dev.Dockerfile .

#? docker-dev-lndinit-build: Build an lndinit dev image layered on the docker-dev-build image (override LNDINIT_REPO=<name>, LNDINIT_CONTEXT=<git ref or path>)
docker-dev-lndinit-build: docker-dev-build
	@$(call print, "Building lndinit docker image $(LNDINIT_IMAGE) on top of $(DOCKER_DEV_IMAGE).")
	IMG='$(DOCKER_DEV_IMAGE)'; \
	TAG="$${IMG##*:}"; \
	case "$$IMG" in \
	    *:*) case "$$TAG" in */*) HAS_TAG=no ;; *) HAS_TAG=yes ;; esac ;; \
	    *)   HAS_TAG=no ;; \
	esac; \
	if [ "$$HAS_TAG" != yes ]; then \
	    echo "DOCKER_DEV_IMAGE=$$IMG has no tag; set DOCKER_DEV_IMAGE=<name>:<tag>" >&2; \
	    exit 1; \
	fi; \
	CTX='$(LNDINIT_CONTEXT)'; \
	if [ -d "$$CTX" ]; then \
	    DOCKERFILE="$$CTX/dev.Dockerfile"; \
	else \
	    DOCKERFILE=dev.Dockerfile; \
	fi; \
	docker buildx build \
	    --build-arg BASE_IMAGE="$${IMG%:*}" \
	    --build-arg BASE_IMAGE_VERSION="$$TAG" \
	    -t $(LNDINIT_IMAGE) -f "$$DOCKERFILE" "$$CTX"

#? docker-dev-lndinit-build-push: Build the lndinit dev image (via docker-dev-lndinit-build) and push $(LNDINIT_IMAGE). `docker login` to that registry must already be done.
docker-dev-lndinit-build-push: docker-dev-lndinit-build
	@$(call print, "Pushing lndinit docker image $(LNDINIT_IMAGE).")
	docker push $(LNDINIT_IMAGE)

scratch: build


# =======
# TESTING
# =======

#? check: Run unit and integration tests
check: unit itest

db-instance:
ifeq ($(dbbackend),postgres)
	# Remove a previous postgres instance if it exists.
	docker rm lnd-postgres --force || echo "Starting new postgres container"

	# Start a fresh postgres instance. Allow a maximum of 500 connections so
	# that multiple lnd instances with a maximum number of connections of 20
	# each can run concurrently. Note that many of the settings here are
	# specifically for integration testing and are not fit for running
	# production nodes. The increase in max connections ensures that there
	# are enough entries allocated for the RWConflictPool to allow multiple
	# conflicting transactions to track serialization conflicts. The
	# increase in predicate locks and locks per transaction is to allow the
	# queries to lock individual rows instead of entire tables, helping
	# reduce serialization conflicts. Disabling sequential scan for small
	# tables also helps prevent serialization conflicts by ensuring lookups
	# lock only relevant rows in the index rather than the entire table.
	docker run --name lnd-postgres -e POSTGRES_PASSWORD=postgres -p 6432:5432 -d postgres:13-alpine -N 1500 -c max_pred_locks_per_transaction=1024 -c max_locks_per_transaction=128 -c enable_seqscan=off
	docker logs -f lnd-postgres >itest/postgres.log 2>&1 &

	# Wait for the instance to be started.
	sleep $(POSTGRES_START_DELAY)
endif

clean-itest-logs:
	rm -rf itest/*.log itest/.logs-*

#? itest-only: Only run integration tests without re-building binaries
itest-only: clean-itest-logs db-instance
	@$(call print, "Running integration tests with ${backend} backend.")
	date
	EXEC_SUFFIX=$(EXEC_SUFFIX) scripts/itest_part.sh 0 1 $(SHUFFLE_SEED) $(TEST_FLAGS) $(ITEST_FLAGS) -test.v
	$(COLLECT_ITEST_COVERAGE)

#? itest: Build and run integration tests
itest: build-itest itest-only

#? itest-race: Build and run integration tests in race detector mode
itest-race: build-itest-race itest-only

#? itest-parallel: Build and run integration tests in parallel mode, running up to ITEST_PARALLELISM test tranches in parallel (default 4)
itest-parallel: clean-itest-logs build-itest db-instance
	@$(call print, "Running tests")
	date
	EXEC_SUFFIX=$(EXEC_SUFFIX) scripts/itest_parallel.sh $(ITEST_PARALLELISM) $(NUM_ITEST_TRANCHES) $(SHUFFLE_SEED) $(TEST_FLAGS) $(ITEST_FLAGS)
	$(COLLECT_ITEST_COVERAGE)

#? itest-clean: Kill all running itest processes
itest-clean:
	@$(call print, "Cleaning old itest processes")
	killall lnd-itest || echo "no running lnd-itest process found";

#? unit: Run unit tests
unit: $(BTCD_BIN)
	@$(call print, "Running unit tests.")
	$(UNIT)

#? unit-module: Run unit tests of all submodules
unit-module:
	@$(call print, "Running submodule unit tests.")
	scripts/unit_test_modules.sh

#? unit-debug: Run unit tests with debug log output enabled
unit-debug: $(BTCD_BIN)
	@$(call print, "Running debug unit tests.")
	$(UNIT_DEBUG)

#? unit-cover: Run unit tests in coverage mode
unit-cover: $(BTCD_BIN)
	@$(call print, "Running unit coverage tests.")
	$(UNIT_COVER)

#? unit-race: Run unit tests in race detector mode
unit-race: $(BTCD_BIN)
	@$(call print, "Running unit race tests.")
	env CGO_ENABLED=1 GORACE="history_size=7 halt_on_errors=1" $(UNIT_RACE)

#? unit-bench: Run benchmark tests
unit-bench: $(BTCD_BIN)
	@$(call print, "Running benchmark tests.")
	$(UNIT_BENCH)

# =============
# FLAKE HUNTING
# =============

#? flakehunter-itest: Run the integration tests continuously until one fails
flakehunter-itest: build-itest
	@$(call print, "Flake hunting ${backend} integration tests.")
	while [ $$? -eq 0 ]; do make itest-only icase='${icase}' backend='${backend}'; done

#? flakehunter-unit: Run the unit tests continuously until one fails
flakehunter-unit:
	@$(call print, "Flake hunting unit test.")
	scripts/unit-test-flake-hunter.sh ${pkg} ${case}

#? flakehunter-unit-all: Run all unit tests continuously until one fails
flakehunter-unit-all: $(BTCD_BIN)
	@$(call print, "Flake hunting unit tests.")
	while [ $$? -eq 0 ]; do make unit; done

#? flakehunter-unit-race: Run all unit tests in race detector mode continuously until one fails
flakehunter-unit-race: $(BTCD_BIN)
	@$(call print, "Flake hunting unit tests in race detector mode.")
	while [ $$? -eq 0 ]; do make unit-race; done

#? flakehunter-itest-parallel: Run the integration tests continuously until one fails, running up to ITEST_PARALLELISM test tranches in parallel (default 4)
flakehunter-itest-parallel:
	@$(call print, "Flake hunting ${backend} integration tests in parallel.")
	while [ $$? -eq 0 ]; do make itest-parallel tranches=1 parallel=${ITEST_PARALLELISM} icase='${icase}' backend='${backend}'; done

# =============
# FUZZING
# =============

#? fuzz: Run the fuzzing tests
fuzz:
	@$(call print, "Fuzzing packages '$(FUZZPKG)'.")
	scripts/fuzz.sh run "$(FUZZPKG)" "$(FUZZ_TEST_RUN_TIME)" "$(FUZZ_NUM_PROCESSES)"

# =========
# UTILITIES
# =========

#? fmt: Format source code and fix imports
fmt:
	@$(call print, "Fixing imports.")
	$(GOTOOL) $(GOIMPORTS_PKG) -w $(GOFILES_NOVENDOR) 
	@$(call print, "Formatting source.")
	gofmt -l -w -s $(GOFILES_NOVENDOR)

#? fmt-check: Make sure source code is formatted and imports are correct
fmt-check: fmt
	@$(call print, "Checking fmt results.")
	if test -n "$$(git status --porcelain)"; then echo "code not formatted correctly, please run `make fmt` again!"; git status; git diff; exit 1; fi

#? check-go-version-yaml: Verify that the Go version is correct in all YAML files
check-go-version-yaml:
	@$(call print, "Checking for target Go version (v$(GO_VERSION)) in YAML files (*.yaml, *.yml)")
	./scripts/check-go-version-yaml.sh $(GO_VERSION)

#? check-go-version-dockerfile: Verify that the Go version is correct in all Dockerfile files
check-go-version-dockerfile:
	@$(call print, "Checking for target Go version (v$(GO_VERSION)) in Dockerfile files (*Dockerfile)")
	./scripts/check-go-version-dockerfile.sh $(GO_VERSION)

#? check-go-version: Verify that the Go version is correct in all project files
check-go-version: check-go-version-dockerfile check-go-version-yaml

#? lint-source: Run static code analysis
lint-source: docker-tools
	@$(call print, "Linting source.")
	$(DOCKER_TOOLS_LINT) custom-gcl run -v $(LINT_WORKERS) $(LINT_DIFF)

#? lint-config-check: Verify that the lint config is up to date
#  We use the official linter here not our custom one because for checking the
#  config file it does not matter.
lint-config-check:
	@$(call print, "Checking lint config is up to date.")
	$(GOTOOL) $(GOLINT_PKG) config verify -v

#? lint: Run static code analysis
lint: check-go-version lint-config-check lint-source

#? build-native-linter: Build the custom golangci-lint binary natively
build-native-linter:
	@$(call print, "Building custom linter natively.")
	cd tools && CGO_ENABLED=0 $(GOCC) tool $(GOLINT_PKG) custom

# The native lint targets below (lint-config-check-native, lint-source-native,
# and lint-module-native) intentionally omit a build-native-linter prerequisite
# and invoke ./tools/custom-gcl directly. Callers such as CI restore the cached
# binary or run `make build-native-linter` on a cold checkout first, then invoke
# these targets separately so a cache hit avoids recompiling custom-gcl.

#? lint-config-check-native: Verify that the lint config is up to date using the prebuilt native custom linter
lint-config-check-native:
	@$(call print, "Checking lint config is up to date (native).")
	./tools/custom-gcl config verify -v

#? lint-source-native: Run static code analysis natively using the prebuilt custom linter
lint-source-native:
	@$(call print, "Linting source (native).")
	GOWORK=off ./tools/custom-gcl run -v $(LINT_WORKERS) $(LINT_DIFF)

#? lint-native: Run static code analysis without Docker (faster on macOS)
lint-native: check-go-version lint-config-check build-native-linter
	@$(call print, "Linting source (native).")
	GOWORK=off ./tools/custom-gcl run -v $(LINT_WORKERS) \
	  --new-from-rev=$$(git merge-base HEAD master)

#? lint-module: Run static code analysis on all submodules (or specify module=<name> for a specific one)
lint-module: docker-tools
	@$(call print, "Linting submodules.")
	LINT_MODULE_MAKE="$(MAKE)" LINT_MODULE_WORKERS="$(workers)" \
		scripts/lint_modules.sh "$(module)"

# lint-module-run runs the linter for one module. It is called by
# scripts/lint_modules.sh so all lint targets share the Docker cache and Git
# worktree mounts defined above.
lint-module-run:
	$(DOCKER_TOOLS_LINT_BASE) \
		--workdir "/build/$(module)" \
		lnd-tools custom-gcl run -v $(LINT_WORKERS) $(LINT_DIFF) \
		-c "$(lint_config)"

#? lint-module-native: Run static code analysis natively on all submodules (or specify module=<name>)
lint-module-native:
	@$(call print, "Linting submodules (native).")
	LINT_MODULE_MAKE="$(MAKE)" LINT_MODULE_WORKERS="$(workers)" \
		LINT_MODULE_TARGET=lint-module-native-run \
		LINT_CONFIG_ROOT="$(CURDIR)" \
		scripts/lint_modules.sh "$(module)"

# lint-module-native-run runs the native custom linter for one submodule,
# reusing the host Go toolchain and build cache.
lint-module-native-run:
	cd "$(module)" && \
		GOWORK=off "$(CURDIR)/tools/custom-gcl" run -v $(LINT_WORKERS) $(LINT_DIFF) \
		-c "$(lint_config)"

#? protolint: Lint proto files using protolint
protolint:
	@$(call print, "Linting proto files.")
	docker run --rm --volume "$$(pwd):/workspace" --workdir /workspace yoheimuta/protolint lint lnrpc/

#? tidy-module: Run `go mod` tidy for all modules
tidy-module:
	echo "Running 'go mod tidy' for all modules"
	scripts/tidy_modules.sh

#? tidy-module-check: Make sure all modules are up to date
tidy-module-check: tidy-module
	if test -n "$$(git status --porcelain)"; then echo "modules not updated, please run `make tidy-module` again!"; git status; exit 1; fi

#? list: List all available make targets
list:
	@$(call print, "Listing commands:")
	@$(MAKE) -qp | \
		awk -F':' '/^[a-zA-Z0-9][^$$#\/\t=]*:([^=]|$$)/ {split($$1,A,/ /);for(i in A)print A[i]}' | \
		grep -v Makefile | \
		sort

#? help: List all available make targets with their descriptions
help: Makefile
	@$(call print, "Listing commands:")
	@sed -n 's/^#?//p' $< | column -t -s ':' |  sort | sed -e 's/^/ /'

#? backwards-compat-test: Run basic backwards compatibility test
backwards-compat-test:
	@$(call print, "Running backwards compatability test")
	./scripts/bw-compatibility-test/test.sh

#? sqlc: Generate sql models and queries in Go
sqlc:
	@$(call print, "Generating sql models and queries in Go")
	./scripts/gen_sqlc_docker.sh

#? sqlc-check: Make sure sql models and queries are up to date
sqlc-check: sqlc
	@$(call print, "Verifying sql code generation.")
	if test -n "$$(git status --porcelain '*.go')"; then echo "SQL models not properly generated!"; git status --porcelain '*.go'; exit 1; fi

#? rpc: Compile protobuf definitions and generate REST proxy stubs
rpc:
	@$(call print, "Compiling protos.")
	cd ./lnrpc; ./gen_protos_docker.sh

#? rpc-format: Format protobuf definition files
rpc-format:
	@$(call print, "Formatting protos.")
	cd ./lnrpc; find . -name "*.proto" | xargs clang-format --style=file -i

#? rpc-check: Make sure protobuf definitions are up to date
rpc-check: rpc
	@$(call print, "Verifying protos.")
	cd ./lnrpc; ../scripts/check-rest-annotations.sh
	if test -n "$$(git status --porcelain)"; then echo "Protos not properly formatted or not compiled with v3.4.0"; git status; git diff; exit 1; fi

#? rpc-js-compile: Compile protobuf definitions and generate JSON/WASM stubs
rpc-js-compile:
	@$(call print, "Compiling JSON/WASM stubs.")
	GOOS=js GOARCH=wasm $(GOBUILD) -tags="$(WASM_RELEASE_TAGS)" $(PKG)/lnrpc/...

#? sample-conf-check: Make sure default values in the sample-lnd.conf file are set correctly
sample-conf-check:
	@$(call print, "Checking that default values in the sample-lnd.conf file are set correctly")
	scripts/check-sample-lnd-conf.sh "$(RELEASE_TAGS)"

#? mobile-rpc: Compile mobile RPC stubs from the protobuf definitions
mobile-rpc:
	@$(call print, "Creating mobile RPC from protos.")
	cd ./lnrpc; COMPILE_MOBILE=1 SUBSERVER_PREFIX=1 ./gen_protos_docker.sh

#? vendor: Create a vendor directory with all dependencies
vendor:
	@$(call print, "Re-creating vendor directory.")
	rm -r vendor/; $(GOCC) mod vendor

#? apple: Build mobile RPC stubs and project template for iOS and macOS
apple: mobile-rpc
	@$(call print, "Building iOS and macOS cxframework ($(IOS_BUILD)).")
	mkdir -p $(IOS_BUILD_DIR)
	$(GOMOBILE_BIN) bind -target=ios,iossimulator,macos -tags="mobile $(DEV_TAGS) $(RPC_TAGS)" -ldflags "$(RELEASE_LDFLAGS)" -v -o $(IOS_BUILD) $(MOBILE_PKG)

#? ios: Build mobile RPC stubs and project template for iOS
ios: mobile-rpc
	@$(call print, "Building iOS cxframework ($(IOS_BUILD)).")
	mkdir -p $(IOS_BUILD_DIR)
	$(GOMOBILE_BIN) bind -target=ios,iossimulator -tags="mobile $(DEV_TAGS) $(RPC_TAGS)" -ldflags "$(RELEASE_LDFLAGS)" -v -o $(IOS_BUILD) $(MOBILE_PKG)

#? macos: Build mobile RPC stubs and project template for macOS
macos: mobile-rpc
	@$(call print, "Building macOS cxframework ($(IOS_BUILD)).")
	mkdir -p $(IOS_BUILD_DIR)
	$(GOMOBILE_BIN) bind -target=macos -tags="mobile $(DEV_TAGS) $(RPC_TAGS)" -ldflags "$(RELEASE_LDFLAGS)" -v -o $(IOS_BUILD) $(MOBILE_PKG)

#? android: Build mobile RPC stubs and project template for Android
android: mobile-rpc
	@$(call print, "Building Android library ($(ANDROID_BUILD)).")
	mkdir -p $(ANDROID_BUILD_DIR)
	$(GOMOBILE_BIN) bind -target=android -androidapi 21 -tags="mobile $(DEV_TAGS) $(RPC_TAGS)" -ldflags "$(RELEASE_LDFLAGS) $(ANDROID_EXTLDFLAGS)" -v -o $(ANDROID_BUILD) $(MOBILE_PKG)

#? mobile: Build mobile RPC stubs and project templates for iOS and Android
mobile: ios android

#? clean: Remove all generated files
clean:
	@$(call print, "Cleaning source.$(NC)")
	$(RM) ./lnd-debug ./lncli-debug
	$(RM) ./lnd-itest ./lncli-itest
	$(RM) -r ./vendor .vendor-new

#? clean-mobile: Remove all generated mobile files
clean-mobile:
	@$(call print, "Cleaning autogenerated mobile RPC stubs.")
	$(RM) -r mobile/build
	$(RM) mobile/*_generated.go

#? clean-docker-volumes: Remove Docker cache volumes used for local development
clean-docker-volumes:
	@$(call print, "Removing Docker cache volumes.")
	docker volume rm lnd-go-build-cache lnd-go-mod-cache lnd-go-lint-cache 2>/dev/null || true

.PHONY: all \
	btcd \
	default \
	build \
	install \
	scratch \
	check \
	help \
	itest-only \
	itest \
	unit \
	unit-debug \
	unit-cover \
	unit-race \
	flakehunter \
	flake-unit \
	fmt \
	lint \
	lint-config-check-native \
	lint-source-native \
	lint-module \
	lint-module-run \
	lint-module-native \
	lint-module-native-run \
	lint-native \
	list \
	rpc \
	rpc-format \
	rpc-check \
	rpc-js-compile \
	mobile-rpc \
	vendor \
	ios \
	android \
	mobile \
	clean \
	clean-docker-volumes \
	docker-dev-build \
	docker-dev-lndinit-build \
	docker-dev-lndinit-build-push
