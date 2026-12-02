# operator

The tacplus operator: `schematic-operator generate` renders a fleet's Helm chart (the platform services in
`tac-<deployment>`, each tenant's tenant-owned services in `tac-<deployment>-<tid>`) from operator.yaml and crypto.yaml,
and the in-cluster operator reconciles it. STATE.md says what works today.

## Isolation is the token at every door

Reachability does not imply authorization. Every listener checks the caller's bearer token (kernel-issued, its
SPIFFE subject naming its tenant or `/system`), so a tenant's service is refused at another tenant's door whatever the
network lets through (tacplus-dev/roadmap decisions/s2s-never-crosses-tenants-2026-10-31.md, addendum 2026-11-07 (2)).
The chart renders no NetworkPolicy to isolate deployments or tenants (#24).

The one exception is a protocol with no authentication of its own: kernel's Raft port (unauthenticated Ratis gRPC) and
kernel's Hazelcast member port (an unauthenticated member protocol holding kernel's state; #30, the decision's addendum
of 2026-11-10), which the `kernel-raft` NetworkPolicy opens to kernel's own pods only, in the deployment's platform
namespace where every kernel of the deployment runs. Kernel's gRPC port and health port stay open to every source. The
policy goes when tacplus-dev/kernel#42 moves Raft behind the authenticated member port on loopback
(tacplus-dev/tacplus#212) and kernel's member traffic follows stratum's there.

## A StatefulSet scaled to 0 keeps its volumes

Setting a StatefulSet component's count to 0 (`kernel_nodes` in operator.yaml) removes its StatefulSet, and its
PersistentVolumeClaims stay, on purpose (#54): so do the claims
past a StatefulSet's replicas after a scale-down. A count of 0 is also what a missing topology field or a services
filter gives, and deleting the record store's volumes on that would lose its data for good. The operator deletes none
of them: on each change in what it keeps it logs the warning `kept the volume claims of a StatefulSet the chart no
longer runs`, with the namespace, the StatefulSet, its claims and the command that removes them, in the form

    kubectl delete pvc -n tac-<deployment> data-stratum-0 data-stratum-1 data-stratum-2

That one is what an upgrade to per-tenant Stratum leaves (#2): the shared `stratum` StatefulSet and its writers' volumes
are gone, each tenant's Stratum is in memory with the redo service its durability, and nothing will bind those claims
again. redo's claim is `data-redo-0` in the platform namespace, `tac-<deployment>`. Kept claims cost
what their disks cost while unused, and a component scaled back up binds them again with whatever they hold: right for
a restart, wrong after a version or key change. Run the command before scaling back up when the data must not come
back, and once the component is gone for good.

## Releasing

The operator is released by version, `vMAJOR.MINOR.PATCH`, so fleets pin it by release line
(tacplus-dev/tacplus#180). It stays on `0.x` until SeaBeam's launch, when `1.0.0` is cut; on `0.x` a
minor may break, a patch never does. A fix is a patch, a feature a minor; both are tagged on green main,
and a patch to an older, supported line on its `release/MAJOR.MINOR` branch (`release-lines.yaml` lists
the retired ones). A tag is never moved or deleted.

To cut a release, push an annotated tag on a green commit:

```sh
git tag -a v0.4.0 -m "operator 0.4.0: <what it brings>"
git push origin v0.4.0
```

The tag runs `.github/workflows/release.yml`: `just gates` on the tag, in the build image its
`tacplus.lock` pins (`scripts/release-build.sh`); the binaries, stamped with the version; the image
`ghcr.io/tacplus-dev/operator:0.4.0` from `Dockerfile.multiarch`, labelled with its version and commit
(`scripts/release-image.sh`); and the line tag `0.4`, which moves only to the line's highest patch, never
backwards nor on another line's release (`scripts/release-tags.sh`). Then the GitHub release, with the
commits since the previous release as its notes (`scripts/release-notes.sh`) and the
`schematic-operator-linux-<arch>` binaries `schematic-operator upgrade` downloads; a patch on an older line
is never marked Latest (`scripts/release-latest.sh`). The image is linux/arm64; amd64 is off by default,
as in the fleets, and `ARCHS: amd64 arm64` in the workflow builds both. `scripts/release_test.sh`, part
of `just gates`, tests the tags, the notes and the Latest flag.

The workflow can also be run by hand (Actions, release, Run workflow) with a version:

- without `publish`, a dry run: it builds the tag, or main tagged locally as that version, and prints the
  image tags and notes that release would get, publishing nothing;
- with `publish`, it releases an existing tag that has no release yet, as its tag push would have, with the
  scripts of the workflow's commit: for a tag cut before the workflow existed. The tag's own justfile and
  lock run its gates, so a tag whose gates no longer pass (the retired 0.1 line's, #59) cannot be
  published.

The package must be public, so pulls need no credential: the first release's last step fails, naming it,
until an org owner makes it public once (the package's settings, Change visibility).
