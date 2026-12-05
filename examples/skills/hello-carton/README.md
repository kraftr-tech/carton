# hello-carton

## Overview
Contains the `hello-carton` sample skill definition ([SKILL.md](./SKILL.md), a non-contract skill asset) and its supporting script package (`scripts/`) for demonstrating `carton-server` SEP-2640 skill serving over MCP Streamable HTTP.

## Subdirectories & Boundaries
- scripts: [./scripts/README.md](./scripts/README.md) - Executable POSIX shell script package containing `greet.sh` (`[greet.sh:#!/bin/sh]`, `[greet.sh:${1:-world}]`, `[greet.sh:echo]`).
