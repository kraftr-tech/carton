# scripts

## Overview
Provides the executable helper script(s) bundled with the `hello-carton` sample skill (`examples/skills/hello-carton`), served as skill resources by `carton-server`.

## Interface
- `[greet.sh:#!/bin/sh]`: Executable POSIX shell script entrypoint (`greet.sh`).
- `[greet.sh:${1:-world}]`: Optional positional argument `$1` specifying the name to greet (defaults to `"world"` when unset or empty).

## Invariants
- None

## Side Effects
- `[greet.sh:echo]`: Writes `"Hello, ${1:-world}! Served by Carton."` to stdout.

## Verification
- Run: `go test ./...`
- Run: `./examples/skills/hello-carton/scripts/greet.sh`
