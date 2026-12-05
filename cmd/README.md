# cmd

## Overview
`cmd` groups the executable `package main` entrypoints for the Carton system: the Kubernetes operator (`carton-operator`) and the MCP skills server (`carton-server`). This directory contains no direct source files and delegates process initialization, flag validation, and runtime lifecycle contracts to its child command packages.

## Subdirectories & Boundaries
- [operator](./operator/README.md) - `carton-operator` Kubernetes operator entrypoint configuring `controller-runtime` schemes, label-filtered `Deployment`/`Service` caches, `SkillCatalogReconciler` and `SkillBindingReconciler` controllers, optional leader election, and metrics/health probes.
- [server](./server/README.md) - `carton-server` CLI entrypoint coordinating skill catalog loading (`internal/skills`), MCP Streamable HTTP serving (`internal/mcpserver` and `internal/httpserver`), admin health/readiness/metrics endpoints, and graceful shutdown.
