# muhcpu

A small, dependency-free CPU information tool with original art.

All facts come from `/proc/cpuinfo` and `/sys/devices/system/cpu`. Anything that
cannot be established from those files is reported as `unknown` rather than
guessed.

```sh
CGO_ENABLED=0 go build -o ~/.local/bin/muhcpu .
muhcpu
```

Status: being built. This page will grow with the tool.
