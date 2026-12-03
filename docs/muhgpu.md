# muhgpu

A small, dependency-free GPU information tool with original Unicode art, in
the same spirit as [`muhcpu`](muhcpu.md). Facts come from sysfs
(`/sys/bus/pci/devices`) and, only in `--live` mode, from `nvidia-smi`.
Anything that cannot be established is reported as `unknown` rather than
guessed.

## Install

One command, Go 1.22 or newer:

```sh
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhgpu@latest
```

`~/.local/bin` must exist and be on your `PATH`. Without `GOBIN` the binary
lands in `$GOPATH/bin`. To build a checkout instead:

```sh
git clone https://github.com/apv022/muhutils.git
cd muhutils/muhgpu
CGO_ENABLED=0 go build -o ~/.local/bin/muhgpu .
```

The result is a static binary. No cgo, no third-party modules, no config
files, no network access. The only external command it ever runs is
`nvidia-smi`, and only with `--live` for an NVIDIA GPU that is not suspended.

## Usage

```text
muhgpu [flags]

      --live            read live sensors (nvidia-smi for NVIDIA)
      --no-color        disable ANSI color
      --json            emit machine-readable JSON instead of art
      --sysfs PATH      sysfs root (default /sys)
      --pci-ids PATH    pci.ids path (default /usr/share/hwdata/pci.ids)
  -h, --help            show this help
  -V, --version         show version
```

With no flags it prints the art next to the info block. Every display device
gets its own block. On narrow terminals the art and info are stacked, so
nothing is clipped. Colors use truecolor when `COLORTERM` says so, 256 colors
when `TERM` contains `256color`, and no color when stdout is not a TTY,
`NO_COLOR` is non-empty, or `--no-color` is passed. Alignment is computed
from visible width, so ANSI codes never shift a column.

## What it reports

- Name from `pci.ids`, falling back to the raw `vendor:device` ID
- Vendor, PCI ID, PCI bus address, driver, power state and runtime status
- PCIe current and maximum link speed and width, where sysfs exposes them
- For devices in a small built-in table: architecture, process node, compute
  units, shader units, memory type, bus width, maximum clock and theoretical
  peak FP32
- With `--live`: current clocks, temperature, VRAM use, power draw and
  utilization where the driver exposes them, plus small bars for temperature
  and VRAM

The built-in table covers the NVIDIA GeForce MX550 (`10de:1f9f`,
`10de:1fa0`), AMD Radeon RX 7900 XTX, RX 6700 XT and 680M, and a set of Intel
Alder Lake-P and Alder Lake-S integrated graphics. Each entry has a source
comment in `main.go`. Anything not in the table reports `unknown` for those
specs rather than guessing.

Peak FP32 is `shader units × 2 FLOP × maximum clock`, using the usual vendor
counts (CUDA cores, stream processors, 8 ALUs per Intel EU). It is only
computed when both the shader count and clock are known, and it is a
theoretical ceiling, not a benchmark.

Example, trimmed:

```text
TU117M [GeForce MX550]
Vendor:        NVIDIA
PCI ID:        10de:1f9f
Bus:           0000:01:00.0
Driver:        nvidia
Power:         D0 (active)
PCIe:          8.0 GT/s x8 (max 16.0 GT/s x16)
Architecture:  Turing
Process:       12 nm
Compute units: 16 SM
Shader units:  1024
Memory:        4.0 GiB GDDR6
Bus width:     64 bit
Max clock:     1320 MHz
Peak FP32:     2.70 TFLOP/s
GPU clock:     1320 MHz
Memory clock:  6001 MHz
Temperature:   [██████░░░░] 55.0 °C
VRAM:          [███░░░░░░░] 1.0 GiB / 4.0 GiB
Power draw:    25.0 W
Utilization:   7%
```

## Suspended GPUs

`muhgpu` reads `power/runtime_status` before anything that could touch the
device. While a GPU is suspended or suspending, it does not read PCIe link
state, hwmon, clocks or VRAM, and it never runs `nvidia-smi` for that GPU.
Static facts from the built-in table are still shown. `--live` says the live
read was skipped instead of pretending the data is current.

This matters on hybrid laptops, where the discrete GPU is usually runtime
suspended until something needs it. Running an information tool should not be
what wakes it.

## Live data sources

- **NVIDIA**: `nvidia-smi` with `-i <bus id>`, querying VRAM, temperature,
  graphics and memory clocks, power draw and utilization. It is only called
  for NVIDIA GPUs that sysfs reports as active.
- **AMD**: hwmon (`temp1_input`, `power1_average`/`power1_input`,
  `freq1_input`, `freq2_input`), `mem_info_vram_total`/`mem_info_vram_used`,
  `pp_dpm_sclk`/`pp_dpm_mclk` as a fallback, and `gpu_busy_percent`.
- **Intel**: hwmon temperature and power, plus current frequency from the
  i915 paths (`gt_cur_freq_mhz`, `gt/gt0/rps_cur_freq_mhz`) and the xe paths
  (`tile0/gt0/freq0/cur_freq`).

Missing files, unreadable attributes and missing tools are ignored. A metric
that cannot be read simply does not appear.

## JSON

`--json` prints an object with a `gpus` array and no art or color. Strings
that could not be resolved are the literal `"unknown"`; numbers that are not
available are `null` or omitted in `live`. Live data is under `live`, with
`suspended` and `runtime_status` at the top level so scripts can avoid
treating stale or skipped values as current.

## Scope

Linux only. The spec table is deliberately short; it is not a GPU database.
`--live` is read-only and best-effort. Overclocking, fan control, process
listing, benchmarking and vendor runtime APIs (CUDA, ROCm/HSA, oneAPI) are out
of scope.

## Differences from gpufetch

`muhgpu` trades gpufetch's vendor runtime backends for a small static binary
that reads sysfs. In particular it does not cover:

- CUDA, HSA/ROCm or Intel runtime backends, the extra CUDA helper binary, or
  build-time backend selection and the optional `pciutils` path
- the GPU chip/processor code (e.g. `TU117`, `Navi 22`) as its own field, and
  NVIDIA CUDA compute capability
- separate SM and cores-per-SM counts (muhgpu shows one compute-unit count)
- NVIDIA tensor-core count and tensor/MMA peak performance
- L2 cache size
- a static memory clock (muhgpu only shows memory clock in `--live` when the
  driver exposes it)
- AMD matrix cores, XCD count and LDS size
- Intel graphics tier and slice/subslice topology
- the whole-chip architecture/process/topology database; muhgpu only has the
  short sourced table above
- `--color` custom palettes, `--gpu` selection, `--list-gpus`,
  `--logo-long`, `--logo-short` and `--verbose`
- automatic long/short logo selection, short field labels on cramped
  terminals, and Windows/legacy art styles
