DEV_TAGS = dev
RPC_TAGS = autopilotrpc chainrpc invoicesrpc neutrinorpc peersrpc signrpc switchrpc walletrpc watchtowerrpc
LOG_TAGS =
TEST_FLAGS =
ITEST_FLAGS =
ITEST_COVERAGE =
COLLECT_ITEST_COVERAGE =
EXEC_SUFFIX =
COVER_PKG = $$($(GOCC) list -deps -tags="$(DEV_TAGS)" ./... | grep '$(PKG)')
COVER_FLAGS = -coverprofile=coverage.txt -covermode=atomic -coverpkg=$(PKG)/...
NUM_ITEST_TRANCHES = 4
ITEST_PARALLELISM = $(NUM_ITEST_TRANCHES)
UNIT_PARALLEL ?= 4
POSTGRES_START_DELAY = 5
SHUFFLE_SEED = 0

# If rpc option is set also add all extra RPC tags to DEV_TAGS
ifneq ($(with-rpc),)
DEV_TAGS += $(RPC_TAGS)
endif

# Scale the number of parallel running itest tranches.
ifneq ($(tranches),)
NUM_ITEST_TRANCHES = $(tranches)
ITEST_PARALLELISM = $(NUM_ITEST_TRANCHES)
endif

# Give the ability to run the same tranche multiple times at the same time,
# or override bounded package parallelism for unit/race targets.
ifneq ($(parallel),)
ITEST_PARALLELISM = $(parallel)
UNIT_PARALLEL = $(parallel)
endif

# Set the seed for shuffling the test cases.
ifneq ($(shuffleseed),)
SHUFFLE_SEED = $(shuffleseed)
endif

# Set the base dir if specified.
ifneq ($(basedir),)
ITEST_FLAGS += -basedir=$(basedir)
endif

# Windows needs to append a .exe suffix to all executable files, otherwise it
# won't run them.
ifneq ($(windows),)
EXEC_SUFFIX = .exe
endif

# If specific package is being unit tested, construct the full name of the
# subpackage.
ifneq ($(pkg),)
UNITPKG := $(PKG)/$(pkg)
UNIT_TARGETED = yes
COVER_PKG = $(PKG)/$(pkg)
endif

# If a specific unit test case is being target, construct test.run filter.
ifneq ($(case),)
TEST_FLAGS += -test.run=$(case)
UNIT_TARGETED = yes
endif

# Define the integration test.run filter if the icase argument was provided.
ifneq ($(icase),)
TEST_FLAGS += -test.run="TestLightningNetworkDaemon/tranche.*/.*-of-.*/.*/$(icase)"
endif

# Optional CI quarantine filter for the compiled integration test binary.
ifneq ($(ITEST_SKIP),)
ITEST_FLAGS += -test.skip="$$ITEST_SKIP"
endif

# Run itests with specified db backend.
ifneq ($(dbbackend),)
ITEST_FLAGS += -dbbackend=$(dbbackend)
endif

# Select miner backend independently from chain backend. Defaults to btcd.
ifneq ($(minerbackend),)
ITEST_FLAGS += -minerbackend=$(minerbackend)
endif

ifeq ($(dbbackend),etcd)
DEV_TAGS += kvdb_etcd
endif

ifeq ($(dbbackend),postgres)
ifneq ($(nativesql),)
ITEST_FLAGS += -nativesql
endif
ifneq ($(nativesqlwallet),)
ITEST_FLAGS += -nativesqlwallet=$(nativesqlwallet)
endif
ifneq ($(txisolation),)
ITEST_FLAGS += -postgrestxisolation=$(txisolation)
endif
DEV_TAGS += kvdb_postgres
endif

ifeq ($(dbbackend),sqlite)
ifneq ($(nativesql),)
ITEST_FLAGS += -nativesql
endif
ifneq ($(nativesqlwallet),)
ITEST_FLAGS += -nativesqlwallet=$(nativesqlwallet)
endif
DEV_TAGS += kvdb_sqlite
endif

ifneq ($(tags),)
DEV_TAGS += ${tags}
endif

# Enable integration test coverage (requires Go >= 1.20.0).
ifneq ($(cover),)
ITEST_COVERAGE = -cover
COLLECT_ITEST_COVERAGE = $(GOCC) tool covdata textfmt -i=itest/cover -o coverage.txt
endif

# Define the log tags that will be applied only when running unit tests. If none
# are provided, we default to "nolog" which will be silent.
ifneq ($(log),)
LOG_TAGS := ${log}
else
LOG_TAGS := nolog
endif

# If a timeout was requested, construct initialize the proper flag for the go
# test command. If not, we set 180m (up from the default 10m).
ifneq ($(timeout),)
TEST_FLAGS += -test.timeout=$(timeout)
else
TEST_FLAGS += -test.timeout=180m
endif

ifneq ($(verbose),)
TEST_FLAGS += -test.v
endif

ifneq ($(nocache),)
TEST_FLAGS += -test.count=1
endif

# If the short flag is added, then any unit tests marked with "testing.Short()"
# will be skipped.
ifneq ($(short),)
TEST_FLAGS += -short
endif

GOLIST := $(GOCC) list -tags="$(DEV_TAGS)" -deps $(PKG)/... | grep '$(PKG)'| grep -v '/vendor/'

# UNIT_TARGTED is undefined iff a specific package and/or unit test case is
# not being targeted.
UNIT_TARGETED ?= no

# If a specific package/test case was requested, run the unit test for the
# targeted case. Otherwise, default to running all tests.
ifeq ($(UNIT_TARGETED), yes)
UNIT := $(GOTEST) -tags="$(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS)" $(TEST_FLAGS) $(UNITPKG)
UNIT_DEBUG := $(GOTEST) -v -tags="$(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS)" $(TEST_FLAGS) $(UNITPKG)
UNIT_RACE := $(GOTEST) -tags="$(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS) lowscrypt" $(TEST_FLAGS) -race $(UNITPKG)
# NONE is a special value which selects no other tests but only executes the benchmark tests here.
UNIT_BENCH := $(GOTEST) -tags="$(DEV_TAGS) $(LOG_TAGS)" -test.bench=. -test.run=NONE $(UNITPKG)
endif

ifeq ($(UNIT_TARGETED), no)
# Include lowscrypt across full-suite unit/race/cover runs to match targeted
# race tests without weakening production scrypt defaults.
UNIT_TAGS := $(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS) lowscrypt

# When tag_scope=1 and tags are set, restrict execution to packages
# transitively affected by the extra build tags; otherwise run $(PKG)/... with
# bounded Go package parallelism (-p) and one shared tmpfs Postgres container.
ifeq ($(tag_scope)-$(if $(tags),1,0),1-1)
UNIT_BASE_TAGS := $(filter-out $(tags),$(DEV_TAGS)) $(RPC_TAGS) $(LOG_TAGS) lowscrypt
UNIT_RUN = pkgs=$$(scripts/tag_affected_pkgs.sh "$(GOCC)" "$(PKG)" "$(UNIT_BASE_TAGS)" "$(tags)") || exit $$?; test -n "$$pkgs" || { echo "tag_scope produced no packages" >&2; exit 1; }; scripts/with_test_postgres.sh $(GOTEST) -p=$(UNIT_PARALLEL)
UNIT := $(UNIT_RUN) -tags="$(UNIT_TAGS)" $(TEST_FLAGS) $$pkgs
UNIT_DEBUG := $(UNIT_RUN) -v -tags="$(UNIT_TAGS)" $(TEST_FLAGS) $$pkgs
UNIT_RACE := $(UNIT_RUN) -tags="$(UNIT_TAGS)" $(TEST_FLAGS) -race $$pkgs
else
UNIT := scripts/with_test_postgres.sh $(GOTEST) -p=$(UNIT_PARALLEL) -tags="$(UNIT_TAGS)" $(TEST_FLAGS) $(PKG)/...
UNIT_DEBUG := scripts/with_test_postgres.sh $(GOTEST) -p=$(UNIT_PARALLEL) -v -tags="$(UNIT_TAGS)" $(TEST_FLAGS) $(PKG)/...
UNIT_RACE := scripts/with_test_postgres.sh $(GOTEST) -p=$(UNIT_PARALLEL) -tags="$(UNIT_TAGS)" $(TEST_FLAGS) -race $(PKG)/...
endif
# NONE is a special value which selects no other tests but only executes the benchmark tests here.
UNIT_BENCH := $(GOLIST) | $(XARGS) env $(GOTEST) -tags="$(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS)" -test.bench=. -test.run=NONE
endif


# Default to btcd backend if not set.
ifeq ($(backend),)
backend = btcd
endif

# Construct the integration test command with the added build flags.
ITEST_TAGS := $(DEV_TAGS) $(RPC_TAGS) integration $(backend)

# Construct the coverage test command with the added build flags. Only apply
# lowscrypt on non-targeted full-suite coverage runs.
ifeq ($(UNIT_TARGETED), no)
UNIT_COVER := $(GOTEST) $(COVER_FLAGS) -tags="$(UNIT_TAGS)" $(TEST_FLAGS) $(COVER_PKG)
else
UNIT_COVER := $(GOTEST) $(COVER_FLAGS) -tags="$(DEV_TAGS) $(RPC_TAGS) $(LOG_TAGS)" $(TEST_FLAGS) $(COVER_PKG)
endif
