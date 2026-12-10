# Testing Carton Locally with kind

This guide runs the full Carton stack — CRDs, `carton-operator`, a `SkillCatalog` Deployment running `carton-server`, and a skill mounted as an OCI Image Volume — on a local [kind](https://kind.sigs.k8s.io/) cluster, then queries the catalog over MCP.

To iterate on `carton-server` alone, `task run-server` is faster: it serves `examples/skills` directly from disk without Kubernetes (see [README.md](../README.md#local-development-toolchain)). Use kind when you need to check operator reconciliation, Image Volume mounting, readiness gating or rolling updates.

## How the pieces fit

```text
host                                     kind node (containerd)
────                                     ──────────────────────
docker build ─► kind load ──────────────► carton-operator:dev, carton-server:dev
docker push  ─► kind-registry (:5001) ◄── kubelet pulls skill images by digest
                     ▲                    (localhost:5001 → kind-registry:5000)
                     └── same Docker network "kind"
```

- The operator and server images use the `:dev` tag and the default `IfNotPresent` pull policy, so `kind load docker-image` is enough.
- Skill images are different: `Skill.spec.versions[].image` must be digest-pinned (`<repo>@sha256:<digest>`), and kubelet resolves that digest through the registry. A local registry gives you a real, stable digest.

## Prerequisites

- Docker (Docker Desktop, Colima or OrbStack) running.
- The pinned toolchain: `mise install` provides `kind` `0.33.0`, `kubectl`, `kustomize` and `task`.
- Kubernetes `>= 1.36` in the node image, where `ImageVolume` is GA. The kind `0.33.0` default node image meets this; if you choose an older `--image`, see [Older node images](#older-node-images).

## 1. Start a local registry

Start a registry container on host port `5001`, the port the kind local-registry guide uses:

```bash
reg_name=kind-registry
reg_port=5001
if [ "$(docker inspect -f '{{.State.Running}}' "$reg_name" 2>/dev/null)" != "true" ]; then
  docker run -d --restart=always -p "127.0.0.1:${reg_port}:5000" --network bridge \
    --name "$reg_name" registry:2
fi
```

## 2. Create the cluster

```bash
kind create cluster --name carton
```

Point each node's containerd at the registry, so that `localhost:5001` inside the cluster resolves to the registry container. Node images from kind `0.27.0` onward already read `/etc/containerd/certs.d`, so no `containerdConfigPatches` is needed:

```bash
reg_dir="/etc/containerd/certs.d/localhost:${reg_port}"
for node in $(kind get nodes --name carton); do
  docker exec "$node" mkdir -p "$reg_dir"
  cat <<EOF | docker exec -i "$node" cp /dev/stdin "$reg_dir/hosts.toml"
[host."http://${reg_name}:5000"]
EOF
done

# Put the registry on the kind network so nodes can reach it by name.
if [ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "$reg_name")" = "null" ]; then
  docker network connect kind "$reg_name"
fi
```

Check the cluster version and container runtime:

```bash
kubectl version
kubectl get nodes -o custom-columns=NAME:.metadata.name,VERSION:.status.nodeInfo.kubeletVersion,CRI:.status.nodeInfo.containerRuntimeVersion
```

Expect a kubelet `v1.36` or later and `containerd://2.x`.

## 3. Build and load the Carton images

```bash
task docker-build-operator docker-build-server
kind load docker-image --name carton \
  ghcr.io/kraftr-tech/carton-operator:dev \
  ghcr.io/kraftr-tech/carton-server:dev
```

These tags match `config/manager/manager.yaml` (operator image and `--server-image`), so no manifest changes are needed.

## 4. Build and push a skill image

Package the sample skill [`examples/skills/hello-carton`](../examples/skills/hello-carton) as a `FROM scratch` image (see the [Skill OCI Image Contract](../README.md#skill-oci-image-contract)) and push it to the local registry:

```bash
cat > /tmp/Dockerfile.skill <<'EOF'
FROM scratch
COPY --chmod=0555 . /
EOF

docker build -t localhost:5001/skills/hello-carton:1.0.0 \
  -f /tmp/Dockerfile.skill examples/skills/hello-carton
docker push localhost:5001/skills/hello-carton:1.0.0

SKILL_IMAGE=$(docker inspect --format='{{index .RepoDigests 0}}' localhost:5001/skills/hello-carton:1.0.0)
echo "$SKILL_IMAGE"   # localhost:5001/skills/hello-carton@sha256:...
```

Build on the host; Docker targets the host architecture, which is also the kind node architecture.

## 5. Install CRDs and deploy the operator

```bash
task install deploy
kubectl -n carton-system rollout status deployment/carton-controller-manager
```

## 6. Create a Skill, a SkillCatalog and a SkillBinding

The manifests in `config/samples/` reference a placeholder digest. Apply your own resources instead, using the digest captured in step 4:

```bash
kubectl apply -f config/samples/namespace.yaml

cat <<EOF | kubectl apply -f -
apiVersion: mcp.kraftr.tech/v1alpha1
kind: Skill
metadata:
  name: hello-carton
  namespace: platform-skills
spec:
  versions:
    - version: 1.0.0
      image: ${SKILL_IMAGE}
---
apiVersion: mcp.kraftr.tech/v1alpha1
kind: SkillCatalog
metadata:
  name: local-dev
  namespace: platform-skills
spec:
  replicas: 1
---
apiVersion: mcp.kraftr.tech/v1alpha1
kind: SkillBinding
metadata:
  name: hello-carton-local-dev
  namespace: platform-skills
spec:
  skillRef:
    name: hello-carton
    version: 1.0.0
  catalogRefs:
    - name: local-dev
EOF
```

Before mounting `1.0.0`, the operator validates it in a short-lived Job (`hello-carton-validate-<hash>`) that runs `carton-server validate` against the image alone. The result lands on the `Skill` within seconds, and the Job is then deleted:

```bash
kubectl -n platform-skills get skills
kubectl -n platform-skills get skill hello-carton -o jsonpath='{.status.versions}'
```

Expect `VALIDATED 1/1` and an entry with `state: Validated` and `skillName: hello-carton` (the `SKILL.md` `frontmatter.name`). Until then the binding reports `AwaitingValidation`.

Wait for the catalog Deployment, which the operator names after the `SkillCatalog`:

```bash
kubectl -n platform-skills rollout status deployment/local-dev
kubectl -n platform-skills get skillcatalogs,skillbindings
kubectl -n platform-skills logs deployment/local-dev | grep 'skill loaded'
```

The log line shows the `mount_name` → `skill_name` mapping (`hello-carton` → `hello-carton`).

## 7. Query the catalog over MCP

Forward the catalog `Service` (port-forwarding is for local testing only; see [Production Exposure & Hardening](../README.md#production-exposure--hardening)):

```bash
kubectl -n platform-skills port-forward svc/local-dev 8080:8080
```

In another terminal, call the stateless Streamable HTTP endpoint. Do not send an `Origin` header: the server rejects it with `403`.

```bash
MCP_HEADERS=(-H 'Content-Type: application/json'
             -H 'Accept: application/json, text/event-stream'
             -H 'Mcp-Protocol-Version: 2025-11-25')

curl -s "${MCP_HEADERS[@]}" http://127.0.0.1:8080/mcp -d '{
  "jsonrpc": "2.0", "id": 1, "method": "initialize",
  "params": {"protocolVersion": "2025-11-25", "capabilities": {},
             "clientInfo": {"name": "curl", "version": "0"}}}'

curl -s "${MCP_HEADERS[@]}" http://127.0.0.1:8080/mcp \
  -d '{"jsonrpc": "2.0", "id": 2, "method": "skills/list", "params": {}}'

curl -s "${MCP_HEADERS[@]}" http://127.0.0.1:8080/mcp \
  -d '{"jsonrpc": "2.0", "id": 3, "method": "resources/read",
       "params": {"uri": "skill://hello-carton/SKILL.md"}}'
```

`skills/list` should return `hello-carton` with the SHA-256 digest of its `SKILL.md`.

Clients without SEP-2640 support use the compatibility tools instead:

```bash
curl -s "${MCP_HEADERS[@]}" http://127.0.0.1:8080/mcp \
  -d '{"jsonrpc": "2.0", "id": 4, "method": "tools/list", "params": {}}'

curl -s "${MCP_HEADERS[@]}" http://127.0.0.1:8080/mcp \
  -d '{"jsonrpc": "2.0", "id": 5, "method": "tools/call",
       "params": {"name": "get_skill", "arguments": {"name": "hello-carton"}}}'
```

`tools/list` should return `list_skills`, `get_skill` and `read_skill_file`, and `get_skill` the `SKILL.md` of `hello-carton` followed by its file list.

To test from Claude Code instead:

```bash
claude mcp add --transport http carton-kind http://127.0.0.1:8080/mcp
```

Then ask Claude to "say hello carton".

## 8. Exercise common scenarios

### Roll out a new skill version

Edit a file in `examples/skills/hello-carton`, rebuild and push as `1.1.0`, append the version to the `Skill`, then bump the binding:

```bash
docker build -t localhost:5001/skills/hello-carton:1.1.0 \
  -f /tmp/Dockerfile.skill examples/skills/hello-carton
docker push localhost:5001/skills/hello-carton:1.1.0
SKILL_IMAGE_V2=$(docker inspect --format='{{index .RepoDigests 0}}' localhost:5001/skills/hello-carton:1.1.0)

kubectl -n platform-skills patch skill hello-carton --type=json -p "[
  {\"op\": \"add\", \"path\": \"/spec/versions/-\",
   \"value\": {\"version\": \"1.1.0\", \"image\": \"${SKILL_IMAGE_V2}\"}}]"
kubectl -n platform-skills patch skillbinding hello-carton-local-dev --type=merge \
  -p '{"spec": {"skillRef": {"version": "1.1.0"}}}'
kubectl -n platform-skills rollout status deployment/local-dev
```

`1.1.0` is validated as soon as it is added to the `Skill` (check `kubectl -n platform-skills get skill hello-carton -o jsonpath='{.status.versions}'`), so the binding update mounts it without waiting. A mistyped digest shows up there as `Invalid` (`ImagePullFailed`) after the Job's 300-second deadline, before anyone binds it.

Restart the `port-forward` after the rollout: the tunnel is bound to the old pod.

### Check pre-mount validation with a malformed skill

Push an image whose `SKILL.md` has no frontmatter and bind it to the same catalog. Its validation Job rejects it before any catalog pod mounts it, so the Deployment is not touched:

```bash
mkdir -p /tmp/broken-skill && echo 'no frontmatter' > /tmp/broken-skill/SKILL.md
docker build -t localhost:5001/skills/broken:1.0.0 -f /tmp/Dockerfile.skill /tmp/broken-skill
docker push localhost:5001/skills/broken:1.0.0
BROKEN_IMAGE=$(docker inspect --format='{{index .RepoDigests 0}}' localhost:5001/skills/broken:1.0.0)

cat <<EOF | kubectl apply -f -
apiVersion: mcp.kraftr.tech/v1alpha1
kind: Skill
metadata: {name: broken, namespace: platform-skills}
spec:
  versions: [{version: 1.0.0, image: "${BROKEN_IMAGE}"}]
---
apiVersion: mcp.kraftr.tech/v1alpha1
kind: SkillBinding
metadata: {name: broken-local-dev, namespace: platform-skills}
spec:
  skillRef: {name: broken, version: 1.0.0}
  catalogRefs: [{name: local-dev}]
EOF

kubectl -n platform-skills get skills,skillbindings,skillcatalogs
kubectl -n platform-skills get skill broken -o jsonpath='{.status.versions[0]}'
```

Expect `broken` with `VALIDATED 0/1` and an entry `state: Invalid`, `reason: InvalidSkill` whose message names the frontmatter error; the `broken-local-dev` binding in `InvalidSkill` (`READY False`); and the catalog still `READY True`, `HEALTH InvalidSkill`, serving `hello-carton` from its existing pod.

Delete the `broken-local-dev` binding to recover. The [SRE Triage Runbook](../README.md#sre-triage-runbook) covers the other conditions (`AwaitingValidation`, `NameCollision`, `VersionConflict`, `MaxSkillsExceeded`, `ImagePullBackOff`).

### Check frontmatter name collisions

Build a second skill whose `SKILL.md` keeps `name: hello-carton`, publish it as `Skill/hello-carton2` and bind it to `local-dev`. Both images validate on their own, but the catalog already serves `hello-carton` from the earlier binding, so the new binding reports `NameCollision` naming the winner, the catalog reports `HEALTH NameCollision`, and nothing is mounted:

```bash
kubectl -n platform-skills get skillbindings
kubectl -n platform-skills get skillcatalog local-dev \
  -o jsonpath='{range .status.boundSkills[*]}{.name}@{.version} -> {.skillName}{"\n"}{end}'
```

Publishing a new version with a distinct `frontmatter.name` and moving the binding to it resolves the collision.

### Check admission policies

`task deploy` also installs the `carton-*` `ValidatingAdmissionPolicy` objects. Requests that would break a reference are rejected by the API server; `--dry-run=server` shows the message without changing anything:

```bash
# Deleting a referenced Skill, or removing a referenced version
kubectl -n platform-skills delete skill hello-carton --dry-run=server
kubectl -n platform-skills patch skill hello-carton --type=json \
  -p '[{"op":"remove","path":"/spec/versions/0"}]' --dry-run=server

# Binding a version the Skill does not declare
kubectl -n platform-skills patch skillbinding hello-carton-local-dev --type=merge \
  -p '{"spec":{"skillRef":{"version":"9.9.9"}}}' --dry-run=server
```

Each command fails with `ValidatingAdmissionPolicy 'carton-…' … denied request:` and names the object involved (remove the version the binding uses in the second command). Deleting the `local-dev` catalog stays allowed: like a `RoleBinding` whose subject is gone, the bindings then report `CatalogNotFound`.

## 9. Iterate on the operator or server

After a code change, rebuild, reload and restart:

```bash
task docker-build-operator docker-build-server
kind load docker-image --name carton \
  ghcr.io/kraftr-tech/carton-operator:dev \
  ghcr.io/kraftr-tech/carton-server:dev
kubectl -n carton-system rollout restart deployment/carton-controller-manager
kubectl -n platform-skills rollout restart deployment/local-dev
```

Because the tag stays `:dev`, Kubernetes does not see a spec change; the `rollout restart` makes the pods pick up the newly loaded image.

Bound skill versions are revalidated only when the operator's `--server-image` string changes, so a rebuilt `carton-server:dev` keeps earlier results. To force revalidation after changing validation rules, clear the results: `kubectl -n platform-skills patch skill <name> --subresource=status --type=merge -p '{"status":{"versions":null}}'`.

After changing CRD types, run `task generate manifests install` before redeploying.

## 10. Clean up

```bash
kind delete cluster --name carton
docker rm -f kind-registry
```

## Troubleshooting

| Symptom | Likely cause and fix |
| :--- | :--- |
| Catalog pod stuck in `ContainerCreating` with `ImagePullBackOff` on a skill volume | The node cannot reach the registry. Check `docker network inspect kind` lists `kind-registry`, and that `/etc/containerd/certs.d/localhost:5001/hosts.toml` exists in the node (`docker exec carton-control-plane cat ...`). |
| `ErrImageNeverPull` / `ImagePullBackOff` on `carton-server:dev` or `carton-operator:dev` | The image was not loaded into this cluster. Re-run `kind load docker-image --name carton ...`. |
| Pod event mentions an unknown `image` volume type | The node runs Kubernetes `< 1.33`, or `1.33`–`1.35` without the `ImageVolume` feature gate. Recreate the cluster with a newer node image. |
| `Skill` rejected by the API server | The image reference is not digest-pinned. Use the `RepoDigests` value, not the tag. |
| `curl` returns `403` | An `Origin` header was sent. Remove it. |

## Older node images

On Kubernetes `1.33`–`1.35` node images, enable the `ImageVolume` feature gate when creating the cluster:

```bash
cat <<EOF | kind create cluster --name carton --image kindest/node:<v1.35.x tag> --config=-
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
featureGates:
  ImageVolume: true
EOF
```

The node's containerd must also be `>= 2.1`.
