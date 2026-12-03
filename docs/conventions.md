# Conventions

The tools in muhutils follow the same rules. They are what "vibecoded" means
here: small, self-contained, and done in one sitting.

- **One file, standard library only.** No frameworks, no third-party modules,
  no `go.mod` where a single file will do.
- **One static binary.** `CGO_ENABLED=0 go build -o ~/.local/bin/<tool> .`
  produces something you can copy to any Linux box.
- **No guesses.** Facts come from `/proc` and `/sys`, or from the tool's own
  logic. If something can't be established, report `unknown`.
- **No phone-home.** No telemetry, no update checks, no accounts, no network
  calls unless the tool's whole point is the network.
- **Linux first.** These are tools for the author's own machines.
