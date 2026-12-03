# Roadmap: operator

Owned by Jody; changed only by an agent at Jody's request. Loopers propose in PROPOSALS.md.

## Now
The operator renders a deployment: its platform services and each tenant's services; tenant namespaces go through nsproxy.
Unreleased; tacplus floor 2.4 declared in `tacplus.yaml` (#1 still open, blocked by tacplus#188).

## Next
- Chaos agent deployed with every fleet by default, opt out in fleet.yaml (#18) (Jody, 2026-11-01)
- The uni-config defines a deployment entirely: the pipeline assembles it from config plus GitLab secrets, the operator consumes only it, no per-pod env vars (#17) (Jody, 2026-11-01)
- Stop rendering kmaker; remove the extra signing CA private key (#16)
- Nothing unblocked yet; everything waits on #1.
- `GetConfig`: the deployment uni-config's redacted twin, for the Admiral only (#19). Agent, at Jody's request, 2026-11-02 (`tacplus-dev/roadmap:decisions/skipper-and-admiral-2026-11-01.md`, addendum 2026-11-02).
- The fleet gateway's Service is a standalone-NEG ClusterIP backend for the TCP proxy LB, not a LoadBalancer (#22). Agent, at Jody's request, 2026-11-05 (`tacplus-dev/roadmap:decisions/network-exposure-2026-11-03.md`, addendum: we terminate TLS).
- kernel-raft admits Hazelcast 5001 only from kernel pods, before #24 lands (#30). Agent, at Jody's request, 2026-11-10.
- Product layer: one namespace per product, `tac-<deployment>-<name>`, from `(spec.service).product` (#33; for tacplus#475). Agent, at Jody's request, 2026-11-15; starts after the tacplus landing backlog clears.
- generate renders the coop's pigeons namespace per tenant (#47; tacplus-dev/coop#17). Hub, on its recommendation with Jody's standing agreement (tp-act-on-recommendations), 2026-11-26.
- Release v0.2.0 from main carrying #47 and the three seatrials fixes (4Gi volume minimum, StorageClass read from the API, stratum member_port) (#53; for fleet-seatrials#83). Hub, on its recommendation with Jody's standing agreement (tp-act-on-recommendations), 2026-11-27.
- Render redo as one `/system` instance in the platform namespace, not in the restore tenant (#57; for fleet-seatrials#3; Jody 2026-11-07). Hub, on its recommendation with Jody's standing agreement (tp-act-on-recommendations), 2026-11-27.
- Release v0.3.0 from main carrying per-tenant Stratum (#2) and the /system redo (#57) (#58; for fleet-seatrials#3). Hub, on its recommendation with Jody's standing agreement (tp-act-on-recommendations), 2026-11-27.
- Inherited (looper#264): tacplus.yaml: declare fleet-built: true (a fleet builds operator against its merged protos) (#81), the other half of tacplus-dev/tacplus#1038, which is approved; its approval came with it (looper#342). The looper, 2026-12-03.

## Later
- Declare the tacplus floor 2.4 (#1), after tacplus#188
- Fallback entitlements policy drops the routed tenant for non-admin sign-ins (#5), after #1
- Release: tag v0.1.0 and publish the image (#6), after #1 and tacplus-dev/looper#12
- Port SeaBeam operator a70a319..f84a1158 (#7), after #1 and #6
- Work without SeaBeam: no gitlab.com/seabeam paths, sources or registries (#8), after #1
- Patch vulnerable golang.org/x/*, grpc, compress, spdystream, otel (#9), after #1
- helm/k8s/controller-runtime upgrade for 24 advisories (#10), after #1
- Add a `just gates` recipe (#11), after #1
- Several deployments per cluster: `tac-<deployment>` and `tac-<deployment>-<tid>` namespaces (#3), after #1
- Render per-tenant Stratum and the redo service (#2), after stratum#2, redo#1 and #1

## Not doing
- Creating tenant namespaces itself: a deployment has no rights outside `tac-<deployment>`; nsproxy does it (decisions/deployments-per-cluster-2026-10-26.md)
- A Stratum in the `restore` tenant: redo keeps its own disk (#2, Jody 2026-10-26)
