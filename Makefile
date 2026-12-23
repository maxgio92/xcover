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

BUILD_IMAGE := ghcr.io/maxgio92/xcover-build@sha256:731f2ca9a5262a9239ad089acd8ece7ffaa3d5f7cfe44a328192c4233f86864f
BUILD_IMAGE_USERSPACE := ghcr.io/maxgio92/xcover-build@sha256:c97795774ad0aa3d9208734bf0b1740a268202c190bffc67fb53a5955b2a269b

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
# Prerequisites: cmake >= 3.16, a C++17 compiler, libelf, zlib, LLVM 18,
# boost.

BPFTIME_GIT      := https://github.com/eunomia-bpf/bpftime.git
# Pinned to a master commit whose syscall server traps raw syscalls through
# seccomp user notification when BPFTIME_GO_SECCOMP is set. xcover loads BPF
# with a pure Go loader that issues raw syscalls and never calls libc, so
# libc symbol interposition alone does not see them. No tagged release carries
# that path (v0.9.0 is the latest tag). The commit also contains the fixes
# xcover depends on: handler fd bounds checks (#671), link close cascading to
# the perf event slot (#672) and the bpftool submodule bump for GCC 14 and
# 6.15+ BTF builds (#673). Pin a tagged release once one carries the seccomp
# path.
BPFTIME_COMMIT   := 96a5860fdbc95992cf6250b763e034f6eb7f9efc
BPFTIME_DIR      := bpftime-src
BPFTIME_BUILD    := $(BPFTIME_DIR)/build
BPFTIME_LIBS_DST := pkg/bpftime/libs
# LLVM 18 is the version compatible with bpftime's LLVM JIT. LLVM18_PREFIX
# from the environment or the command line wins. Otherwise prefer a
# brew-installed llvm@18, then the distribution prefix /usr/lib/llvm-18.
# "brew --prefix" prints a path even for a formula that is not installed,
# hence the wildcard existence check. If neither exists, LLVM18_PREFIX is
# empty and the cmake flag below is omitted, falling back to whatever cmake
# finds.
ifndef LLVM18_PREFIX
LLVM18_PREFIX    := $(firstword \
	$(wildcard $(shell brew --prefix llvm@18 2>/dev/null)) \
	$(wildcard /usr/lib/llvm-18))
endif

.PHONY: bpftime-libs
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
	# Build with the system compiler. -include cstdint works around LLVM 18
	# headers missing it under newer libstdc++; -include sys/syscall.h works
	# around bpftime relying on transitive __NR_bpf exposure dropped by newer
	# glibc. Both are no-ops on older toolchains.
	cmake -B $(BPFTIME_BUILD) -S $(BPFTIME_DIR) \
		-DCMAKE_BUILD_TYPE=Release \
		-DBPFTIME_UBPF_JIT=ON \
		-DBPFTIME_LLVM_JIT=ON \
		-DCMAKE_EXE_LINKER_FLAGS=-no-pie \
		-DCMAKE_CXX_FLAGS="-include cstdint -include sys/syscall.h" \
		$(if $(LLVM18_PREFIX),-DLLVM_DIR=$(LLVM18_PREFIX)/lib/cmake/llvm)
	# Build only the two runtime libraries xcover embeds. This skips the
	# bpftime-vm CLI, whose vendored libbpf does not compile under GCC 14+.
	# Prepend the LLVM 18 libdir (llvm-config's when LLVM18_PREFIX is empty) so
	# bpftool can resolve libLLVM.so at skel.h generation time. An empty
	# LD_LIBRARY_PATH entry means the current directory, so none is emitted.
	@set -e; \
	llvm_libdir="$(if $(LLVM18_PREFIX),$(LLVM18_PREFIX)/lib,$$(llvm-config --libdir 2>/dev/null || true))"; \
	export LD_LIBRARY_PATH="$$llvm_libdir$${llvm_libdir:+$${LD_LIBRARY_PATH:+:}}$$LD_LIBRARY_PATH"; \
	cmake --build $(BPFTIME_BUILD) --parallel \
		--target bpftime-syscall-server bpftime-agent
	mkdir -p $(BPFTIME_LIBS_DST)
	cp $(BPFTIME_BUILD)/runtime/syscall-server/libbpftime-syscall-server.so \
		$(BPFTIME_LIBS_DST)/bpftime-syscall-server.so
	cp $(BPFTIME_BUILD)/runtime/agent/libbpftime-agent.so \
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
