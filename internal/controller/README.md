# controller (`internal/controller`)

## Overview
Package `controller` implements the Kubernetes reconcilers (`SkillCatalogReconciler` and `SkillBindingReconciler`) for the `github.com/kraftr-tech/carton/api/v1alpha1` CRDs (`Skill`, `SkillBinding`, `SkillCatalog`), along with pure deterministic binding-resolution logic (`ResolveForCatalog`). It projects accepted skill bindings onto an owned `carton-server` `apps/v1` `Deployment` and `core/v1` `Service` and reflects observed catalog and resolution state back onto `SkillBinding.status` and `SkillCatalog.status`.

## Interface
- `[resolver.go:DefaultMaxSkills]`: Default per-catalog skill capacity (`25`) when `SkillCatalogSpec.MaxSkills` is unset.
- `[resolver.go:ResolvedSkill]`: Resolved skill entry containing the skill name, version, OCI image reference, mount path, and source binding name.
- `[resolver.go:ConflictDetail]`: Version conflict detail recorded when multiple bindings target the same skill name with differing versions.
- `[resolver.go:OverflowDetail]`: Capacity overflow detail recorded when accepted bindings exceed `maxSkills`.
- `[resolver.go:ResolutionResult]`: Deterministic output of `ResolveForCatalog` (`Accepted`, `MissingSkills`, `MissingVersions`, `Conflicts`, `Overflowed`).
- `[resolver.go:VolumeNameForSkill]`: Computes a deterministic 18-character DNS-1123 volume label (`skill-` + first 12 hex chars of SHA-256 of `crName`).
- `[resolver.go:ResolveForCatalog]`: Pure function resolving `SkillBinding` and `Skill` objects for a given `SkillCatalog`.
- `[skillbinding_controller.go:StateBound]`, `[skillbinding_controller.go:StatePending]`, `[skillbinding_controller.go:StateSkillNotFound]`, `[skillbinding_controller.go:StateVersionNotFound]`, `[skillbinding_controller.go:StateCatalogNotFound]`, `[skillbinding_controller.go:StateVersionConflict]`, `[skillbinding_controller.go:StateMaxSkillsExceeded]`: Per-catalog binding target resolution states.
- `[skillbinding_controller.go:SkillBindingReconciler]`: Reconciler struct (`Client`, `Scheme`, `Recorder`) with `.Reconcile` and `.SetupWithManager`.
- `[skillcatalog_controller.go:ManagedByLabel]`, `[skillcatalog_controller.go:ManagedByValue]`: Standard ownership label constants applied to managed resources.
- `[skillcatalog_controller.go:ConditionReady]`, `[skillcatalog_controller.go:ConditionDegraded]`: `SkillCatalog` status condition types.
- `[skillcatalog_controller.go:SkillCatalogReconciler]`: Reconciler struct (`Client`, `Scheme`, `Recorder`, `ServerImage`, `ServerLogLevel`) with `.Reconcile` and `.SetupWithManager`.

## Invariants
- `[resolver.go:VolumeNameForSkill]` always produces a deterministic 18-character DNS-1123 label (`skill-` + first 12 hex chars of SHA-256 of `crName`).
- `[resolver.go:ResolveForCatalog]` returns an empty result when `catalog == nil`, defaults `maxSkills` to `DefaultMaxSkills` (`25`) when `catalog.Spec.MaxSkills == nil`, processes only bindings referencing `catalog.Name` sorted by `(CreationTimestamp.Time, Name)` (`[resolver.go:compareBindings]`), retains the earliest `SourceBinding` on identical `(SkillName, Version)`, records differing versions in `Conflicts` and capacity overflows (`len(acceptedBySkill) >= maxSkills`) in `Overflowed`, sets `MountPath` to `"/skills/" + skillName`, sorts `Accepted` by `SkillName`, and sorts/deduplicates `MissingSkills` and `MissingVersions`.
- `[skillbinding_controller.go:SkillBindingReconciler.Reconcile]` sorts `CatalogRefs` lexicographically by `Name`, formats `BoundTargets` as `"%d/%d"`, sets `Ready=True` (`AllBound`) only when `total > 0 && boundCount == total`, and skips `Status().Update` when `apiequality.Semantic.DeepEqual(oldStatus, *newStatus)` is true.
- `[skillbinding_controller.go:SkillBindingReconciler.evaluateTarget]` evaluates per-catalog state in strict precedence: `SkillNotFound` -> `VersionNotFound` -> `CatalogNotFound` -> matching `catalog.Status.BoundSkills` entry (`Bound` if same version, `VersionConflict` if different `SourceBinding`, `Pending` if same `SourceBinding`) -> `MaxSkillsExceeded` if `catalog.Status.BoundSkillCount >= maxSkills` -> `Pending`.
- `[skillbinding_controller.go:SkillBindingReconciler.SetupWithManager]` watches `SkillBinding` and `Skill` with `predicate.GenerationChangedPredicate{}`, and watches `SkillCatalog` via `[skillbinding_controller.go:catalogBindingPredicate]` (create/delete/generic or changes to `Spec.MaxSkills`, `Status.BoundSkills`, or `Status.BoundSkillCount`).
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileDeployment]` enforces Deployment name/namespace equal to `catalog`, controller owner reference, default `replicas=1`, `RollingUpdate` (`MaxUnavailable=0`, `MaxSurge=1`), `ProgressDeadlineSeconds=120`, `TerminationGracePeriodSeconds=30`, pod security (`AutomountServiceAccountToken=false`, `RunAsNonRoot=true`, UID/GID `65532`, `RuntimeDefault` seccomp), `carton-server` container security (`AllowPrivilegeEscalation=false`, `ReadOnlyRootFilesystem=true`, drop `ALL`), `PreStop` sleep `5s`, HTTP probes on port `9090` (`/healthz`, `/readyz`) with `StartupProbe=nil`, read-only OCI `Image` volumes (`PullIfNotPresent`), default resources `50m`/`64Mi` requests and `500m`/`512Mi` limits (`[skillcatalog_controller.go:serverResources]`), and default log level `"info"` (`[skillcatalog_controller.go:serverLogLevel]`).
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileService]` enforces a `ClusterIP` Service named `catalog.Name` in `catalog.Namespace` with controller owner reference exposing TCP port `8080` (`mcp`).
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileStatus]` sets `Endpoint` to `http://<name>.<namespace>.svc.cluster.local:8080/mcp`; sets `Ready=True` (`ScaledToZero` when `desired == 0 && ReadyReplicas == 0`, or `Available` when `desired > 0 && ObservedGeneration == Generation && UpdatedReplicas == desired && ReadyReplicas >= desired`), else `Ready=False` (`Progressing`); sets `Degraded` via `[skillcatalog_controller.go:buildDegradedCondition]` in priority order `RolloutStalled` > `VersionConflict` > `MaxSkillsExceeded` > `UnresolvedBindings` (or `Nominal` when empty); and skips `Status().Update` if status is unchanged.
- `[skillcatalog_controller.go:SkillCatalogReconciler.SetupWithManager]` owns `apps/v1.Deployment` and `core/v1.Service`, and watches `SkillBinding` and `Skill` with `predicate.GenerationChangedPredicate{}`.

## Side Effects
- `[skillbinding_controller.go:SkillBindingReconciler.Reconcile]` performs Kubernetes API reads (`r.Get` for `SkillBinding`, `Skill`, `SkillCatalog`) and status updates (`r.Status().Update` on `SkillBinding`).
- `[skillbinding_controller.go:SkillBindingReconciler.emitTargetEvents]` emits Kubernetes `Normal` (`StateBound`) or `Warning` (non-`Pending` failure states) events on `SkillBinding` via `r.Recorder.Eventf` when target status changes and `r.Recorder != nil`.
- `[skillbinding_controller.go:SkillBindingReconciler.requestsForSkill]` and `[skillbinding_controller.go:SkillBindingReconciler.requestsForCatalog]` list namespace `SkillBindingList` resources via `r.List` and log errors via `log.FromContext(ctx).Error`.
- `[skillcatalog_controller.go:SkillCatalogReconciler.Reconcile]` performs Kubernetes API reads (`r.Get` for `SkillCatalog`, `r.List` for `SkillBindingList` and `SkillList`).
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileDeployment]` creates or updates an owned `apps/v1.Deployment` via `controllerutil.CreateOrUpdate`.
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileService]` creates or updates an owned `core/v1.Service` via `controllerutil.CreateOrUpdate`.
- `[skillcatalog_controller.go:SkillCatalogReconciler.reconcileStatus]` updates `SkillCatalog.status` via `r.Status().Update` and emits a `Warning` Kubernetes event via `r.Recorder.Eventf` when `Degraded` transitions to `True` or changes reason/message (`r.Recorder != nil`).
- `[skillcatalog_controller.go:SkillCatalogReconciler.requestsForSkill]` lists namespace `SkillBindingList` resources via `r.List` and log errors via `log.FromContext(ctx).Error`.
- `[skillcatalog_controller.go:skillBindingCatalogHandler]` enqueues `reconcile.Request` items onto the controller workqueue (`q.Add`) for affected `SkillCatalog` names.

## Verification
- Run: `go test ./internal/controller/...`
- Run (envtest integration): `go test -tags=integration -race ./internal/controller/...`
- Run (all internal packages): `go test ./internal/...`
