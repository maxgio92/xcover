---
marp: true
theme: default
paginate: true
html: true
style: |
  section {
    background: #ffffff;
    color: #1a1a1a;
    font-family: system-ui, -apple-system, BlinkMacSystemFont, sans-serif;
    font-size: 1.35rem;
    padding: 56px 80px;
  }

  /* Section break slides */
  section.break {
    background: #0d1117;
    color: #ffffff;
    text-align: center;
    justify-content: center;
    align-items: center;
    display: flex;
    flex-direction: column;
  }
  section.break h1 {
    font-size: 3rem;
    color: #ffffff;
    border: none;
  }
  section.break p {
    color: #8b949e;
    font-size: 1.1rem;
    margin-top: 0.4em;
  }

  /* Title slide */
  section.title {
    justify-content: flex-end;
    padding-bottom: 80px;
  }
  section.title h1 {
    font-size: 2.6rem;
    line-height: 1.2;
    border: none;
    margin-bottom: 0.3em;
  }
  section.title p {
    color: #555;
    font-size: 1rem;
  }

  /* Statement slides */
  section.statement {
    justify-content: center;
    align-items: flex-start;
  }
  section.statement h1 {
    border: none;
    font-size: 2.4rem;
    line-height: 1.3;
    color: #1a1a1a;
  }

  /* Regular slides */
  h1 {
    font-size: 1.8rem;
    color: #1a1a1a;
    border-bottom: 2px solid #e8e8e8;
    padding-bottom: 0.3em;
    margin-bottom: 0.6em;
  }
  h2 {
    font-size: 1.4rem;
    color: #444;
  }
  ul {
    margin-top: 0.4em;
    padding-left: 1.4em;
  }
  li {
    margin: 0.45em 0;
    line-height: 1.5;
  }
  strong {
    color: #1a1a1a;
  }
  blockquote {
    border-left: 3px solid #d0d0d0;
    padding-left: 1em;
    color: #444;
    margin: 0.8em 0;
    font-style: italic;
  }
  table {
    font-size: 0.9em;
    width: 100%;
    border-collapse: collapse;
  }
  th {
    background: #f6f6f6;
    border-bottom: 2px solid #ddd;
    padding: 0.5em 0.8em;
    text-align: left;
  }
  td {
    padding: 0.45em 0.8em;
    border-bottom: 1px solid #eee;
  }

  /* Code blocks - gruvbox dark */
  pre {
    background: #282828;
    border-radius: 8px;
    padding: 1em 1.2em;
    margin: 0.6em 0;
    overflow: hidden;
    /* Theme ships light-palette syntax colors; remap them to the
       gruvbox dark palette so tokens are readable on the dark background. */
    --color-prettylights-syntax-comment: #928374;
    --color-prettylights-syntax-constant: #d3869b;
    --color-prettylights-syntax-entity: #fabd2f;
    --color-prettylights-syntax-entity-tag: #8ec07c;
    --color-prettylights-syntax-keyword: #fb4934;
    --color-prettylights-syntax-string: #b8bb26;
    --color-prettylights-syntax-string-regexp: #8ec07c;
    --color-prettylights-syntax-variable: #fe8019;
    --color-prettylights-syntax-storage-modifier-import: #ebdbb2;
    --color-prettylights-syntax-constant-other-reference-link: #b8bb26;
    --color-prettylights-syntax-markup-heading: #83a598;
    --color-prettylights-syntax-markup-list: #fabd2f;
    --color-prettylights-syntax-markup-bold: #fbf1c7;
    --color-prettylights-syntax-markup-italic: #fbf1c7;
    --color-prettylights-syntax-markup-inserted-text: #b8bb26;
    --color-prettylights-syntax-markup-inserted-bg: #32361a;
    --color-prettylights-syntax-markup-deleted-text: #fb4934;
    --color-prettylights-syntax-markup-deleted-bg: #3c1f1e;
  }
  pre code {
    color: #ebdbb2;
    font-size: 0.78em;
    line-height: 1.6;
    background: none;
    padding: 0;
    border-radius: 0;
  }
  code {
    background: #f0f0f0;
    padding: 0.1em 0.35em;
    border-radius: 4px;
    font-size: 0.85em;
  }

  /* Page number */
  section::after {
    font-size: 0.6rem;
    color: #bbb;
    content: attr(data-marpit-pagination) ' / ' attr(data-marpit-pagination-total);
  }
---

<!-- _class: title -->

# Stripped, Covered, Shipped:<br>Test Profiling for Linux Packages

Massimiliano Giovagnoli · Chainguard · FOSDEM 2027, eBPF devroom

`@maxgio92` · `github.com/maxgio92/xcover`

<!--
0:20. I work at Chainguard on the build and test pipeline of a Linux distribution.
This talk is about measuring what package tests run, on the binary we ship.
-->

---

# Coverage needs a second build

```
package-foo/
  package-foo-1.0.0.apk                ← what we ship
  package-foo-1.0.0-instrumented.apk   ← what coverage measures
```

- `go build -cover`, `gcc --coverage`, `clang -fprofile-instr-generate`: one tool per language
- A distribution has **thousands of packages**: Go, C, C++, Rust
- Two builds per package double build time and storage
- The measured binary differs from the shipped one, which is often **stripped**

> Can we measure the binary we already built?

<!--
1:30. Every coverage tool injects counters at compile time, so it needs its own build.
For one project that is fine. For a distribution it means a second build of everything, and a different tool for each language.
And the result describes a binary we do not ship.
-->

---

# Probe every function of the shipped ELF

```
 xcover                                  any process that runs the binary
 ───────                                 ────────────────────────────────
 1. read the ELF, list function offsets        foo()   bar()   baz()
 2. load one BPF program                         ▲       ▲       ▲
 3. attach it to every offset  ────────────────  uprobe_multi links
 4. read first hits from a ring buffer           (cookie = function id)
 5. on stop: functions seen / functions probed
```

- **One program**, attached through `uprobe_multi` links (Linux 6.6)
- The **attach cookie** tells the program which function fired
- Probes bind to the **inode**: every current and future process is traced
- Output: the functions that ran, and their ratio. Function level, entry only

<!--
2:00. No build change and no change to the test command.
uprobe_multi is what makes tens of thousands of probes practical: one link carries an array of offsets and cookies.
Attaching 1000 perf-event uprobes takes over a minute; uprobe_multi takes about two seconds.
The report says which functions ran at least once. It does not count calls and it sees no lines or branches.
-->

---

# The BPF program

```c
SEC("uprobe/handle_user_function")
int handle_user_function(struct pt_regs *ctx) {
	__u64 cookie = bpf_get_attach_cookie(ctx);
	u8 seen = 1;

	if (bpf_map_lookup_elem(&seen_funcs, &cookie))
		return 0;                          /* hit: already reported */

	struct event_t *event = bpf_ringbuf_reserve(&events, sizeof(*event), 0);
	if (!event) {
		count_drop();                      /* ring buffer full */
		return 0;
	}
	if (bpf_map_update_elem(&seen_funcs, &cookie, &seen, BPF_ANY) < 0) {
		count_drop();                      /* map full */
		bpf_ringbuf_discard(event, 0);
		return 0;
	}
	event->cookie = cookie;
	bpf_ringbuf_submit(event, 0);          /* miss: first call */
	return 0;
}
```

<!--
1:30. Two paths. A hit is one hash lookup and a return. A miss reserves a record, marks the function and submits.
The mark comes after the reserve, so a full ring buffer does not hide a function for the rest of the run.
A drops counter tells the user when the report undercounts.
Keep the names hit and miss in mind, the benchmark uses them.
-->

---

# Finding the functions

| Binary | Source | Names |
|---|---|---|
| Not stripped | `.symtab` | Real, demangled for C++ and Rust |
| Stripped Go | `.gopclntab` | Real. The Go runtime needs the table, so `strip` keeps it |
| Stripped, with a debug file | `.symtab` of the debug file, matched by build-id | Real |
| Stripped, anything else | **Recovery** | `func_0x<offset>` |

- A probe needs only an **offset**. Names are for the report
- `strip` removes the table of contents. The code stays where it was

<!--
1:00. The first three rows are lookups. The last row is the interesting one.
-->

---

# resurgo: functions without symbols

```
stripped ELF
   ├── .eh_frame FDEs ────────▶ function ranges      (deterministic)
   ├── prologue patterns ─────▶ entry candidates     (heuristic)
   ├── call-site targets ─────▶ entry candidates     (heuristic)
   └── alignment boundaries ──▶ entry candidates     (heuristic)
                  │
                  ▼
        cross-validate ──▶ entry offsets ──▶ uprobes
```

- `.eh_frame` survives `strip`: the unwinder needs it at run time
- FDEs cover **99.87%** of function starts in 1,352 x86-64 binaries [1]
- They also split non-contiguous functions into false starts [1]. Disassembly filters those
- Demo binary: <!-- TODO(measure): re-run on a real package --> 1791 of 1842 functions recovered

`github.com/maxgio92/resurgo`

> [1] Pang et al., "Towards Optimal Use of Exception Handling Information for Function Detection", 2021

<!--
2:00. resurgo is a library I wrote for this.
The unwind data gives a range for almost every function, because C++ exceptions and stack unwinding need it.
What it misses is mostly hand-written assembly. What it adds are cold parts of functions that the compiler moved away.
A probe on a false start is harmless for safety, since uprobes can sit on any instruction boundary, but it inflates the denominator.
-->

---

<!-- _class: break -->

# Demo

A stripped C binary, recovered and profiled

<!--
1:30. Recorded with asciinema from demo/stripped.
Show: file and nm on the binary (no symbols), xcover run --detach, xcover wait, the test commands, xcover stop, jq on the report.
Point at the log line that says recovery was used and at the func_0x names.
-->

---

# What does a probed call cost?

```
call ─▶ int3 ─▶ trap to kernel ─▶ BPF program ─▶ return to user ─▶ function body
```

| Scenario | What runs |
|---|---|
| **Baseline** | No probes |
| **Idle** | Probes attached to functions that never run |
| **Hit** | One probed function, called in a loop: hash lookup, return |
| **Miss** | N probed functions, each called once: reserve, insert, submit |

<!-- TODO(bench): fill from the fresh run -->
Setup: `TODO` CPU, bare metal · Linux `TODO` · mitigations `TODO` · N=`TODO` probes · `TODO` rounds, benchstat

<!--
1:30. The cost is fixed per call and does not depend on the function body.
The target times its own call loop, so process start and attach time are outside the number.
Say the hardware out loud. Absolute numbers move a lot between machines and under virtualisation; the ratios are the message.
-->

---

# Kernel uprobes: the numbers

<!-- TODO(bench): replace every TODO below with the fresh run on current main -->

| Scenario | Time per call | Against baseline |
|---|---|---|
| **Baseline** | `TODO` ns | |
| **Idle** | `TODO` ns | |
| **Hit** | `TODO` ns | `TODO`x |
| **Miss** | `TODO` ns | `TODO`x |

- A hit costs about **a thousand plain calls**
- The cost scales with **call frequency**, not with the number of probes
- Fine for a functional test run. Wrong tool for a latency benchmark

<!--
1:30. OpenSouthCode figures for reference, Ryzen 7 7840U, N=100: baseline 1.17 ns, idle 1.99 ns, hit 1230 ns, miss 2911 ns.
The kernel selftest reports about 320 ns for an entry probe on a push instruction on its hardware. If asked why ours is higher: different CPU, mitigations, and our program does a hash lookup.
A sub-second command with 15k probed functions can take close to a minute.
-->

---

# Will the kernel fix this?

| Kernel | Change | Helps a function-entry probe? |
|---|---|---|
| 6.11 | `uretprobe` syscall, x86-64 | No. Return probes only |
| 6.12 to 6.14 | Lockless uprobe lookup, no `mmap_lock` | Scales across CPUs. Same cost per hit |
| 6.18 | **Optimized uprobes**: `nop5` becomes a `call` to a trampoline, about 2x | Only on a nop site, such as USDT (`nop10` since 7.3) |
| RFC, 2025 | Optimize the `push %rbp` prologue | Not merged |
| arm64, 6.13 | `nop` is simulated | `stp x29, x30` at entry still single-steps |

> "This approach won't speed up all uprobes as it's limited to using nop5 as original instruction."

An arbitrary function entry stays on `int3`.

<!--
1:30. This is the question I expect, so I answer it first.
The optimized path needs five, now ten, bytes of nop to overwrite with a call. A shipped binary has no nops at function entry.
In the selftest table the push probe is about 3.1 million per second before and after the change.
Credit: Jiri Olsa's uprobe work, presented in this room in 2025 and at Plumbers 2025.
-->

---

# bpftime: run the program in the tracee

```
 xcover + syscall server                    tracee + agent (LD_PRELOAD)
 ───────────────────────                    ───────────────────────────
 bpf() calls intercepted                    reads programs and maps
 programs, maps, links  ──▶  shared memory  ──▶  JIT-compiles the program
                                                 patches each function entry
                                                 to jump to it
```

- Same BPF object, same loader code, no kernel involved
- A probed call becomes a **jump inside the process**: no trap
- No `CAP_BPF`, no root
- Maps live in shared memory, so xcover reads the ring buffer as before

`github.com/eunomia-bpf/bpftime`

<!--
1:30. bpftime is a userspace eBPF runtime. Its syscall server stands in for the kernel on the loader side.
Its agent lives in the tracee, compiles the program and hooks the function entries.
xcover embeds both libraries and loads the server into itself.
-->

---

# Kernel against userspace

<!-- TODO(bench): replace every TODO below with the fresh run, both modes on the same host -->

| Scenario | Kernel | bpftime | Change |
|---|---|---|---|
| **Baseline** | `TODO` ns | `TODO` ns | ~ |
| **Hit** | `TODO` ns | `TODO` ns | **-`TODO`%** |
| **Miss** | `TODO` ns | `TODO` ns | **-`TODO`%** |

- The trap is gone. What remains is the hook, the JIT-compiled program and the hash lookup
- Each traced process pays a one-time cost to map the segment and patch the entries

<!--
1:30. OpenSouthCode figures for reference, same laptop, older bpftime: hit 1230 to 426 ns (-65%), miss 2911 to 1084 ns (-63%).
The abstract says about 65%. State the fresh figure and say which bpftime commit and which JIT it ran.
The per-process cost matters for tests that start many short processes.
-->

---

# What it took to run there

- **No `uprobe_multi`** in bpftime: xcover falls back to one perf-event uprobe per function, so attach is slower
- **A pure Go loader makes raw syscalls.** xcover loads BPF with gobpfgo, with no libc to interpose, so bpftime catches `bpf()` through **seccomp user notification**
- **Probe count limits.** bpftime's new default hook engine dropped every probe past 1024 per process, without an error. We reported it, and the hook library now allows 16,384. xcover uses the Frida engine, which has no cap
- **Same BPF object in both modes.** The only changes were in the loader

<!--
1:30. These are the things that were not in any README.
The first one is why the userspace mode attaches in seconds, not instantly.
The second is the price of dropping cgo from the loader: LD_PRELOAD hooks libc wrappers, and a Go binary does not call them.
The third matters for coverage more than for any other use: a tracer that loses probes silently reports wrong coverage.
-->

---

# Limits

**The approach**
- **Inlined functions never fire**, and still count as not covered
- Function entry only: no lines, no branches, no call counts
- The probe **stays attached after the first hit**: a link cannot drop one offset, so every later call pays
- Recovery on stripped binaries gives offsets, not names

**Userspace mode**
- Dynamically linked **glibc** programs only: no static binaries, no musl
- The tracee must **start after the profiler**, with `LD_PRELOAD` set
- Profiler and tracee run as the same user

<!--
1:30. The first group is inherent to probing function entries. The second belongs to the preload model.
Static Go binaries are the common case that userspace mode cannot trace, and they are exactly the ones the kernel mode handles best.
If someone has an idea for detaching a single offset from a uprobe_multi link, I want to hear it.
-->

---

# Wrapping up

- The shipped binary can be its own coverage build: **one BPF program on every function entry**
- Stripped binaries still say where functions start, in `.gopclntab` and `.eh_frame`
- A kernel uprobe costs about a thousand plain calls. A userspace runtime removes the trap, and brings its own limits

<div style="display:flex; gap:64px; justify-content:center; align-items:flex-start; margin-top:24px;">
  <figure style="margin:0; text-align:center;">
    <img src="github-qr.png" width="150" />
    <figcaption style="color:#555; font-size:0.9rem; margin-top:8px;">github.com/maxgio92/xcover</figcaption>
  </figure>
  <figure style="margin:0; text-align:center;">
    <img src="linkedin-qr.png" width="150" />
    <figcaption style="color:#555; font-size:0.9rem; margin-top:8px;">linkedin.com/in/maxgio</figcaption>
  </figure>
</div>

`github.com/maxgio92/resurgo` · `@maxgio92`

<!--
0:40. Three sentences, then questions.
-->

---

<!-- _class: break -->

# Backup

---

# Backup: raw benchmark numbers

<!-- TODO(bench): paste the benchstat tables of the fresh run -->

| Scenario | Kernel | bpftime |
|---|---|---|
| Baseline | `TODO` | `TODO` |
| Idle | `TODO` | `TODO` |
| Hit | `TODO` | `TODO` |
| Miss | `TODO` | `TODO` |

Method: the target times its own call loop and prints ns per call · interleaved rounds · benchstat

`benchmark/` in the repository reproduces it: `make -C benchmark bench-kernel bench-userspace`

---

# Backup: other ways to get coverage

| Tool | How | Rebuild | Stripped binaries |
|---|---|---|---|
| `go build -cover`, gcov, LLVM | Compile-time counters | Yes | No |
| funkoverage | `uprobe_multi`, symbols from `.symtab` or DWARF | No | No |
| DynamoRIO drcov | Dynamic binary instrumentation, basic blocks | No | Yes |
| Intel PT | Hardware trace, decoded offline | No | Yes, Intel only |
| **xcover** | `uprobe_multi` or bpftime, function entry | No | Yes |

---

# Backup: the `uprobe_multi` PID filter

- `--pid` traces one process through the link's PID filter
- Kernels 6.6.0 to 6.6.34 and 6.9.0 to 6.9.4 matched the **thread**, not the thread group
- Fixed in 6.6.35 and 6.9.5. A second fix for `CLONE_VM` processes is in 6.12
- xcover detects the broken filter and warns

---

# Backup: the workflow

```sh
# Start the profiler and wait until every probe is attached
sudo xcover run --path ./myapp --detach
sudo xcover wait

# Run the tests. Nothing changes here
./myapp foo
./myapp bar

# Stop and read the report
sudo xcover stop
jq '.cov_by_func' xcover-report.json
```

- `--include`, `--exclude` and `--scope project` narrow the probe set
- `xcover merge` combines reports from several runs of the same binary
