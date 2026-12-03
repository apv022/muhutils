# muhcpu

A small, dependency-free CPU information tool with original Unicode art. All
facts come from `/proc/cpuinfo` and `/sys/devices/system/cpu`; anything that
cannot be established from those files is reported as `unknown` rather than
guessed.

## Install

One command, Go 1.22 or newer:

```sh
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhcpu@latest
```

`~/.local/bin` must exist and be on your `PATH`. Without `GOBIN` the binary
lands in `$GOPATH/bin`. To build a checkout instead:

```sh
git clone https://github.com/apv022/muhutils.git
cd muhutils/muhcpu
CGO_ENABLED=0 go build -o ~/.local/bin/muhcpu .
```

The result is a static binary. No cgo, no external commands, no config files,
no network access.

## Usage

```text
muhcpu [options]

  --no-color   disable ANSI colors
  --json       emit structured JSON (no art, no colors)
  --sysfs      prefer /sys/devices/system/cpu
  --cpuinfo    prefer /proc/cpuinfo
  --verbose    show detection details and raw values
  -h, --help   show this help
```

With no flags it prints the art next to the info block. On narrow terminals
the two blocks are stacked, so nothing is clipped. Colors use truecolor when
`COLORTERM` says so, 256 colors when `TERM` contains `256color`, and no color
at all when stdout is not a TTY, `NO_COLOR` is set, or `--no-color` is passed.
Alignment is computed from visible width, so ANSI codes never shift a column.

## What it reports

- Name, vendor, microarchitecture and process node (from a small, sourced
  family/model table — unknown combinations stay `unknown`)
- Sockets, cores and threads, deduplicated from topology IDs
- Hybrid CPUs as separate P-core and E-core blocks, each with core/thread
  counts, maximum frequency and its own L1i/L1d/L2 caches, plus the shared L3
- L1i, L1d, L2 and L3 as per-instance sizes and counts, with shared caches
  deduplicated by `shared_cpu_list` so SMT siblings and shared L3 are not
  counted twice
- SIMD and FMA features from the kernel feature flags
- Theoretical peak FP32 and FP64 FLOP/s. The formula and its assumptions are
  documented in `main.go`: cores × max frequency × vector lanes × ops per lane
  × FMA units, summed over core groups. It is a theoretical ceiling, not a
  benchmark result; a group with no known frequency makes the peak `unknown`.

Example, trimmed:

```text
Name             : 12th Gen Intel Core i7-12800H
Vendor           : Intel
Microarchitecture: Alder Lake
Process node     : Intel 7 (10 nm ESF)
Sockets          : 1
Cores            : 14
Threads          : 20
Golden Cove      : 6 cores / 12 threads, up to 4.80 GHz
Gracemont        : 8 cores / 8 threads, up to 3.70 GHz
L1d              : 48 KiB ×6, 32 KiB ×8
L1i              : 32 KiB ×6, 64 KiB ×8
L2               : 1.25 MiB ×6, 2 MiB ×2
L3               : 24 MiB ×1
FMA              : FMA3
Peak FP32        : 1.40 TFLOP/s (theoretical)
```

`--verbose` adds raw family/model/stepping, the files read, cache line sizes,
the peak model inputs, the full flag list and notes such as how the P/E split
was determined (SMT sibling count in `/sys` topology).

`--json` returns the same facts as a structured object with `core_groups`,
`caches` (per instance, instance count and total), `simd`, `fma`, peak figures
and sources. Unknown numbers are the string `"unknown"`.

## Accuracy

The microarchitecture table is deliberately short: Alder Lake, Raptor Lake,
Zen 4, and ARM Neoverse N1/N2/V1. Sources are cited in comments in `main.go`.
Everything else reports `unknown` for microarchitecture and process node.
Maximum frequency comes from `cpufreq/cpuinfo_max_freq` and is a per-core bin,
so a hybrid group can show a higher "up to" figure than the base clock.

## Scope

Linux on x86_64 and ARM64 only. There is no CPUID instruction, so details that
exist only in CPUID leaves are not available. Other operating systems, other
architectures, GPU info, TLB details and interactive/display modes are out of
scope; `--json` and the five flags above are the whole interface.
