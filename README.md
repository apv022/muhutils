# muhutils

A bunch of vibecoded command-line utilities for Linux.

Small, single-purpose tools that do one thing well and get out of the way. Most
are one Go file, standard library only, and build to a single static binary you
can drop in `~/.local/bin` and forget about. No config frameworks, no plugin
systems, no background daemons, no phone-home.

## The tools

| Tool | What it is | Status |
|---|---|---|
| [muhcpu](docs/muhcpu.md) | CPU info tool with original art. Facts from `/proc/cpuinfo` and `/sys`, nothing guessed. | available |
| [muhgpu](docs/muhgpu.md) | GPU info tool with original art. Reads sysfs, and `nvidia-smi` only with `--live`. | available |
| [muhbat](docs/muhbat.md) | Battery status and health. Reads `/sys/class/power_supply`, nothing guessed. | available |

More utils get added as they're made. If it runs in a terminal and scratches an
itch, it probably belongs here.

## Install

Install a tool with one command (Go 1.22 or newer):

```sh
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhcpu@latest
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhgpu@latest
GOBIN=~/.local/bin go install github.com/apv022/muhutils/muhbat@latest
```

Make sure `~/.local/bin` exists and is on your `PATH`. Without `GOBIN`, Go puts
the binary in `$GOPATH/bin` (usually `~/go/bin`).

Each tool is built on its own — there is no combined install step. You can also
build from a checkout:

```sh
git clone https://github.com/apv022/muhutils.git
cd muhutils/muhcpu && CGO_ENABLED=0 go build -o ~/.local/bin/muhcpu .
cd ../muhgpu     && CGO_ENABLED=0 go build -o ~/.local/bin/muhgpu .
cd ../muhbat     && CGO_ENABLED=0 go build -o ~/.local/bin/muhbat .
```

Binaries are static, so they work on any Linux box with a compatible CPU.

## How these are made

See [docs/conventions.md](docs/conventions.md) for the rules the tools follow:
one file, standard library only, static binary, `unknown` instead of guesses.

## Docs

- [Docs index](docs/README.md)
- [Conventions](docs/conventions.md)
- [muhcpu](docs/muhcpu.md)
- [muhgpu](docs/muhgpu.md)
- [muhbat](docs/muhbat.md)

## License

Do what u want. See [LICENSE](LICENSE).
