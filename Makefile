PROGRAM := xcover

# dependencies

git = $(shell command -v git || /bin/false)
bpftool = $(shell command -v bpftool || /bin/false)

# general

mkfile_path := $(abspath $(lastword $(MAKEFILE_LIST)))
current_dir := $(patsubst %/,%,$(dir $(mkfile_path)))
OUTPUT := $(current_dir)/pkg/probe/output

ARCH := $(subst x86_64,x86,$(shell uname -m))
GOARCH := $(subst x86,amd64,$(subst aarch64,arm64,$(ARCH)))
# libbpf headers expect __TARGET_ARCH_arm64, not the uname spelling, so the
# define stays correct if bpf_tracing.h is included later.
BPF_ARCH := $(subst aarch64,arm64,$(ARCH))

# ebpf

VMLINUXH := vmlinux.h
BTFFILE := /sys/kernel/btf/vmlinux

CFLAGS ?= -D__TARGET_ARCH_$(BPF_ARCH)
# BPF_DEBUG=1 compiles in the bpf_printk debug tracing of the BPF program.
ifdef BPF_DEBUG
override CFLAGS += -DXCOVER_DEBUG
endif

BPFTIME := bpftime-libs

# frontend

LDFLAGS = # ASLR and PIE don't hurt. "-linkmode external -extldflags '-no-pie'"
GO_BUILD_FLAGS ?= # CI sets this to -cover to collect coverage from the binary and -tags e2etest so the e2e suite can cap the seen_funcs map.
GO_TEST_FLAGS ?= # CI sets this to -cover plus -args -test.gocoverdir=DIR to collect coverage.

.PHONY: $(PROGRAM)
$(PROGRAM): $(PROGRAM)/bpf $(PROGRAM)/frontend

.PHONY: $(PROGRAM)/frontend
$(PROGRAM)/frontend:
	CGO_ENABLED=0 \
		GOARCH=$(GOARCH) \
		go build $(GO_BUILD_FLAGS) -ldflags=${LDFLAGS} -v -o ${PROGRAM} .

# xcover-userspace: build with bpftime userspace BPF support.
#
# The binary must be dynamically linked: the bpftime syscall server is
# injected through LD_PRELOAD, which the dynamic loader honours and a static
# binary ignores. cgo plus the external linker yields the dynamic ELF. cgo is
# also what lets xcover survive a signal handled on a bpftime thread
# (pkg/bpftime/cgo.go), so -buildmode=pie with CGO_ENABLED=0 is no substitute.
.PHONY: $(PROGRAM)-userspace
$(PROGRAM)-userspace: $(BPFTIME) $(PROGRAM)/bpf
	CC=gcc \
	CGO_ENABLED=1 \
		GOARCH=$(GOARCH) \
		go build $(GO_BUILD_FLAGS) -tags userspace -ldflags='-linkmode=external' -v -o ${PROGRAM}-userspace .

.PHONY: test
test: TEST_PATH ?= ./...
test: | $(PROGRAM)/bpf
	GOARCH=$(GOARCH) \
		go test -ldflags=${LDFLAGS} -v $(TEST_PATH) $(GO_TEST_FLAGS)

.PHONY: test-integration
test-integration: TEST_PATH ?= ./...
test-integration: | $(PROGRAM)/bpf
	GOARCH=$(GOARCH) \
		go test -tags integration -ldflags=${LDFLAGS} -v $(TEST_PATH) $(GO_TEST_FLAGS)

.PHONY: test-e2e
test-e2e: TEST_PATH ?= ./e2e
test-e2e:
	XCOVER_E2E_BIN=$(current_dir)/$(PROGRAM) \
		go test -count=1 -tags e2e -v $(TEST_PATH)

.PHONY: test-e2e-userspace
# Run the userspace BPF e2e tests against an existing $(PROGRAM)-userspace,
# as the current user. It does not build the binary, which needs bpftime.
test-e2e-userspace: TEST_PATH ?= ./e2e
test-e2e-userspace:
	@if [ ! -x $(current_dir)/$(PROGRAM)-userspace ]; then \
		echo "ERROR: $(current_dir)/$(PROGRAM)-userspace not found; run: make $(PROGRAM)-userspace"; \
		exit 1; \
	fi
	XCOVER_E2E_USERSPACE_BIN=$(current_dir)/$(PROGRAM)-userspace \
	XCOVER_E2E_USERSPACE_REQUIRE=1 \
		go test -count=1 -tags e2e -v -run '^TestUserspace' $(TEST_PATH)

.PHONY: e2e-fixtures
# Build one binary per Go fixture module under e2e/testdata, that is every
# directory with a go.mod. The C++ fixture compiles in-test. The e2e
# harness uses the binaries when XCOVER_E2E_FIXTURES points at
# E2E_FIXTURES_DIR. Needs no cgo.
E2E_FIXTURES_DIR ?= /tmp/xcover-e2e-fixtures
e2e-fixtures:
	mkdir -p $(E2E_FIXTURES_DIR)
	for m in $(current_dir)/e2e/testdata/*/go.mod; do \
		d=$$(dirname $$m); \
		s=$$(basename $$d); \
		(cd $$d && go build -buildvcs=false -o $(E2E_FIXTURES_DIR)/$$s .) || exit 1; \
	done

.PHONY: docs
docs:
	GOARCH=$(GOARCH) \
		go run docs/docs.go

.PHONY: $(PROGRAM)/bpf
$(PROGRAM)/bpf: $(OUTPUT) $(VMLINUXH)
	clang $(CFLAGS) -g -O2 -c -target bpf \
		-o $(OUTPUT)/trace.bpf.o bpf/trace.bpf.c

.PHONY: $(VMLINUXH)
$(VMLINUXH):
	@if [ ! -f bpf/$(VMLINUXH) ]; then \
		if [ ! -x "$(bpftool)" ]; then \
			echo "ERROR: could not find bpftool"; \
			exit 1; \
		fi; \
		if [ ! -f $(BTFFILE) ]; then \
			echo "ERROR: kernel does not seem to support BTF"; \
			exit 1; \
		fi; \
		echo "INFO: generating $(VMLINUXH) from $(BTFFILE)"; \
		$(bpftool) btf dump file $(BTFFILE) format c > bpf/$(VMLINUXH); \
	fi

$(OUTPUT):
	mkdir -p $(OUTPUT)

# container build

BUILD_IMAGE := ghcr.io/maxgio92/xcover-build@sha256:1916689894c78089f6a3babc5104b1d1b9e9ebe11a11a7f667193e7ccc61ab15
# The userspace image must carry the bpftime-libs prerequisites listed below.
BUILD_IMAGE_USERSPACE := ghcr.io/maxgio92/xcover-build@sha256:bf328845a9da21991a68d0af4939ab0de317cab7dfa32d9dc71e35cea0e25e51

define build-in-container
	docker run --rm \
		--user $(shell id -u):$(shell id -g) \
		-e GOCACHE=/work/.cache/go-build \
		-v /sys/kernel/btf:/sys/kernel/btf:ro \
		-v $(current_dir):/work:z \
		-w /work \
		$(1) \
		make $(2)
endef

.PHONY: xcover-container
xcover-container:
	$(call build-in-container,$(BUILD_IMAGE),xcover)

.PHONY: xcover-container-userspace
xcover-container-userspace:
	$(call build-in-container,$(BUILD_IMAGE_USERSPACE),xcover-userspace)

# bpftime userspace BPF runtime
#
# Build the bpftime shared libraries and copy them into the embed directory so
# that "go build" picks them up when compiling xcover with userspace BPF support.
#
# Prerequisites: cargo and rustc 1.101 or later (1.100 does not compile the
# pinned commit), a C compiler, bash, curl, tar with xz, and the libelf and
# zlib headers.

BPFTIME_GIT      := https://github.com/eunomia-bpf/bpftime.git
# Pinned to a master commit by full hash, because no tagged release (v0.9.0
# is the latest) carries what xcover depends on. The syscall server traps raw
# syscalls through seccomp user notification when BPFTIME_GO_SECCOMP is set:
# xcover loads BPF with a pure Go loader that issues raw syscalls and never
# calls libc, so libc symbol interposition alone does not see them. The
# runtime also keeps no lock file in /tmp. Pin a tagged release once one
# carries both.
BPFTIME_COMMIT   := a3f3b51d3847a09ac3748a26758183ae9f129446
BPFTIME_DIR      := bpftime-src
BPFTIME_TARGET   := $(BPFTIME_DIR)/target
BPFTIME_LIBS_DST := pkg/bpftime/libs

# SHA-256 of the Frida devkits bpftime's "deps" target downloads
# (tools/build/frida.sh), in sha256sum format, per architecture as the script
# names it. Both archives are listed, so everything the step leaves on disk
# is checked. Frida publishes no checksum or signature, so the digests are
# trust on first use; the frida-gum ones match the asset digests GitHub
# reports for release 17.27.6, which reports none for 16.1.2. Update them
# when a bpftime bump changes the versions.
FRIDA_DIR  := $(BPFTIME_DIR)/third_party/frida
FRIDA_ARCH := $(patsubst aarch64,arm64,$(shell uname -m))

define FRIDA_SHA256_x86_64
bc03338a2cd34fb33422174a0de1166ab6a108417c0815a7cee20fcf5b332722  frida-gum-devkit-17.27.6-linux-x86_64.tar.xz
45a7e47c4181662611ce89c2891e5327676aaaf9e53ee205ef98f8d58a312a00  frida-core-devkit-16.1.2-linux-x86_64.tar.xz
endef

define FRIDA_SHA256_arm64
ea0a2c7532cb7899f377ae54cd73d723b6d918f3357d9a2384e16c15ad1f1329  frida-gum-devkit-17.27.6-linux-arm64.tar.xz
38cfb73cf29c6a09918a86b342dc5eab59d311640ea2da5c5904f16cde9e1430  frida-core-devkit-16.1.2-linux-arm64.tar.xz
endef

.PHONY: bpftime-libs
bpftime-libs: export FRIDA_SHA256 = $(FRIDA_SHA256_$(FRIDA_ARCH))
bpftime-libs:
	@set -e; \
	if [ ! -d $(BPFTIME_DIR) ]; then \
		$(git) clone $(BPFTIME_GIT) $(BPFTIME_DIR); \
	fi; \
	if [ "$$($(git) -C $(BPFTIME_DIR) rev-parse HEAD)" != "$(BPFTIME_COMMIT)" ]; then \
		$(git) -C $(BPFTIME_DIR) cat-file -e "$(BPFTIME_COMMIT)^{commit}" 2>/dev/null || \
			$(git) -C $(BPFTIME_DIR) fetch origin; \
		$(git) -C $(BPFTIME_DIR) checkout $(BPFTIME_COMMIT); \
	fi; \
	$(git) -C $(BPFTIME_DIR) submodule update --init --recursive
	# Download the prebuilt Frida devkits, as bpftime's installation.md
	# prescribes. The target fetches frida-gum, which the agent links
	# against, and frida-core, which only the bpftime CLI links and xcover
	# does not build. The cargo build itself is
	# offline: the lockfile holds only packages of the bpftime tree.
	$(MAKE) -C $(BPFTIME_DIR) deps
	# The download is unverified and skipped for an archive already there,
	# so check every archive on each build.
	@if [ -z "$$FRIDA_SHA256" ]; then \
		echo "bpftime-libs: no pinned Frida digest for $(FRIDA_ARCH)" >&2; exit 1; \
	fi
	@printf '%s\n' "$$FRIDA_SHA256" | (cd ./$(FRIDA_DIR) && sha256sum -c -) || { \
		echo "bpftime-libs: a Frida devkit does not match its pinned digest; delete the file named above under $(FRIDA_DIR) and rerun" >&2; exit 1; }
	# Build only the two libraries xcover embeds, not the bpftime CLI. They
	# are byte for byte the ones the default workspace build produces.
	cd $(BPFTIME_DIR) && cargo build --release --locked --offline \
		--target-dir target \
		-p bpftime_syscall_server_rs -p bpftime_agent
	mkdir -p $(BPFTIME_LIBS_DST)
	cp $(BPFTIME_TARGET)/release/libbpftime-syscall-server.so \
		$(BPFTIME_LIBS_DST)/bpftime-syscall-server.so
	cp $(BPFTIME_TARGET)/release/libbpftime-agent.so \
		$(BPFTIME_LIBS_DST)/bpftime-agent.so
	@echo "bpftime libraries copied to $(BPFTIME_LIBS_DST)"

.PHONY: clean
clean: clean-bpftime
	rm -rf $(OUTPUT)

.PHONY: clean-bpftime
clean-bpftime:
	rm -rf $(BPFTIME_DIR)
	rm -f $(current_dir)/pkg/bpftime/libs/bpftime-syscall-server.so
	rm -f $(current_dir)/pkg/bpftime/libs/bpftime-agent.so
