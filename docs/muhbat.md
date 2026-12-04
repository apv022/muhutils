# muhbat

A small, dependency-free battery status and health tool, in the same spirit as
[`muhcpu`](muhcpu.md) and [`muhgpu`](muhgpu.md). Every fact is read from
`/sys/class/power_supply`. Anything that cannot be established is reported as
`unknown` rather than guessed.

## Install

One command, Go 1.22 or newer:

```sh
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhbat@latest
```

`~/.local/bin` must exist and be on your `PATH`. Without `GOBIN` the binary
lands in `$GOPATH/bin`. To build a checkout instead:

```sh
git clone https://github.com/apv022/muhutils.git
cd muhutils/muhbat
CGO_ENABLED=0 go build -o ~/.local/bin/muhbat .
```

The result is a static binary. No cgo, no third-party modules, no external
commands, no network access. It is read-only.

## Usage

```text
muhbat [flags]

      --no-color      disable ANSI colors
      --json          emit JSON
      --sysfs PATH    path to a power_supply directory or a sysfs root
  -h, --help          show this help
  -V, --version       show version
```

Colors are disabled when stdout is not a TTY, `NO_COLOR` is set, or
`--no-color` is passed. `--json` prints machine-readable output; strings that
could not be resolved are the literal `"unknown"`.

## Scope

Linux only. Reads sysfs, never writes it: no charge thresholds, no calibration.
