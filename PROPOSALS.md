# Proposals: operator

Written by loopers. Each proposal: what, why, links. Jody promotes accepted ones into ROADMAP.md (via an agent);
the looper then marks it `promoted` or `declined` here with the date.

## Open
- **A fleet's kernel authorizes the operator's read of its tenant records** (2026-12-08, fleet-seatrials pipeline
  3169316783): tacplus authorizes a state root's readers as its owner plus the packages that declare a `state_import`
  of it in the proto set the owner was built from (`stateImportersByRoot`). fleet-seatrials builds its kernel against
  the fleet's merged protos, which hold no operator.proto (the operator is built separately), so every kernel there
  answers the operator's read of `kernel.ConfigState` with PermissionDenied. The operator now applies operator.yaml's
  tenants alone when refused, rather than never upgrading, but it cannot read kernel's records, so it cannot approve a
  tenant request there (`ApproveTenantRecords` needs the same read) nor render a record tenant. Two shapes: kernel's
  contract lists the operator in `export_to` AND tacplus authorizes `export_to`'s packages absent from the build (its
  `validateStateExportTo` already anticipates it: "the importer may be built elsewhere"); or the fleet carries the
  operator's contract in build/proto, so the kernel is built knowing its importer. Awaiting Jody.
- **Bring a declared tenant's `oauth.yaml` into kernel's oauth slice** (2026-12-02, #7, ported from SeaBeam's
  `tenant apply`, 0a4a582d, which this repository does not take): `approve-tenant` moves a tenant's request to
  `tenants/<name>/oauth.yaml`, and the operator reads it only for the OPA routing rules (`LoadTenantIdps`). Nothing
  writes it into kernel's `TenantConfig` oauth slice, which `TenantAdmin.UpdateTenantConfig` sets with a root
  credential. In tacplus-dev those client steps (root credential, tenant create, delete, cred) are the deployment's
  client's (fleet-seatrials' `seatrials`, fleet-seatrials#77), not the operator library's, which makes no kernel call
  but the ConfigState read. A `tenant apply` there (or a generic one in tacplus) is a feature, awaiting design and Jody.
- **Pin a release line's registry and dependency contracts, as its toolchain is** (2026-11-29, #59,
  tacplus-dev/tacplus#1036): `just gates` runs `tacplus build --tag latest`. That reads every dependency's contract,
  and the registry the operator embeds, as they are today. A line therefore breaks overnight when another repository
  changes its contract: `release/0.1` went red when redo#19 made redo a `/system` service, and no commit or relock of
  the line could fix it, so Jody retired the line (`release-lines.yaml`, `decisions/2026-11-29-release-0.1-retired.md`).
  0.3 will meet the same thing the first time a dependency's contract moves under it. A pin per line belongs in
  tacplus (`tacplus.lock` recording the contracts' and the registry's versions); it is a feature there, awaiting
  design and Jody.
- **Retire `BOOTSTRAP_CONFIG` and `KERNEL_K8S_TOKEN_FILE`, and deliver secrets at 2.8's `SECRETS_PATH`** (2026-12-02,
  #78, #75, #17): 2.8's chassis reads its bootstrap from `/etc/tacplus/bootstrap.yaml` and its kernel token's path from
  `k8s_token_file` (tacplus-dev/tacplus#262). Since #78 every service pod has its bootstrap at that path as well as at
  the one `BOOTSTRAP_CONFIG` names, and every service bootstrap names its token in `k8s_token_file`, so images built on
  2.6 and on 2.8 both boot (fleet-seatrials#115). Left for #17's uni-config move: drop both env vars once no service
  image the operator renders is generated before 2.7; and deliver each service's secret inputs (`SecretEnvVars`, today
  env from the `<svc>-secrets` Secret) as the file 2.8 reads them from, `/etc/tacplus/secrets.yaml`
  (`grpcconfig`'s `SECRETS_PATH`, "never from the environment"), before any service the operator renders declares
  one on 2.8. `deploymentTmpl` in `pkg/helm/generator.go` is unused (the Deployment path writes its YAML directly) and
  still sets `BOOTSTRAP_CONFIG` alone: delete it.
- **Service secrets in a service's Config move to its Secrets message** (2026-11-01, #17): oauth's providers carry
  `client_secret` on `oauth.Config`, so a sign-in secret travels in kernel's
  combined config seed, the leak `serviceSpec.SecretEnvVars` exists to prevent, and sits in the uni-config's committed
  part instead of under `secrets`. Moving them to `oauth.Secrets` (tacplus-dev/oauth) puts every secret of a
  deployment under `secrets` and lets validate refuse one anywhere else.
- **Retire the bundle path** (2026-11-01, #17): `build`, `bundle expand|pack` and `apply --bundle` are a second way to
  hand the operator a deployment, which the uni-config replaces; a bundle carries no service secrets. Drop them once no
  deployment uses them.
- **The operator's image pull secret leaves helm values** (2026-11-01, #17): the operator chart's `registryToken` value
  renders the `gitlab-registry` Secret from a helm value, so the token sits in the release record. The pipeline could
  apply that pull secret with the uni-config instead, or the image move off the private registry (#8) makes it moot.
- **tacplus: a dotted proto package breaks Go generation** (2026-11-01, #17): `package operator.v1;` fails in goimports
  (`helpers.go: expected ';', found '.'`) because the Go package is named after the proto package verbatim, so the
  uni-config's package is `operatorv1`. Worth a tacplus bug if versioned packages (`x.v1`) are to be the convention.
- **Type the uni-config's operator part once operator.Config holds no secret types** (2026-12-01, #17):
  `UniConfig.operator` is operator.yaml's text, not `operator.Config`, because tacplus's sensitive-name gate walks
  every message a `Redact<T>` reaches and `operator.Config` holds the PKI (`key.Key.base64`), the oauth providers
  (`oauth.ClusterOAuthProvider.client_secret`) and the operator's own secret fields, which another package would have
  to annotate. Once the PKI and those secrets leave `operator.Config` (crypto.yaml is already `secrets.crypto`), the
  field can be the typed message in an `operatorv2`, or the gate could stop at a field marked `(spec.not_sensitive)`
  (a tacplus feature).
- **Tenant existence from the registry, not operator.yaml** (2026-12-01, #17): the uni-config holds no tenant's
  configuration, but `operator.tenants` and `operator.tenant_ids` still list the tenants and their tids, which the
  operator renders into kernel's bootstrap tenants and namespaces. The re-scope on #17 (tacplus-dev/roadmap
  `decisions/skipper-and-admiral-2026-11-01.md`, 2026-11-19 addenda) makes tenant existence a record in the system
  tenant's Stratum (tacplus-dev/kernel#69), written by the operator when a tenant is approved: reading it from there
  would take the last tenant data out of the deployment's document. A feature: design and Jody's approval first.
- **Each service's memory budget in the uni-config** (2026-12-01, #17): `JDK_JAVA_OPTIONS` and `GOMEMLIMIT` are
  sized in the operator's code (`serviceSpec.GoMemLimit`, `javaOptsEnv`), a default the uni-config does not show.
  Jody (2026-11-01): runtime knobs go in the uni-config per service, a typed field where one fits. A per-service
  memory budget in `operator.Config` that the operator turns into those variables would make them traceable;
  `TestEveryPodEnvVarTracesToTheUniConfig` lists them as "not yet" until then.
- **Drop the chassis env once every service image is built on tacplus 2.8** (2026-12-02, #17, #75): tacplus#262 (in
  2.7 and later) gave every chassis the fixed `/etc/tacplus/bootstrap.yaml`, `SECRETS_PATH` (`/etc/tacplus/secrets.yaml`)
  and `Config.k8s_token_file`. The operator builds on 2.8 and writes its own bootstrap at the fixed path (#75), and every
  pod the chart renders now has its bootstrap there as well as at `BOOTSTRAP_CONFIG` (#17), so an image built on either
  line boots. Once every image the fleet runs is built on 2.8, the chart drops `BOOTSTRAP_CONFIG`, mounts each
  service's `<svc>-secrets` at `SECRETS_PATH` in place of the `PROTO_SERVICES_*_SECRETS_*` env, and writes
  `k8s_token_file` into every config in place of `KERNEL_K8S_TOKEN_FILE`. `KERNEL_K8S_TOKEN_AUDIENCE` is kernel's own
  read (tacplus-dev/kernel#93), and `POD_NAME`, `NODE_NAME` and `HOSTNAME` are the chassis' pod identity
  (tacplus-dev/tacplus#1061): each goes when its reader takes config.
- **Uni-config size limits** (2026-11-01, #17): `UniConfig.services` and `opa_policies` values get tacplus's default
  32768-byte cap per value; a large `kernel.yaml` (many delegates) or policy file would be refused by validate. Raise it
  with an explicit per-value bound if a deployment comes near.
- **Decide what the restore tenant is for now that redo has left it** (2026-11-28, #57): nothing runs in
  `tac-<deployment>-00000002` since redo became one `/system` instance, yet the operator still reserves restore (tid
  `00000002`), lists it in kernel's `Config.tenants` and asks deploymentproxy for its namespace. Retiring it changes
  kernel's tenants and, on a pruning reconcile, deletes the `TenantNamespace` and so the namespace (with a kept
  `data-redo-restore-0` claim, if #2's render ever ran). Whether it stays reserved, gives up its namespace, or retires
  with its tid still reserved is Jody's decision (tacplus-dev/roadmap decisions/s2s-never-crosses-tenants-2026-10-31.md).
- **Have every chassis honor `SERVICE_ADVERTISE_HOST`, not only Go's** (2026-11-29, #61): the chart now tells every
  pod the cluster FQDN its health advertises (`<name>.<ns>.svc.cluster.local` for a Deployment's replica,
  `$(POD_NAME).<svc>.<ns>.svc.cluster.local` for a StatefulSet member), because kernel refuses a bare hostname and the
  Go chassis advertises `os.Hostname()` otherwise. In tacplus 2.6 only the Go chassis reads the variable: the Rust one
  advertises `$HOSTNAME` and the Java one `InetAddress.getLocalHost().getHostName()`, so a Rust or Java service in a
  Deployment (hostname without a subdomain) would still advertise a bare name (tacplus
  `pkg/templates/{rust,java}/types/service_manager*`). Stratum, the one Java service the operator renders that is dialled
  by its health, is covered without it: the Java chassis advertises its bootstrap's `listen_address.host` when it is not
  0.0.0.0, so each member gets a bootstrap of its own naming its FQDN (#61, deploy V: before it every tenant Stratum died
  of `got: stratum-alpha-0`). eventbus, Java too, is covered the same way: a bootstrap per replica, `eventbus<i>`,
  naming its own Service in full (#61, deploy AB: every tenantecho dialled the bare `eventbus0:8443`). The Rust services the operator renders (redo, gateway, oauth, messaging, mailbox) are
  covered by `HOSTNAME` set to the same FQDN (`AdvertisesHostname`; #61, deploy Z: every tenant Stratum failed to reach
  redo at its bare `redo-0:8443`); the Rust chassis binds its `listen_address`, so an FQDN cannot go there. Not covered:
  an app or tenant service on the Rust chassis, whose language the operator does not know (llmproxy is one). How the
  chassis should learn its host is a decision, not a bug to file: the uni-config decision (operator#17, tacplus#262) has
  no per-pod env var carry configuration, which says a bootstrap field (an advertise address apart from the bind
  address) rather than this variable. Once every chassis reads one, the per-member Stratum and per-replica eventbus
  bootstraps and `AdvertisesHostname` can go.
- **Keep eventbus's volumes when it scales down, as a StatefulSet's are** (2026-11-28, #54): eventbus is rendered as
  one Deployment per replica with a chart-templated PVC, `eventbus<i>-data`, so `eventbus_nodes` going down makes
  Helm delete the claims past the new count with their data, while a StatefulSet's claims are kept and named in the
  operator's log (#54, README). Either annotate that PVC `helm.sh/resource-policy: keep` and have `reportKeptClaims`
  name it too, or move eventbus to a StatefulSet. Open question: whether eventbus's data is meant to outlive a
  replica.
- **Release v0.2.0 from main, with the hub's three fixes landed first** (2026-11-28, #53): fleet-seatrials#83 pins
  the release that carries #47, but the fleet runs `hub/v0.1.0-volume-minimum` (`d213b89`), v0.1.0 plus fixes main
  lacks: kernel's and eventbus's volumes at 4Gi, Hyperdisk Balanced's minimum (`e6f620b`, `370c702`), the PVC's
  StorageClass read through the API reader, not the confined cache (`e89c0d3`), and stratum's `grpcconfig.member_port`
  (`d213b89`). The four commits cherry-pick onto main cleanly, tests included; then v0.2.0, the minor (main took #30
  after v0.1.3), is tagged on green main and checked against fleet-seatrials' `deploy/bootstrap/` with #83's coop.yaml.
  Open questions: whether `release/0.1` gets the fixes too (v0.1.12), the commits kept or squashed, and whether the
  two hub branches go afterwards. Design on #53.
- **Render the coop's pigeons namespace per tenant** (2026-11-23, #47): with a deployment, `addPigeonsRBAC` grants the
  coop a Role in each tenant namespace, `tac-<deployment>-<tid>`, but the coop's config still takes its one
  `pigeons_namespace` from `services/coop.yaml` (seatrials: `schematic-pigeons`, which nothing creates). Once
  tacplus-dev/coop#17's per-tenant `pigeons_namespaces` is in the pinned contract, `generate` fills it, tenant path →
  namespace, from the same set the RBAC uses (record tenants included). It refuses a coop.yaml that names a namespace
  of its own beside a deployment. Open questions: the key form (`/tenants/<name>` or `/tenants/<tid>`), and whether a
  tenant-owned coop gets only its own entry. Design on #47.
- **Decide what follows the Role's RBAC exceptions on 2026-12-31** (2026-11-17, #40): `security-exceptions.yaml`
  accepts trivy KSV-0056, KSV-0048, KSV-0049 and KSV-0113 on `helm/templates/role.yaml` until 2026-12-31 (Jody's
  decision on #40). KSV-0056 fires on the Role's `services` rule as well as its `networkpolicies` one, so dropping
  `kernel-raft` once tacplus-dev/kernel#42 authenticates kernel's member ports does not clear it: the fleet chart's
  Services still need the right. The other three (workloads, configmaps, secrets) are rights the operator needs for as
  long as it applies the fleet chart. Before the expiry: renew them with a longer expiry, or narrow `networkpolicies`
  (`resourceNames: [kernel-raft]` for all but `create`) once kernel#42 lands and renew the rest.
- **Pin and size the extract-config init container** (2026-11-17, #39): with `config.bundle` the operator's pod runs
  `busybox:latest` to unpack the bundle, a mutable tag with no requests or limits. `trivy config --helm-set
  config.bundle=...` reports KSV-0013 (no image tag) and KSV-0011/0015/0016/0018 (no CPU or memory requests or limits)
  on it. The nightly scan renders the defaults, without a bundle, so it does not see them yet. #41 pinned it
  (`busybox:1.38.0@sha256:a462…`), which closes KSV-0013; small requests and limits would close the rest. The operator
  image itself unpacking the bundle would need no second image, and so no Docker Hub pull, at all.
- **Give the operator's own pod health probes** (2026-11-17, #41): the fleet chart that `pkg/helm/generator.go` renders gives
  every service a liveness and readiness probe, but `helm/templates/deployment.yaml` gives the operator none. `manager.New` in
  `pkg/bootstrap/init.go` also sets no `HealthProbeBindAddress`. A wedged reconciler therefore keeps running unnoticed.
  controller-runtime's `healthz`/`readyz` (`AddHealthzCheck`, `AddReadyzCheck`) behind a probe port the chart names would
  cover it. It would also answer, in Kubernetes terms, what DS-0026 (no Dockerfile `HEALTHCHECK`) is asking for.
- **Tighten existing config directories' modes** (2026-11-11, #29): the operator now creates the config directory and
  every directory in it 0700 and writes its files 0600 (rewritten files are tightened too), but `os.MkdirAll` leaves a
  directory an earlier version made 0755 as it was. A one-shot `chmod` of the config tree in `generate`, or a note in
  the release notes (`chmod -R go-rwx <config>`), would close that for existing installs.
- **Set the operator's metrics bind address on purpose** (2026-11-11, #31): `manager.New` in `pkg/bootstrap/init.go`
  sets no `Metrics`, so controller-runtime's metrics server serves HTTP/1 on its default address, which is how
  GO-2026-6859 (net/http server crash, fixed by Go 1.27.4 in #31) reached the operator's pod. Binding it to what the chart
  scrapes (its `metrics` port), or turning it off if nothing scrapes it, keeps the next net/http server advisory off a
  listener nobody chose.
- **Local clusters reach the gateway by port-forward** (2026-11-06, #22): with no LoadBalancer Service, a kind or Docker
  Desktop cluster no longer gets the gateway on localhost by itself; `kubectl port-forward svc/gateway-edge 8443`
  does it. A note in the local docs (or a dev-only NodePort) if that turns out to bite.
- **Drop the retired-key scrub once every crypto.yaml is rewritten** (2026-10-30, #16): `cryptoHoldsRetiredKeys`
  (pkg/bootstrap/settings.go) makes generate rewrite a crypto.yaml that still holds `pki.kmaker_signing_ca`, so the
  kmaker CA private key leaves existing config dirs. Once every deployment has run a generate with it (after the first
  release that carries #16), the check is dead weight and can go; the proto's `reserved 7` stays.
- **Prune the shared stratum delegate** (2026-11-28, #2): per-tenant Stratum gives each tenant its own `stratum`
  delegate (`/tenants/<t>`, service account `stratum-<t>`), but a kernel.yaml written before it keeps the shared one
  (no tenant_namespace, service account `stratum` in the platform namespace): `EnsureServiceDelegates` never touches a
  delegate of an instance it does not deploy. Nothing runs as that account any more, so it is a /system identity
  nobody uses. #57 adds one more: a kernel.yaml written since #2 keeps restore's `redo` delegate (`/tenants/restore`,
  service account `redo-restore`) beside the new `/system` one. Pruning the delegates of retired instances (these,
  kmaker's before them) would end the class. #7 removes one by name, personalauth's, for the device broker grant it
  held (`retiredDelegates`); a general prune would make that list unnecessary.
- **A tenant's Stratum member count from its own config** (2026-11-28, #2): `topology.stratum_members` is
  deployment-wide because a tenant's configuration is not the deployment's (Jody, 2026-11-03). Once tenant uni-configs
  exist (the huddle is open), each tenant's count comes from there and is uplifted into state, as its seeds are.
- **Zone-aware Stratum backups** (2026-11-28, #2): each tenant's members spread across zones
  (`topologySpreadConstraints`, ScheduleAnyway), but no member knows its zone: `STRATUM_ZONE` is not rendered, since env
  comes from the uni-config and a pod's zone is not in it (Jody, 2026-11-03), so Hazelcast's backups are not zone-aware.
  It matters once a cluster has more than one zone (the hub's PRODUCTION.md).
- **Kernel takes a tenant's Stratum seeds only at boot** (2026-11-28, #2): the seeds ride in kernel's bootstrap tenants
  (kernel#34), so a new tenant or a `stratum_members` change reaches a Stratum only through kernel's config, which rolls
  kernel. Fine while tenants are few; a kernel that re-applies its bootstrap tenants on a config change without a
  restart would make it free.
- **Reconcile tenant-namespace StatefulSets' immutable fields** (2026-11-03, #2): `reconcileImmutableStatefulSetFields`
  (pkg/reconciler) lists the StatefulSets of the platform namespace only. Each tenant's Stratum (#2) is a StatefulSet in
  its tenant namespace (with no volume, so only its selector or serviceName could hit this), where a change to a field
  Kubernetes forbids patching fails the helm upgrade instead of recreating the StatefulSet; the reconciler should walk
  every namespace the chart renders into. (redo was the case with a volume; since #57 it is in the platform namespace.)
- **Retire the auto-upgrade checker, or make it follow release lines** (2026-11-02, #8): `pkg/upgrade` now polls
  `ghcr.io/tacplus-dev/<service>`, but it still selects SeaBeam's tag scheme (`vMAJOR.MINOR.PROTO_PATCH-BRANCH.LOCAL_PATCH`,
  `selectLatest`), which no tacplus-dev release uses (#6: `vMAJOR.MINOR.PATCH`, line tag `MAJOR.MINOR`). Its registry
  credentials still come from the `gitlab-registry` secret, which holds none for ghcr.io (public images need none). Fleets
  pin by release line and image digest (tacplus-dev/tacplus#180), so the poller may simply go. Its `series` field is unused
  since the images lost the `-<series>` suffix.
- **Retire or retarget the GitLab pull secret** (2026-11-02, #8): `gitlab_registry_token` (operator.proto field 14), the
  chart's `registryToken`, and the rendered `gitlab-registry` Secret give pull credentials for `registry.gitlab.com`.
  The operator no longer renders any image from there. This is a contract change (reserve field 14, rename the
  imagePullSecret), so it is not done here.
- **Publish the operator binaries with each release, or drop `upgrade`** (2026-11-02, #8): `schematic-operator upgrade`
  now downloads `schematic-operator-<os>-<arch>` from the GitHub release of tacplus-dev/operator. #6 publishes only the
  image, so the command finds nothing until a release attaches those assets.
- **Retire the one-namespace layout once seatrials has moved** (2026-11-02, #3): without `deployment`, generate still renders
  the fleet into `namespace` (default `schematic`), tenant instances included, with no isolation policies and the operator's
  own chart's ClusterRole. Once fleet-seatrials#4 has moved seatrials to `tac-seatrials`, `deployment` can become required,
  `namespace` reserved, and the legacy branches (`deployment.PlatformNamespace`'s fallback, the operator chart's
  non-deployment templates) go.
- **Prune stale workloads in tenant namespaces** (2026-11-02, #3): the reconciler prunes Deployments the chart no longer
  renders only in the platform namespace. A tenant namespace is deleted with its tenant, but a tenant-owned service dropped
  from `app_services` while the tenant lives leaves its Deployment there until helm's own release diff removes it; check
  that it does, and prune there as well if not.
- **Pull secret in tenant namespaces** (2026-11-02, #3): `gitlab-registry` is rendered only in the platform namespace,
  while tenant pods also name it as their imagePullSecret. Harmless for the public ghcr.io images; it goes with the
  GitLab pull secret proposal above.
- **Node pools and the gateway count in a deployment** (2026-11-02, #3): a deployment may not list the cluster's nodes, so
  its reconciler counts none: `topology.gateway_nodes` must be set (generate refuses 0), and pool placement and the
  PodDisruptionBudgets that come with it are off. Either the cluster pipeline publishes the pool facts into the deployment
  namespace (a ConfigMap), or pools become operator.yaml settings.
- **Watch tenant namespaces too** (2026-11-02, #3; narrowed 2026-11-30, #61, and 2026-12-07, #82): the reconciler's
  cache covers only the platform namespace. What reads a tenant namespace reads it through the API reader instead:
  `reportKeptClaims`, `replaceStuckOldRevisionPods` (#61) and `reconcileImmutableStatefulSetFields` (#82), every
  reconcile. Left: a watch, if those reads every 30 s ever cost the API server too much.
- **Retire the per-service `serviceConfig` delivery** (2026-11-04, #21; it replaces the 2026-11-02 placeholder proposal
  from #3): letsencrypt was its only user and retired with the in-deployment ACME path (tacplus-dev/roadmap
  decisions/certificates-by-pipeline-2026-11-03.md). `serviceSpec.HasServiceConfig` (pkg/helm/generator.go) is set by no
  service now, and `Bundle.ServiceConfigs` (pkg/bootstrap/bundle.go) is always empty except when an older bundle carries
  one. Remove both, or keep them as the generic mechanism and add the missing values.yaml placeholder then. An expanded
  bundle keeps them in `service-configs/` since #83 (`configs/<svc>-service.yaml` before, read still when that
  directory is absent): removing them removes both readings.
- **gateway.yaml `letsencrypt` is no longer read** (2026-11-04, #21): `LoadGatewayOptions` used to accept
  `letsencrypt: true` in services/gateway.yaml as a second switch; it is gone with the mode. gateway's Config has no such
  field, so `BuildKernelConfigProto` already refuses the key as unknown (TestBuildKernelConfigRejectsUnknownServiceKey).
- **Remove the kernel-raft NetworkPolicy when kernel's member traffic is behind the member port** (2026-11-03, #20;
  2026-11-15, #24): `kernelRaftNetworkPolicy` (pkg/helm/generator.go), the one NetworkPolicy the charts render since #24,
  admits only kernel's pods to its Raft port (Ratis's unauthenticated gRPC) and its Hazelcast member port (#30).
  tacplus-dev/kernel#42 moves the Raft traffic behind the authenticated member port and retires the port; once kernel's
  Hazelcast member traffic follows it there, as stratum's did (tacplus#212, stratum#17), the policy and
  `helm.KernelRaftPort` go, and the charts render no NetworkPolicy at all.

## Promoted / declined
- **Render redo as one `/system` instance in the platform namespace** (2026-11-28, #57): promoted 2026-11-27 (hub, with
  Jody's standing agreement; ROADMAP.md), done in #57: `redo` in `tac-<deployment>` under the `/system` delegate; the
  restore tenant stays reserved with its now-empty namespace.
- **Confine kernel's Hazelcast member port to kernel's pods too** (2026-11-03, #20): promoted 2026-11-10 (Jody, roadmap
  suggestion 2026-11-10, decision addendum), done in #30; the live-cluster check is the hub's on dev (#20).
- **Admit the gateway's edge port only from Google's proxy ranges on GKE** (2026-11-06, #22): declined 2026-11-15 by
  Jody's decision of 2026-11-07 (tacplus-dev/roadmap decisions/s2s-never-crosses-tenants-2026-10-31.md, addendum (2)):
  no NetworkPolicies for isolation, so #24 removed the `gateway-edge` policy it would have narrowed. cloud's node
  firewall still admits only Google's proxies.
