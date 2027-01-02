.PHONY: all linked-target-dir build test acceptance test-uniffi-link test-simd-parity bench bench-crossover bench-spin-policy bench-scaling bench-dispatch bench-alloc-counters bench-adversarial soak loadgen-stress loadgen-soak lint alloc-gate check-specs check-formal ci-local docs docs-check cross fuzz fuzz-race clean install install-build uninstall bench-wasm

GOBIN := $(shell go env GOBIN)
ifeq ($(GOBIN),)
GOBIN := $(shell go env GOPATH)/bin
endif
export PATH := $(GOBIN):$(PATH)

PREFIX ?= $(shell if [ -w /usr/local ]; then echo /usr/local; else echo $(HOME)/.local; fi)
LIBDIR ?= $(PREFIX)/lib
INCLUDEDIR ?= $(PREFIX)/include
BINDIR ?= $(PREFIX)/bin
PKGCONFIGDIR ?= $(LIBDIR)/pkgconfig
# Staging root for packagers. Every file lands under $(DESTDIR)<dir>; the
# generated gusset.pc names the final <dir>, never DESTDIR.
DESTDIR ?=

# Cargo's output directory, as cargo itself resolves it from the environment.
TARGET_DIR ?= $(if $(CARGO_TARGET_DIR),$(CARGO_TARGET_DIR),target)

# The archive `install` puts at $(LIBDIR)/libgusset.a. By default Gusset's own,
# built here. Pass ARCHIVE=<umbrella>/target/release/libgusset.a to install the
# adopter's umbrella archive instead (docs/adoption.md, Option A): that is the
# only archive a Go binary can link, so it is the one gusset.pc must describe.
# An explicit ARCHIVE is not rebuilt.
INSTALL_BUILD := $(if $(filter undefined,$(origin ARCHIVE)),install-build)
ARCHIVE ?= $(TARGET_DIR)/release/libgusset.a

# The one place the version is typed is [workspace.package] in Cargo.toml.
# `cargo pkgid` prints path+file:///.../crates/gusset#0.0.2 (or #gusset@0.0.2).
# HASH, not a literal '#': GNU Make 3.81 (macOS's make) reads '#' inside
# $(shell …) as a comment and stops with "unterminated call to function".
HASH := \#
GUSSET_VERSION = $(shell cargo pkgid -p gusset 2>/dev/null | sed 's/.*[$(HASH)@]//')

all: build

# The directory cargo must write into. internal/ffi/gen.go reads the first
# libgusset.a it finds in ./target/release, then ./target/debug, and stages a
# copy with its LLVM bitcode removed in ./target/gusset, the only directory
# internal/ffi/ffi.go links from (the go command refuses the bitcode in a local
# -L directory, GO-2026-6853). A target that runs `cargo build` and then links Go
# against the result is only honest when cargo wrote into ./target: with
# CARGO_TARGET_DIR=/x, cargo builds /x/release/libgusset.a, gen.go stages
# whatever ./target still holds (an old archive, or nothing), and the hash
# describes that old archive. Those targets refuse instead, naming both archives.
# `install` honours CARGO_TARGET_DIR (ARCHIVE above) and does not link Go
# against the archive, so it does not take this check.
LINKED_TARGET_DIR := $(CURDIR)/target
TARGET_DIR_REFUSAL = cargo builds $(abspath $(TARGET_DIR))/release/libgusset.a \
	but gen.go reads $(LINKED_TARGET_DIR)/release/libgusset.a (then debug) and stages it for internal/ffi to link \
	(CARGO_TARGET_DIR=$(CARGO_TARGET_DIR)). Unset CARGO_TARGET_DIR for this target \
	or set it to $(LINKED_TARGET_DIR)

# $(error) rather than a shell test, so `make -n build` refuses too: a dry run
# that prints a plan which would link the wrong archive is the same lie.
linked-target-dir:
	$(if $(filter-out $(LINKED_TARGET_DIR),$(abspath $(TARGET_DIR))),$(error $(TARGET_DIR_REFUSAL)))

build: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	go build ./...

# Installing builds the archive and gussetvet only. `build` is not a
# dependency: an install needs the archive, not a Go tree linked against it,
# and it honours a CARGO_TARGET_DIR that `build` refuses. It also runs no
# `go generate`, so it writes nothing into the source tree.
install-build:
	cargo build --locked --release

# Shell-quote a make value: 'it'\''s'.
shq = '$(subst ','\'',$(1))'

# gusset.pc is rendered and installed atomically by tools/ci/cigate install-pc
# (temp file in $(DESTDIR)$(PKGCONFIGDIR), literal substitution so `|`, `&`,
# and `\` are preserved byte for byte, checked chmod 0644, fsync, and rename).
# pkg-config splits Libs and Cflags on whitespace, so a directory with
# whitespace in it is refused rather than installed as a file that cannot be used.
install: $(INSTALL_BUILD)
	@version=$(call shq,$(GUSSET_VERSION)); \
	case "$$version" in [0-9]*.[0-9]*.[0-9]*) ;; \
		*) echo "install: cannot read the version from Cargo.toml (cargo pkgid gave '$$version')" >&2; exit 1;; esac; \
	for d in $(call shq,$(LIBDIR)) $(call shq,$(INCLUDEDIR)); do \
		case "$$d" in *[[:space:]]*) echo "install: '$$d' contains whitespace; pkg-config cannot use it" >&2; exit 1;; esac; \
	done; \
	[ -f $(call shq,$(ARCHIVE)) ] || { echo "install: archive $(call shq,$(ARCHIVE)) does not exist" >&2; exit 1; }; \
	go -C tools/gussetvet build -o $(call shq,$(abspath $(TARGET_DIR)))/gussetvet . || exit 1; \
	install -d $(call shq,$(DESTDIR)$(LIBDIR)) $(call shq,$(DESTDIR)$(INCLUDEDIR)) \
		$(call shq,$(DESTDIR)$(BINDIR)) $(call shq,$(DESTDIR)$(PKGCONFIGDIR)) || exit 1; \
	stage_dir=$$(mktemp -d) || exit 1; \
	trap 'rm -rf "$$stage_dir"' EXIT; \
	go run ./tools/gussetseal -stage -o "$$stage_dir/libgusset.a" $(call shq,$(ARCHIVE)) >/dev/null || exit 1; \
	install -m 644 "$$stage_dir/libgusset.a" $(call shq,$(DESTDIR)$(LIBDIR))/libgusset.a || exit 1; \
	install -m 644 internal/ffi/gusset.h $(call shq,$(DESTDIR)$(INCLUDEDIR))/gusset.h || exit 1; \
	install -m 755 $(call shq,$(TARGET_DIR))/gussetvet $(call shq,$(DESTDIR)$(BINDIR))/gussetvet || exit 1; \
	go run ./tools/ci/cigate install-pc \
		-in gusset.pc.in \
		-out $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc \
		-libdir $(call shq,$(LIBDIR)) \
		-includedir $(call shq,$(INCLUDEDIR)) \
		-version "$$version" || exit 1; \
	echo "Gusset $$version installed to" $(call shq,$(DESTDIR)$(PREFIX))

uninstall:
	@rm -f $(call shq,$(DESTDIR)$(LIBDIR))/libgusset.a
	@rm -f $(call shq,$(DESTDIR)$(INCLUDEDIR))/gusset.h
	@rm -f $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc
	@rm -f $(call shq,$(DESTDIR)$(BINDIR))/gussetvet
	@echo Gusset uninstalled from $(call shq,$(DESTDIR)$(PREFIX))

test: linked-target-dir
	cargo test --locked --workspace
	cargo test --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target
	go generate ./internal/ffi
	go test -v ./...
	go -C tools/gussetvet test -v ./...

# Fail-closed tiered E2E acceptance suite (tests/e2e, tiers 1-5).
acceptance:
	go run ./tools/ci/acceptance -tier all

# The typed Go client of examples/uniffi_bindgen_go against its compiled Rust
# engine, through a real handle. The example crate is the umbrella of
# docs/adoption.md step 1: its libgusset.a holds Gusset and the engine, the one
# unsealed staticlib R14 allows. CGO_LDFLAGS comes before internal/ffi's own -L,
# so -lgusset resolves to the umbrella and target/'s archive is never opened;
# if it were, the shim's init_uniffi_engine would be undefined and the link
# would fail. --target-dir pins the umbrella's output, so a global
# CARGO_TARGET_DIR cannot land it on top of Gusset's own libgusset.a. Nothing
# here builds target/ or regenerates internal/ffi's archive hash. -count=1: the
# test registers the engine and replays the golden counters, both process-wide.
#
# The Go build cache does not hash the archive the linker reads (internal/ffi/
# gen.go exists for that reason, and it hashes only target/{release,debug}/
# libgusset.a, never this umbrella). This recipe's own form, a plain
# `go test -count=1`, relinks every time (measured on go1.27.3: two identical
# runs both ran the linker), so it never links a stale archive. A cached link
# does exist for `go test -c -o <file>` when that output file already exists,
# and then it skipped the linker after a byte of the archive changed. The
# recipe therefore also hashes the umbrella and passes the digest in -ldflags,
# which the link's cache key includes: it costs nothing here and keeps the
# recipe safe if it is ever changed to a form that caches the link. The -X
# names no real variable, which the linker ignores; the value is only a cache
# key. tests/ci/uniffi_link_cache_test.go holds the recipe to this.
#
# The recipe's -ldflags replaces any -ldflags in GOFLAGS for this one command:
# go applies GOFLAGS first and an explicit flag after it, and the later
# -ldflags wins whole (they are not merged). A developer's -ldflags in
# GOFLAGS therefore does not reach this link. Everything else in GOFLAGS
# (-race, -tags, ...) still applies. Pass extra linker flags through the
# recipe, not GOFLAGS, if this link needs them.
UNIFFI_UMBRELLA := examples/uniffi_bindgen_go/rust/target/debug/libgusset.a
UNIFFI_STAGED_DIR := examples/uniffi_bindgen_go/rust/target/gusset
UNIFFI_STAGED := $(UNIFFI_STAGED_DIR)/libgusset.a

test-uniffi-link:
	cargo build --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target
	go -C tools/gussetvet run . -tags gusset_uniffi_engine "$(CURDIR)/examples/uniffi_bindgen_go"
	umbrella_sha=$$(go run ./tools/gussetseal -stage -o $(UNIFFI_STAGED) $(UNIFFI_UMBRELLA)); \
	test $${#umbrella_sha} -eq 64 || { echo "cannot stage $(UNIFFI_UMBRELLA); run: cargo build --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target" >&2; exit 1; }; \
	CGO_LDFLAGS="-L$(CURDIR)/$(UNIFFI_STAGED_DIR)" go test -count=1 -tags gusset_uniffi_engine -ldflags "-X github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go.umbrellaSHA256=$$umbrella_sha" -v ./examples/uniffi_bindgen_go/...

# The SIMD comparison in docs/choosing.md is only worth reading if every arm
# computes the same sum. bench/seed/go is its own module and the file needs
# GOEXPERIMENT=simd, so neither `go test ./...` nor the root simd run reaches it.
test-simd-parity: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	GOEXPERIMENT=simd go -C bench/seed/go vet .
	go run ./tools/ci/cigate test-filtered -env GOEXPERIMENT=simd -- go test -C bench/seed/go -json -run '^TestSIMDSumSquaresCgoParity$$' -count=1 .

# -count=10: benchstat refuses to quote a confidence interval below 6 samples, and
# the committed data used to have 5 — so every README figure was a point estimate
# with no dispersion behind it.
BENCH_COUNT ?= 10

# The sweep's own repetition count, lower than BENCH_COUNT because each of its
# repetitions is four concurrency levels up to 2048 callers rather than a 1s
# time budget — but never below 6, for the reason above.
SCALING_COUNT ?= 6

# Isolated single-count processes per transport for BenchmarkThreadPressure.
# Never below 6 so benchstat and benchplot can compute 95% confidence intervals
# without thread-count inheritance across repetitions.
PRESSURE_COUNT ?= 6

# Every recording goes through bench/record.sh. It holds a lock so a second run
# refuses instead of interleaving, checks that no other Go benchmark is running,
# measures CPU idle before and after, runs each arm in its own process into its
# own temporary file, and only then assembles the published file with a
# provenance header naming what it checked. A run that fails any of those writes
# nothing at all, leaving the previous honest measurement in place.
#
# A script rather than recipe lines because Make runs each line in its own
# shell, so a lock held across several commands and a trap that survives an
# interrupt cannot be written here. The lock is the part that mattered: two
# working sessions on this checkout each ran a recording target, both appended
# to one results file, and a third benchmark process competed for the same
# cores. Nothing about that requires a mistake — it is what a shared checkout
# does — which is why the fix has to be mechanical rather than a rule about
# being careful.
BENCH_RESULTS ?= bench/results/$(shell go env GOOS)-$(shell go env GOARCH)-go$(shell go env GOVERSION | sed 's/^go//')-rust$(shell rustc --version | cut -d' ' -f2).txt

bench: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	RECORD_DIR=. RECORD_PKG=./bench bench/record.sh $(BENCH_RESULTS) 1s $(BENCH_COUNT) .

# Raw blocking cgo versus Gusset on byte-identical work.
#
# A separate target, a separate module and a separate results directory.
# Separate module because Go forbids cgo in _test.go files and neither
# libffibench nor a benchmark-only Gusset dependency belongs in the main
# module's build graph. Separate directory because tools/benchdoc refuses to run
# when bench/results holds more than one .txt — it will not guess which platform
# the README is describing — and these are a different measurement, not another
# platform's copy of the same one.
#
# The thread-pressure half runs a fixed iteration count rather than a time
# budget: each iteration dispatches 512 concurrent calls, so a 1s budget would
# take minutes to no extra effect.
BENCHTIME ?= 1s
CROSS_SUFFIX ?= $(shell go env GOOS)-$(shell go env GOARCH)-go$(shell go env GOVERSION | sed 's/^go//')-rust$(shell rustc --version | cut -d' ' -f2).txt
# One directory per platform: benchplot charts exactly one recording from each and
# refuses two in one place. darwin/arm64 is the top level; anything else gets its
# own folder, of which benchplot reads linux-amd64.
CROSS_PLATFORM := $(shell go env GOOS)-$(shell go env GOARCH)
CROSS_DIR ?= bench/results/crossover$(if $(filter-out darwin-arm64,$(CROSS_PLATFORM)),/$(CROSS_PLATFORM))
bench-crossover: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	@# Each (shape, transport) arm in its own process.
	@#
	@# Not tidiness: a parallel blocking-cgo arm leaves a few hundred Ms behind,
	@# Go never destroys an M, and every arm that runs afterwards in that process
	@# pays for them. Whether that effect is large enough to matter here has not
	@# been measured — the file that was cited as proof of it turned out to have
	@# been written by two concurrent recordings, so its "degradation" was
	@# unattributable. The isolation stays because the cost is one process per
	@# arm and the alternative is unfalsifiable.
	@#
	@# One output file for the in-process arms in bench/seed/go, and one for the
	@# out-of-process IsolateIPC arm in internal/isolate (keeping internal/isolate
	@# behind Go's internal package boundary); record.sh assembles each file's
	@# arms after they all pass.
	bench/record.sh $(CROSS_DIR)/transport-$(CROSS_SUFFIX) $(BENCHTIME) $(BENCH_COUNT) \
		CrossoverSerial/PureGo CrossoverSerial/RawCgo CrossoverSerial/SemCgo CrossoverSerial/Gusset \
		CrossoverParallel/PureGo CrossoverParallel/RawCgo CrossoverParallel/SemCgo CrossoverParallel/Gusset
	RECORD_DIR=. RECORD_PKG=./internal/isolate bench/record.sh $(CROSS_DIR)/isolate-$(CROSS_SUFFIX) $(BENCHTIME) $(BENCH_COUNT) \
		CrossoverSerial/IsolateIPC CrossoverParallel/IsolateIPC
	@# One transport per file, and one isolated -count=1 process per repetition.
	@#
	@# This measures threads, not time, and Go never destroys an M — so every
	@# thread a run creates is still there for the next one. Both transports in
	@# one file would make the Gusset figure inherit the ~200 threads blocking
	@# cgo just created, and -count>1 in a single process would make every
	@# repetition after the first read a delta of zero against threads its own
	@# predecessor made. RECORD_ISOLATE_REPS=1 spawns PRESSURE_COUNT separate
	@# single-count processes per transport and assembles them into one certified
	@# recording with repeat-run spread.
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-rawcgo-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/RawCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-semcgo-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/SemCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-gusset-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/Gusset'

# Spin-policy comparison: SpinBalanced (default) versus SpinLowCPU across
# serial work sizes, 1/2/4/8/GOMAXPROCS concurrency sweeps, and co-located
# goroutine wakeup latency, reporting both wall-clock ns/op and cpu-ns/op.
SPIN_BENCHTIME ?= 200ms
bench-spin-policy: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	bench/record.sh $(CROSS_DIR)/spin-policy-$(CROSS_SUFFIX) $(SPIN_BENCHTIME) $(SCALING_COUNT) \
		CrossoverSerial/Gusset CrossoverSerial/LowCPU \
		CrossoverConcurrency/RawCgo CrossoverConcurrency/Gusset CrossoverConcurrency/LowCPU \
		CoLocatedWakeup/SpinBalanced CoLocatedWakeup/SpinLowCPU

# The concurrency sweep the thread-cost chart is drawn from.
#
# bench-crossover answers "does blocking cgo grow the thread pool" at one
# concurrency level. The curve is what tells the shapes apart: blocking cgo
# tracking concurrency against SemCgo and Gusset tracking the pool. `tools/benchplot`
# reads these files.
#
# Isolation matters more here than anywhere else. Multiple transports in one
# process make every row report the same inherited high-water mark, and the
# chart then draws identical flat lines, which reads as "cgo is fine". The
# benchmark withholds its absolute peak once it sees a second transport in the
# process, so a contaminated run now fails benchplot rather than charting a
# false result.
bench-scaling: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	@# One transport per file, and one isolated -count=1 process per repetition.
	@#
	@# Go never destroys an M, so running -count=SCALING_COUNT in a single
	@# process leaves every thread repetition 1 created in place for repetitions
	@# 2..N, causing peakDthreads to record 0 on repetitions 2..N.
	@# RECORD_ISOLATE_REPS=1 spawns SCALING_COUNT separate single-count
	@# processes per transport (matching ThreadPressure) and assembles them into
	@# one certified recording with real peakDthreads deltas and repeat-run
	@# spread.
	@#
	@# SCALING_COUNT defaults to 6 so benchstat can quote 95% confidence
	@# intervals (benchstat refuses below 6 samples).
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/scaling-rawcgo-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/RawCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/scaling-semcgo-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/SemCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/scaling-gusset-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/Gusset'

# Raw blocking cgo, native Gusset, and pure-Go Wasm (wazero) on byte-identical
# rs_spin work. Lives in its own module (bench/wasm/go.mod) so wazero never
# enters the main module's build graph, and writes into bench/results/wasm/ so
# tools/benchdoc still sees a single top-level results file in bench/results/.
bench-wasm: linked-target-dir
	cargo build --locked --release
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	rustup target add wasm32-unknown-unknown
	cargo build --locked --release --target wasm32-unknown-unknown --manifest-path bench/wasm/rs/Cargo.toml
	go generate ./internal/ffi
	RECORD_DIR=bench/wasm RECORD_PKG=. bench/record.sh bench/results/wasm/spin-$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		WasmSpin/RawCgo WasmSpin/Gusset WasmSpin/Wazero

# The in-process dispatch comparison, crates/gusset/benches/dispatch.rs: the
# diagnostic engine against registered engines, opcode 0 and nonzero. A cargo
# arm of record.sh, so it takes the same lock, idle checks and provenance header
# as the Go arms. COUNT is the bench's --rounds (its floor is 10); BENCHTIME does
# not apply. cargo bench builds its own binary and links no Go, so this target
# needs neither the linked archive nor `cargo build --release`. A subdirectory
# for the reason bench-crossover has one: benchdoc reads bench/results/*.txt as
# one platform's copy of one measurement.
bench-dispatch:
	RECORD_DIR=. bench/record.sh bench/results/dispatch/$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		cargo:gusset/dispatch

# The allocator accounting counters under parallel load,
# crates/gusset/benches/alloc_counters.rs: count_buffer_alloc and
# count_buffer_dealloc from 1, 2, 4 and 8 threads. The same kind of cargo arm as
# bench-dispatch, so the same notes apply. The Go side of this measurement is
# BenchmarkBufferAllocParallel, recorded by `make bench`; to A/B a change to the
# counters, record that one with RECORD_VARIANTS instead (a cargo arm cannot be a
# variant arm).
bench-alloc-counters:
	RECORD_DIR=. bench/record.sh bench/results/alloc-counters/$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		cargo:gusset/alloc_counters

# Tier 1 adversarial benchmarks: oversubscribed tail latency, concurrent
# deadline storms, panic-firewall overhead under contention, 1-64 MiB payload
# transfers, and GOMEMLIMIT/GC pacing. Each arm runs in its own process via
# bench/record.sh and writes into bench/results/adversarial/ so tools/benchdoc
# never sees extra top-level .txt files. ADVERSARIAL_COUNT defaults to 6 so
# benchstat quotes confidence intervals.
ADVERSARIAL_COUNT ?= 6
ADVERSARIAL_BENCHTIME ?= 500ms
bench-adversarial: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	RECORD_DIR=. RECORD_PKG=./bench/adversarial bench/record.sh \
		bench/results/adversarial/adversarial-$(CROSS_SUFFIX) \
		$(ADVERSARIAL_BENCHTIME) $(ADVERSARIAL_COUNT) \
		BenchmarkAdversarialTailLatency \
		BenchmarkAdversarialDeadlineStorm \
		BenchmarkAdversarialPanicFirewall \
		BenchmarkAdversarialLargePayload \
		BenchmarkAdversarialMemLimitGC

# Tier 2 standalone soak harness: sustained mixed-workload traffic checking RSS
# growth, open FD leaks, Rust LiveBytes growth, ring stalls, and rolling p99
# latency drift.
SOAK_DURATION ?= 30s
soak: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	go run ./tools/soak -duration $(SOAK_DURATION)

# Open-loop adversarial stress and soak harness (tools/loadgen).
# Writes JSON time-series reports into target/loadgen/ so bench/results/*.txt
# and tools/benchdoc / tools/benchplot stay untouched.
LOADGEN_DIR ?= target/loadgen
LOADGEN_STRESS_DURATION ?= 5s

# Thresholds live in tools/loadgen/policies/<scenario>.json; 0 turns a check off
# for latency, slope, rate, live-byte and thread limits. large-transfer has no RSS
# slope limit: over a few seconds the fitted slope is mostly noise, and good runs
# have exceeded 700 MiB/min. Its end-of-run Rust live-byte limit still applies.
loadgen-stress: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	@mkdir -p $(LOADGEN_DIR)
	@for s in oversubscribed deadline-storm panic-storm large-transfer memlimit; do \
		echo "== loadgen stress: $$s ($(LOADGEN_STRESS_DURATION))"; \
		go run ./tools/loadgen run --scenario=$$s --duration=$(LOADGEN_STRESS_DURATION) --out=$(LOADGEN_DIR)/$$s.json || exit 1; \
		go run ./tools/loadgen compare --policy=tools/loadgen/policies/$$s.json $(LOADGEN_DIR)/$$s.json || exit 1; \
	done

loadgen-soak: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	@mkdir -p $(LOADGEN_DIR)
	go run ./tools/loadgen run --scenario=soak-mixed --duration=$(SOAK_DURATION) --out=$(LOADGEN_DIR)/soak.json
	go run ./tools/loadgen compare --policy=tools/loadgen/policies/soak-mixed.json $(LOADGEN_DIR)/soak.json

# Supported platform set, compile-verified. Gusset is unix-only by construction
# (POSIX pipe, sigaltstack, pthread stack accounting); lib.rs fails the build on a
# non-unix target rather than letting it fail deep inside pool::sys.
#
# x86_64-apple-darwin is in the set because docs/platforms.md and CONTRIBUTING.md
# call it supported; it was the one claim `make cross` never compiled. Adding a
# target that cannot be installed is an error, not a skip: a platform that was
# not compiled must not read as one that was.
CROSS_TARGETS ?= x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu x86_64-unknown-linux-musl aarch64-unknown-linux-musl x86_64-apple-darwin aarch64-apple-darwin
cross:
	@for t in $(CROSS_TARGETS); do \
		echo "== cargo check --target $$t"; \
		rustup target add $$t || { echo "cross: could not install target $$t"; exit 1; }; \
		cargo check --locked -p gusset --target $$t --all-targets || exit 1; \
	done
	@echo "cross: all supported targets compile"

# Native Go fuzzing over the FFI boundary. FUZZTIME is short by default so this is
# usable locally; CI runs it longer. Pass FUZZ_RACE=1 or run `make fuzz-race` to
# enable the Go race detector on the fuzz targets. That is a local tool: no
# workflow runs it.
FUZZTIME ?= 30s
FUZZ_RACE ?=
FUZZ_RACE_FLAG := $(if $(filter 1 true yes,$(FUZZ_RACE)),-race,)
FUZZ_TARGETS ?= FuzzCallRefusesWithoutEngine FuzzDiagnosticEngineNeverAborts FuzzBufferLifecycle
# The completion-record parsers (pipe bytes and ring slots) are internal to the
# root package, so they fuzz there.
FUZZ_TARGETS_ROOT ?= FuzzTicketReaderPipeBytes FuzzRingSlotDecode \
	FuzzTicketReaderPipeSplitReads FuzzTicketReaderPipeRecords FuzzTicketReaderFakeRing \
	FuzzTicketReaderRustRing FuzzOpcodeFromContext FuzzReadTraceCarrier \
	FuzzExtractCallHeaderDeadline FuzzHandleOpSequence
fuzz:
	go generate ./internal/ffi
	@for t in $(FUZZ_TARGETS); do \
		echo "== fuzzing $$t for $(FUZZTIME)$(if $(FUZZ_RACE_FLAG), (race),)"; \
		go test $(FUZZ_RACE_FLAG) -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZTIME) ./tests/pitfalls/ || exit 1; \
	done
	@for t in $(FUZZ_TARGETS_ROOT); do \
		echo "== fuzzing $$t for $(FUZZTIME)$(if $(FUZZ_RACE_FLAG), (race),)"; \
		go test $(FUZZ_RACE_FLAG) -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZTIME) -fuzzminimizetime 10x . || exit 1; \
	done

fuzz-race:
	$(MAKE) fuzz FUZZ_RACE=1

# One pipeline, shared with the CI "Lint & Boundary Audits" job: gofmt, go vet,
# gussetvet, staticcheck, govulncheck, the forbidden-pattern audit, version parity, clippy
# (--all-targets, so the R3 disallowed-method rules reach test code), cargo fmt
# and cargo-deny across every Go module and Cargo workspace. A missing or wrongly
# versioned tool fails the step with the command that installs it; see
# tools/ci/lint.sh and tools/ci/versions.env.
lint:
	tools/ci/lint.sh

# The allocation and byte-allocation gate (R5), shared with the CI bench job.
# Reads raw `go test -bench -benchmem` output and enforces both allocs/op (-max)
# and B/op (-max-bytes) ceilings on every deterministic gated benchmark.
#
# -max is the steady allocs/op, exactly. -max-bytes is the steady B/op plus room
# for one-time setup: go test divides every byte allocated in the timed loop by
# b.N, and a handle's first call allocates about 6 KB. An idle 100ms run does
# thousands of iterations and shows 1-2 B/op for the 1-byte call path; a busy
# machine can leave b.N near 100 and show 60. So every row whose handle is cold
# when timing starts gets at least 96 bytes over its steady value, which holds
# down to about 70 iterations. The 0-byte result rows warm up first and get 16.
# An extra allocation per call is caught by -max whatever its size.
# ChannelHop, DeadlineExpiry, Stats and the pure-Go SumSquares rows have no such
# setup and stay at 0 B/op.
# tools/ci/benchgate/testdata/allocs_low_n.txt holds real low-b.N samples that
# these bounds must accept (TestAllocBoundsAcceptLowIterationRuns).
#
# Excluded gated benchmarks (not in ALLOC_BOUNDS):
# - BenchmarkCompletionTransport: its parallel rows allocate variably from
#   RunParallel goroutines depending on scheduling (and ci-local does not run it).
# - BenchmarkDeadlineInFlight: each iteration sleeps 50 ms, so short benchtimes
#   execute only b.N=1..2 and amortize one-time setup non-deterministically.
# - BenchmarkCancelStorm: RunParallel cancellation races vary B/op with scheduling.
# - BenchmarkProcCallEcho, BenchmarkSupervisorCallEcho: out-of-process pipe IPC
#   buffering varies B/op with b.N, and neither ci-local nor the no-base CI path
#   runs ./internal/isolate.
#
# A benchmark missing from the file fails the gate rather than passing it.
ALLOC_FILE ?= bench/results/allocs.tmp
ALLOC_BOUNDS ?= \
	-max ChannelHop=0 -max-bytes ChannelHop=0 \
	-max DeadlineExpiry=0 -max-bytes DeadlineExpiry=0 \
	-max Discard=0 -max-bytes Discard=96 \
	-max Stats=0 -max-bytes Stats=0 \
	-max GussetCallNoop=1 -max-bytes GussetCallNoop=96 \
	-max GussetCallParallel=1 -max-bytes GussetCallParallel=96 \
	-max GussetSubmitWait=1 -max-bytes GussetSubmitWait=96 \
	-max CallNoopBare=1 -max-bytes CallNoopBare=96 \
	-max CallNoopTraced=1 -max-bytes CallNoopTraced=96 \
	-max BufferAllocParallel=3 -max-bytes BufferAllocParallel=160 \
	-max GussetBufferLarge=1 -max-bytes GussetBufferLarge=65664 \
	-max GussetBufferLargeZeroCopy=3 -max-bytes GussetBufferLargeZeroCopy=160 \
	-max Area1/Inline4096B=1 -max-bytes Area1/Inline4096B=4192 \
	-max Area1/GoSreeRoundTrip/4097B=7 -max-bytes Area1/GoSreeRoundTrip/4097B=5248 \
	-max Area1/AutoSpillCall/4097B=1 -max-bytes Area1/AutoSpillCall/4097B=4960 \
	-max Area1/CallBytes/4097B=1 -max-bytes Area1/CallBytes/4097B=4960 \
	-max Area1/GoSreeRoundTrip/64KiB=7 -max-bytes Area1/GoSreeRoundTrip/64KiB=66048 \
	-max Area1/AutoSpillCall/64KiB=1 -max-bytes Area1/AutoSpillCall/64KiB=65664 \
	-max Area1/CallBytes/64KiB=1 -max-bytes Area1/CallBytes/64KiB=65664 \
	-max Area1/ReusedBufCallBuffer/64KiB=3 -max-bytes Area1/ReusedBufCallBuffer/64KiB=232 \
	-max Area1_ErrorPath/FfiErrString=3 -max-bytes Area1_ErrorPath/FfiErrString=200 \
	-max Area1_ErrorPath/FfiTypedErrStatus=3 -max-bytes Area1_ErrorPath/FfiTypedErrStatus=200 \
	-max Area1_ErrorPath/InlineOkEnvelope32B=1 -max-bytes Area1_ErrorPath/InlineOkEnvelope32B=128 \
	-max GussetCallResult/0B=0 -max-bytes GussetCallResult/0B=16 \
	-max GussetCallResult/48B=1 -max-bytes GussetCallResult/48B=64 \
	-max GussetCallResult/49B=1 -max-bytes GussetCallResult/49B=80 \
	-max GussetCallResult/80B=1 -max-bytes GussetCallResult/80B=96 \
	-max GussetCallResult/81B=1 -max-bytes GussetCallResult/81B=112 \
	-max GussetCallResult/256B=1 -max-bytes GussetCallResult/256B=272 \
	-max GussetCallResult/1024B=1 -max-bytes GussetCallResult/1024B=1040 \
	-max GussetCallResult/4096B=1 -max-bytes GussetCallResult/4096B=4160 \
	-max GussetCallResult/4097B=1 -max-bytes GussetCallResult/4097B=4928 \
	-max GussetSubmitWaitResult/0B=0 -max-bytes GussetSubmitWaitResult/0B=16 \
	-max GussetSubmitWaitResult/48B=1 -max-bytes GussetSubmitWaitResult/48B=64 \
	-max GussetSubmitWaitResult/49B=1 -max-bytes GussetSubmitWaitResult/49B=80 \
	-max GussetSubmitWaitResult/80B=1 -max-bytes GussetSubmitWaitResult/80B=96 \
	-max GussetSubmitWaitResult/81B=1 -max-bytes GussetSubmitWaitResult/81B=112 \
	-max GussetSubmitWaitResult/256B=1 -max-bytes GussetSubmitWaitResult/256B=272 \
	-max GussetSubmitWaitResult/1024B=1 -max-bytes GussetSubmitWaitResult/1024B=1040 \
	-max GussetSubmitWaitResult/4096B=1 -max-bytes GussetSubmitWaitResult/4096B=4160 \
	-max GussetSubmitWaitResult/4097B=1 -max-bytes GussetSubmitWaitResult/4097B=4928 \
	-max GussetWaitBuffer/0B=1 -max-bytes GussetWaitBuffer/0B=192 \
	-max GussetWaitBuffer/48B=2 -max-bytes GussetWaitBuffer/48B=324 \
	-max GussetWaitBuffer/80B=2 -max-bytes GussetWaitBuffer/80B=384 \
	-max GussetWaitBuffer/81B=2 -max-bytes GussetWaitBuffer/81B=368 \
	-max GussetWaitBuffer/256B=2 -max-bytes GussetWaitBuffer/256B=448 \
	-max GussetWaitBuffer/1024B=2 -max-bytes GussetWaitBuffer/1024B=1216 \
	-max GussetWaitBuffer/4096B=2 -max-bytes GussetWaitBuffer/4096B=4288 \
	-max GussetWaitBuffer/4097B=3 -max-bytes GussetWaitBuffer/4097B=232 \
	-max GussetWaitBufferResultSize/0B=1 -max-bytes GussetWaitBufferResultSize/0B=128 \
	-max GussetWaitBufferResultSize/48B=2 -max-bytes GussetWaitBufferResultSize/48B=288 \
	-max GussetWaitBufferResultSize/49B=2 -max-bytes GussetWaitBufferResultSize/49B=192 \
	-max GussetWaitBufferResultSize/80B=2 -max-bytes GussetWaitBufferResultSize/80B=304 \
	-max GussetWaitBufferResultSize/81B=2 -max-bytes GussetWaitBufferResultSize/81B=288 \
	-max GussetWaitBufferResultSize/256B=2 -max-bytes GussetWaitBufferResultSize/256B=384 \
	-max GussetWaitBufferResultSize/1024B=2 -max-bytes GussetWaitBufferResultSize/1024B=1152 \
	-max GussetWaitBufferResultSize/4096B=2 -max-bytes GussetWaitBufferResultSize/4096B=4256 \
	-max GussetWaitBufferResultSize/4097B=3 -max-bytes GussetWaitBufferResultSize/4097B=160 \
	-max SumSquares/256B/GoScalar=0 -max-bytes SumSquares/256B/GoScalar=0 \
	-max SumSquares/256B/GoSIMD=0 -max-bytes SumSquares/256B/GoSIMD=0 \
	-max SumSquares/256B/Gusset=1 -max-bytes SumSquares/256B/Gusset=32 \
	-max SumSquares/4000B/GoScalar=0 -max-bytes SumSquares/4000B/GoScalar=0 \
	-max SumSquares/4000B/GoSIMD=0 -max-bytes SumSquares/4000B/GoSIMD=0 \
	-max SumSquares/4000B/Gusset=1 -max-bytes SumSquares/4000B/Gusset=32 \
	-max SumSquares/65536B/GoScalar=0 -max-bytes SumSquares/65536B/GoScalar=0 \
	-max SumSquares/65536B/GoSIMD=0 -max-bytes SumSquares/65536B/GoSIMD=0 \
	-max SumSquares/65536B/GussetCopy=1 -max-bytes SumSquares/65536B/GussetCopy=32 \
	-max SumSquares/65536B/GussetZeroCopy=1 -max-bytes SumSquares/65536B/GussetZeroCopy=32 \
	-max SumSquares/65536B/GussetCopyIn=4 -max-bytes SumSquares/65536B/GussetCopyIn=160 \
	-max SumSquares/1048576B/GoScalar=0 -max-bytes SumSquares/1048576B/GoScalar=0 \
	-max SumSquares/1048576B/GoSIMD=0 -max-bytes SumSquares/1048576B/GoSIMD=0 \
	-max SumSquares/1048576B/GussetCopy=1 -max-bytes SumSquares/1048576B/GussetCopy=32 \
	-max SumSquares/1048576B/GussetZeroCopy=1 -max-bytes SumSquares/1048576B/GussetZeroCopy=32 \
	-max SumSquares/1048576B/GussetCopyIn=4 -max-bytes SumSquares/1048576B/GussetCopyIn=160
alloc-gate:
	go run ./tools/ci/benchgate allocs $(ALLOC_BOUNDS) $(ALLOC_FILE)

# Every specs/NNN-* directory must validate; fails when the devcouncil binary is missing.
check-specs:
	devcouncil spec validate --all --strict

# Deterministic formal verification: TLC over all specs/formal/*.tla models and
# cargo kani over all #[cfg(kani)] harnesses in crates/gusset. Tool versions are
# pinned in tools/ci/versions.env; override TLA2TOOLS_JAR if already cached.
TLA2TOOLS_JAR ?= $(TARGET_DIR)/formal/tla2tools.jar
check-formal:
	@set -eu; \
	. tools/ci/versions.env; \
	command -v java >/dev/null 2>&1 || { echo "check-formal: java not found" >&2; exit 1; }; \
	command -v cargo-kani >/dev/null 2>&1 || { \
		echo "check-formal: cargo-kani not found; install with:" >&2; \
		echo "  cargo install --locked kani-verifier --version $$KANI_VERIFIER_VERSION && cargo kani setup" >&2; \
		exit 1; }; \
	if [ ! -f $(call shq,$(TLA2TOOLS_JAR)) ]; then \
		echo "check-formal: $(TLA2TOOLS_JAR) not found; download $$TLA2TOOLS_VERSION from:" >&2; \
		echo "  https://github.com/tlaplus/tlaplus/releases/download/$$TLA2TOOLS_VERSION/tla2tools.jar" >&2; \
		exit 1; \
	fi; \
	jar_sha=$$( { sha256sum $(call shq,$(TLA2TOOLS_JAR)) 2>/dev/null || shasum -a 256 $(call shq,$(TLA2TOOLS_JAR)); } | cut -d' ' -f1 ); \
	if [ "$$jar_sha" != "$$TLA2TOOLS_SHA256" ]; then \
		echo "check-formal: $(TLA2TOOLS_JAR) sha256 mismatch (got $$jar_sha, want $$TLA2TOOLS_SHA256)" >&2; \
		exit 1; \
	fi; \
	for spec in specs/formal/*.tla; do \
		cfg="$${spec%.tla}.cfg"; \
		echo "== TLC $$spec"; \
		java -XX:+UseParallelGC -cp $(call shq,$(TLA2TOOLS_JAR)) tlc2.TLC \
			-deadlock -workers auto -cleanup -config "$$cfg" "$$spec" || exit 1; \
	done; \
	for fcfg in specs/formal/faults/*.cfg; do \
		[ -f "$$fcfg" ] || { echo "check-formal: no fault configs in specs/formal/faults/" >&2; exit 1; }; \
		base=$$(basename "$$fcfg" .cfg); \
		spec="specs/formal/$${base%%_*}.tla"; \
		inv="$${base#*_}"; \
		echo "== TLC fault $$fcfg (expect violation of $$inv)"; \
		if out=$$(java -XX:+UseParallelGC -cp $(call shq,$(TLA2TOOLS_JAR)) tlc2.TLC \
			-deadlock -workers auto -cleanup -config "$$fcfg" "$$spec" 2>&1); then \
			echo "check-formal: fault config $$fcfg unexpectedly passed (vacuous invariant $$inv)" >&2; \
			exit 1; \
		fi; \
		echo "$$out" | grep -q "Invariant $$inv is violated" || { \
			echo "check-formal: fault config $$fcfg did not violate expected invariant $$inv" >&2; \
			echo "$$out" >&2; \
			exit 1; \
		}; \
	done; \
	echo "== Kani (crates/gusset)"; \
	cargo metadata --locked --format-version 1 >/dev/null; \
	cargo kani -p gusset

ci-local: build test test-uniffi-link test-simd-parity lint docs-check check-specs
	GOEXPERIMENT=simd go test -run '^$$' -bench . -skip '^(BenchmarkHandleChurn)$$' -benchtime=100ms -benchmem ./bench > $(ALLOC_FILE) || { cat $(ALLOC_FILE); exit 1; }
	go test -run '^$$' -bench '^(BenchmarkCallNoopBare|BenchmarkCallNoopTraced)$$' -benchtime=100ms -benchmem . >> $(ALLOC_FILE) || { cat $(ALLOC_FILE); exit 1; }
	@cat $(ALLOC_FILE)
	$(MAKE) alloc-gate

# R15: every performance number in the docs is generated from committed raw data.
# This target used to print "Documentation up to date" and regenerate nothing,
# while the README's figures disagreed with benchstat over the file they cited.
docs:
	@command -v benchstat >/dev/null 2>&1 || { \
		echo "benchstat not found; install with:"; \
		echo "  . tools/ci/versions.env && go install golang.org/x/perf/cmd/benchstat@\$$BENCHSTAT_VERSION"; exit 1; }
	go run ./tools/benchdoc
	@# benchplot redraws docs/img/*.svg from the same committed raw data.
	@# It shipped with a -check flag that nothing ran and no target invoked, so
	@# the charts could disagree with the data they claim to plot — and did:
	@# crossover.svg was drawn from transport samples taken before the
	@# per-arm process isolation landed.
	go run ./tools/benchplot

docs-check:
	@command -v benchstat >/dev/null 2>&1 || { \
		echo "benchstat not found; install with:"; \
		echo "  . tools/ci/versions.env && go install golang.org/x/perf/cmd/benchstat@\$$BENCHSTAT_VERSION"; exit 1; }
	go run ./tools/benchdoc -check
	go run ./tools/benchplot -check

clean:
	cargo clean
	rm -rf examples/uniffi_bindgen_go/rust/target fuzz/target bench/seed/rs/target
	rm -f bench/results/tmp* bench/results/*.tmp internal/ffi/zz_archive_hash.go

