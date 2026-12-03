# muhutils

A bunch of vibecoded command-line utilities for Linux.

Small, single-purpose tools that do one thing well and get out of the way. Most
are one Go file, standard library only, and build to a single static binary you
can drop in `~/.local/bin` and forget about. No config frameworks, no plugin
systems, no background daemons, no phone-home.

## The tools

| Tool | What it is | Status |
|---|---|---|
| [muhcpu](docs/muhcpu.md) | CPU info tool with original art. Facts from `/proc/cpuinfo` and `/sys`, nothing guessed. | building |
| [muhgpu](docs/muhgpu.md) | GPU info tool, in the same spirit as `muhcpu`. | building |

More utils get added as they're made. If it runs in a terminal and scratches an
itch, it probably belongs here.

## Install

Each tool is built on its own — there is no combined install step. Clone the
repo, build the tool you want, put the binary somewhere on your `PATH`:

```sh
git clone https://github.com/apv022/muhutils.git
cd muhutils/muhcpu                      # or whatever tool
CGO_ENABLED=0 go build -o ~/.local/bin/muhcpu .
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

## License

Do what u want. See [LICENSE](LICENSE).
