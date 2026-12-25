<!-- Copyright (c) 2026 Jody Scott
     SPDX-License-Identifier: Apache-2.0 -->

# Deployment uni-config

`operatorv1.UniConfig` holds the operator YAML (including image digests), a map of service YAML by name, and OPA policy files by relative path. Its `secrets` message holds the crypto YAML and service credentials. The pipeline supplies all required values and may omit `secret_versions`. If it supplies a nonempty version map, each value needs an immutable entry of the form `projects/<project>/secrets/<name>/versions/<number>`. [Schema](../proto/services/uniconfig.proto)

| Command after `schematic-operator` | Result |
| --- | --- |
| `uni-config assemble --dir DIR` | Reads a config directory and writes the complete YAML, including secrets, to stdout. Pipe this output directly to its consumer. |
| `validate FILE` | Checks an applied document and builds its deployment configs. |
| `validate --record FILE` | Checks the record’s fields and any supplied version metadata. A record must contain no secret values. |
| `uni-config record FILE` | Prints the document with secret values removed and any supplied versions retained. |
| `uni-config digest FILE` | Prints the SHA-256 of the record’s deterministic binary protobuf encoding. The applied document and its record share this digest. |
| `uni-config show --redacted FILE` | Prints YAML with each set secret replaced by `REDACTED`. |

The record digest excludes secret values. Changing only those values while leaving version metadata absent or unchanged produces the same digest. The pipeline must track the exact inputs needed to reproduce a deployment. The operator watches the complete applied document for changes.

Use `-` for `FILE` to read stdin. Assembly reads optional `secret-versions.yaml` alongside `operator.yaml`, `images.yaml` and `services/`. It can read secret values from `crypto.yaml` and `service-secrets.yaml`, or from job variables named by `--crypto-from-env` and repeatable `--secret-from-env FIELD=VARIABLE`.

Validation reports unknown fields by path and marks retired fields. It requires crypto with a root CA, an Apple key for a configured Apple provider, and a Gmail service account when mailbox has a non-null top-level `gmail`. Generated validation rejects placeholders and secret values below 128 bits of estimated entropy. The public operator and service YAML may contain no non-empty `client_secret` at any depth. Operator PKI, LLM credentials and the registry token belong in `secrets.crypto`.

Every deployed container image, including init containers and local images, needs a digest. The chart's own init containers (config-select, secrets-file) run `helm.InitImage`, busybox 1.36.1 pinned by digest (#17 step 4), so a document whose service images are all pinned validates.

Standalone Redo is retired. Remove `operator.redo_storage_class` and `operator.runtime_memory.redo_limit_mib` before validating a fresh fleet. Both fields are reserved. Stratum journals to each member's own claim.

Workload runtime limits come from `operator.runtime_memory`. The JVM uses `kernel_heap_mib`, `eventbus_heap_mib` and `stratum_heap_mib` for the respective maximum heaps. Set `java_initial_mib` to give each configured heap an initial size. Sizes are unsigned integers in MiB. Omitted or zero limits leave runtime tuning unset. The operator rejects a heap smaller than its initial size and a budget at or above its container limit. An absent runtime_memory block triggers a startup warning. At cutover, deploy the matching operator image and budgeted configuration together. Do not start an older operator with a document containing the new field.

Which images a document deploys is the document's alone. The operator part's `local_images` selects locally built images (`<value>/schematic/<service>:local` when the value contains `/` or `:`, else `schematic/<service>:local`) and an `Always` pull; unset, the chart names the released `ghcr.io/tacplus-dev/<service>`. A digest in `image_digests` replaces the tag either way. The generator reads no `SCHEMATIC_LOCAL_IMAGES` from its environment, and the operator's chart passes none, so the same document renders the same images in a local shell and in a pod. Fleet assembly must provide the setting explicitly: whatever builds the document for local images writes `local_images` into `operator.yaml` before `uni-config assemble`. A pipeline that only exports the variable now gets released images.

Top-level `tenants`, `tenant_configs` and `tenant_secrets` are refused, as is a `tenants/` directory during assembly. The fleet still uses `operator.tenants` and `operator.tenant_ids` when kernel refuses access to its records. Both remain accepted pending Jody’s answer to Q2 on tacplus-dev/operator#17 and the move tracked by tacplus-dev/kernel#69.

The persistent `--uni-config FILE` flag expands the document before the command runs. The operator itself (no subcommand) starting in a pod first applies the full `validate` check; a subcommand, and the operator run outside a pod, only parse the document. An explicit `--dir` must be new, empty or a previous expansion. Each file is `0600` and each directory is `0700`. With no `--dir`, the operator creates a private temporary directory and removes it on command exit. In-cluster mode checks a file input every 30 seconds and stops its manager when the bytes change.

## Public root CAs

`public-roots.pem`, beside `operator.yaml`, is the fleet's curated set of public root CAs (tacplus-dev/tacplus#1300). Assembly copies it verbatim into `public_root_certs`, and expansion writes it back. The operator renders it into every service's bootstrap file as `grpcconfig.Config.public_root_certs`, one entry per certificate. A service's typed HTTP client trusts exactly that set when its config sets `pub_default_certs` (`load_pub_default_certs()`). Kernel's bootstrap is a `kernel.Config`, which has no such field: kernel names its external CAs in `root_certs`.

The file may hold only `CERTIFICATE` blocks, blank lines and `#` comment lines (for a provenance header). It is limited to 16 certificates and 16,384 bytes: every pod's bootstrap file carries the set, in the Helm values and its ConfigMap, all in one release Secret. Any other block, stray text, PEM headers, or a block that is not one DER certificate fails assembly, validation and generation. An expired root fails nothing: `uni-config assemble` warns of it on stderr and carries the set as it is, and the chassis skips the root at boot with a warning. Refusing an expired root is the fleet's roots-file check, on the pull request that changes the file, so a root that expires never blocks an unrelated deploy. Without the file, every service gets an empty set.

## How the chart loads fleet configuration

The pipeline assembles the complete fleet document and writes it to the `uni-config` key of the `uni-config` Secret in the operator namespace. Apply the Secret before starting the operator. Keep the document out of Helm values and release history.

The chart mounts the Secret read-only and passes `--uni-config=/etc/schematic/uni-config/uni-config`. Kubernetes requires the Secret and key to mount the volume. The operator refuses an unreadable document, and one that fails the full `validate` check, before it expands anything, as it does for a document read through the Secret API. The chart rejects legacy `config.*` and `operator.localImages` values before Helm stores a release. Remove those arguments and set `local_images` in the assembled operator settings. Do not reuse values from a legacy release. The operator expands the document into the pod's temporary working directory (`--dir=/config/uni-config`) on each start. That directory is a child the operator creates inside the `/config` `emptyDir`: root owns the volume's root, so the operator cannot set its mode.

To update the fleet, replace the document through the pipeline. After Kubernetes projects the update, the operator checks the file every 30 seconds. When the bytes change, the operator runs the same validation as startup. A valid replacement triggers a restart. An unreadable or invalid replacement leaves the current process running on its previous configuration. A new process validates the mounted document again and cannot start while it remains invalid. Restore the last valid document through the pipeline before restarting the pod. The operator warns on rejected content without logging the document.

## Kernel version prerequisite

The chart mounts kernel's bootstrap at the fixed `/etc/tacplus/bootstrap.yaml` and does not set `BOOTSTRAP_CONFIG` on kernel pods. This requires a kernel image built from tacplus-dev/kernel `315f45abe9c31305f9f8dee19acad872f35349a0` (the commit fleet `f94cad8` pins) or later, whose `Bootstrap` reads that fixed path unless `-c` names another and ignores `BOOTSTRAP_CONFIG`.

That kernel also reads `Config.k8s_service_account_audience` for projected service account tokens. The chart uses its generated default `schematic-kernel` and no longer supplies `KERNEL_K8S_TOKEN_AUDIENCE`.

Deploying an older kernel with this chart is unsupported. A kernel that depends on `BOOTSTRAP_CONFIG` to find its bootstrap no longer receives it from the chart. The operator does not check the kernel image's version, so the pipeline must pin a kernel at or after that commit in `images.yaml` before it applies this chart.

## Bound Kernel volumes

For a new deployment with one Kernel, pin a Kernel that supports `Config.installation`. In `services/kernel.yaml`, the pipeline supplies `installation.installation_id` and `installation.volume_id` from the independently verified installer receipt. The latter is the persistent volume UID. Both must be nonzero lowercase UUIDs. Keep `cluster_id` separate.

Retain both values on restart. The chart requires a ReadWriteOncePod claim and mounts the installer-owned `kernel-installation` marker read-only. The marker alone supplies the phase. Rendering never creates or promotes it. The binding leaves tenant ownership unchanged. Supply it before the first render because the claim template is immutable.

## Tenant ownership after installation

`cmd/fresh-install` marks the Helm release `schematic` with `tacplus.dev/ownership: fleet-v1` and sets `tenant_namespace_deployment` in Kernel's bootstrap. Kernel receives the declared tenants' workloads. Ordinary reconciliation returns an ownership error before namespace synchronization on every attempt to take over this release. An installation receipt alone does not select this mode.

Before rollout, verify how tenants approved after installation will receive workloads. Their bundles are absent from the initial bootstrap. For shared Coop, also verify that the cluster pipeline installs the `deploymentproxy-tenant-jobs` ClusterRole and configures DeploymentProxy to bind it to ServiceAccount `coop` in the platform namespace for each tenant. The fresh chart omits the legacy `coop-pigeons` grants.

### Taking over a legacy fleet

Only a legacy `fleet-v1` release with no `tenant_namespace_deployment` can be taken over. The in-cluster operator's first upgrade adds the tenants' workloads and leaves an ordinary release. It does so only from the installer's deployed revision, in the same namespace and on the same release line, once it has read kernel's tenant records (the release of a kernel that refuses the read is not taken over), and when `installation.installation_id` and `installation.volume_id` in the document equal those the installed kernel runs with. There is no way back, and the `apply` command still refuses the installer's release. If the first upgrade fails, the operator tries it again under the same conditions, and one cut short is applied again after five minutes. Never `helm rollback` to the `fleet-v1` revision: that deletes the tenants' workloads and with them their Stratum volume claims.

The installer's source document carries no binding, so give the ordinary document the installer's: add both values to `services/kernel.yaml` before starting the operator. Without them the operator refuses the release. Otherwise start it from the document that was installed, with its delegates and certificates in it. The operator mints a certificate the document lacks, and unlike the installer it adds no missing delegate, so an incomplete document changes the kernel's configuration and restarts it. A repair of the kernel image in between requires the repaired digest in that document (see below): the takeover renders the document's image.

## Correcting a failed kernel image

`fresh-install repair <pins.json>` replaces the kernel image of a fresh installation, before or after the takeover, without contacting kernel. Like `install` it runs as a protected pipeline job that is the only writer of the release. Its pins (`repairPins` in `cmd/fresh-install/repair.go`) name the installation as its receipt records it, the current Helm revision and image, and the approved digest in the same repository. `project_id` and `pipeline_id` are the repair job's own. `install_project_id` and `install_pipeline_id`, both required, are the installing job's, as in the receipt, so the repair may run in another GitLab project than the installation did. It writes only the kernel StatefulSet and the Helm record, and deletes `kernel-0` if that pod is not Ready and still has the old image. It passes once `kernel-0` runs the corrected revision. Tenant objects are not written, even where they differ from the chart.

Do it in this order:

1. Scale the Deployment `schematic-operator` to zero and wait until its pods are gone. A running operator may still hold the previous document. While kernel is down it leaves the release alone, but once the repaired kernel answers it would put the failed image back.
2. Pin the approved digest as `image_digests.kernel` in the document and apply the `uni-config` Secret.
3. Run the repair, then check that `kernel-0` becomes Ready on the approved digest.
4. Scale the operator up again. It renders the image the repair installed, so it has nothing to change for kernel.

The repair refuses while an operator Deployment in the fleet's namespace has replicas or a pod of it exists, and when the `uni-config` Secret is missing or does not name the approved image. Without an in-cluster operator, step 2 still applies: the next deployment renders that document. If the job is interrupted, retry it in the same pipeline with the same pins. It waits, up to its deadline, until an update that was cut short is five minutes old and then applies it again. Keep the operator stopped until the repair has passed, because it would roll such an update back.

The repair starts from a deployed revision. If the latest revision is neither that one nor an attempt of the same repair, it refuses. Each attempt that reaches Helm adds a revision, and the repair adds at most nine to the pinned one. When the ninth has failed too, it refuses for good, and correcting the release needs a reviewed decision outside this command. It also refuses to go on when, after its own update, the live kernel StatefulSet has another image than the release: something else wrote it.

## Personal account signups

Set `people_signups_paused: true` in `services/kernel.yaml` to pause personal account creation. Existing accounts can still sign in. The default is false. A change takes effect when Kernel starts with the updated fleet document. The chart no longer mounts a runtime override ConfigMap.

## OPA version prerequisite

Before starting this operator image, pin an OPA image that uses the same generated bootstrap path as the chassis. This also applies to an image-only upgrade on an older chart. The operator binary renders the OPA workload each time it reconciles. Regenerate OPA with a compiler that exposes Go `grpcconfig.ConfigPath()`. The fleet mounts the policies at `/etc/tacplus/bootstrap.yaml`. Older OPA images use `BOOTSTRAP_CONFIG` to locate those policies and would skip loading them. The operator no longer sets this variable for any workload. Validation checks image digests but cannot establish which bootstrap paths the image supports.

## Blobstore is not in 3.0

The current blobstore does not ship in 3.0: it is being redesigned (tacplus-dev/operator#105). The operator renders no blobstore workload, Service, port or config. Its fields `operator.optional_services.blobstore`, `operator.topology.blobstore_nodes` and `operator.runtime_memory.blobstore_limit_mib` are reserved: validation refuses them as retired, so remove them from the document before cutover. A legacy `operator.yaml` read without a uni-config drops them. A cluster that ran blobstore keeps its volume claims `data-blobstore-0` and `data-blobstore-1` when the StatefulSet goes (the reconciler warns about kept claims and deletes none): delete them in the platform namespace once their data is no longer needed.

## No built-in people tenant in 3.0

Kernel 3.0 has no built-in `people` tenant and no fixed tid `00000001` (tacplus-dev/kernel#142). A fleet that signs persons in declares its personal identity tenant: one `operator.tenant_types` entry with `personal_identity: true`, `singleton: true` and `protected: true`. It lists that type's one tenant in `operator.tenants`, named after the type, with its own `operator.tenant_ids` entry, and types it in `operator.tenant_typing`. Without such a type, kernel mints no personal token, and the generated OPA grants (`services/opa/grants/static.rego`) hold no role `person` rule. `init-opa`, `approve-tenant` and `sync-tenant-rules` render that rule only while the type is declared, and remove it when it is not. Deploy refuses a `static.rego` that still holds the generated rule without the type: run `init-opa`, or `sync-tenant-rules` for any tenant, to remove it.

There is no in-place upgrade from a fleet that ran the built-in tenant: deploy 3.0 fresh. The operator refuses a deployment that still holds the built-in tenant instead of deleting the tenant's namespace and claims. It refuses kernel records that hold tid `00000001`, a `TenantNamespace` with tid `00000001` in the platform namespace, and a `kernel.yaml` that still carries a `/tenants/people` delegate with tid `00000001`, or with no tid when `operator.yaml` gives `people` none. Each error names the fresh deploy. An `operator.yaml` that lists `people` with no tid or with tid `00000001` fails validation.

## Upgrade and rollback

Do not upgrade the operator image on its own. A reconcile without `operator.runtime_memory` removes the previous explicit runtime limits. To preserve the old settings, supply `kernel_heap_mib` (512), `eventbus_heap_mib` (1024), `stratum_heap_mib` (1024), `java_initial_mib` (128), and `redo_limit_mib` (400) in the new document. Confirm the rendered settings before cutover.

Chart 0.2.0 removes the legacy values. Before upgrading, retain the previous pipeline inputs and pinned images privately. Verify the image prerequisites above, all configured memory budgets and the size of the assembled Secret data (at most 1 MiB). A bare operator invocation inside a Kubernetes CI pod performs full validation when both Kubernetes service host and port are present. Use the validation subcommand for a preflight check.

Pause reconciliation and stop the old operator before applying the new Secret. An old pod restarting beside the Secret and legacy values can refuse to start. Hand off service Secret ownership and upgrade the chart without reusing the old values. Confirm that the operator loads the document and the services load their policies before resuming reconciliation.

For rollback, stop the new operator first. Restore the previous pipeline's ownership of service credentials and its matching configuration and image set. Remove the new document mount and its Secret before starting the previous chart with the saved legacy values. A Helm rollback alone leaves the new Secret in place. Older Helm revisions can still contain crypto material. Restrict access to this history and use the deployment's rotation and history retention procedures.

## Service credentials

For fleet OAuth providers the pipeline supplies `--secret-from-env oauth_provider_client_secrets=PROVIDER_SECRETS`. The variable is a JSON object mapping exact provider names to client secret strings. The generated document stores each under `secrets.oauth_provider_client_secrets[provider name].client_secret`. Keep the variable and document out of logs and artifacts. When using version metadata, supply the immutable version of the complete map under `secret_versions.oauth_provider_client_secrets`.

Every enabled provider using client secret authentication requires one entry. Skip disabled providers, federated clients and providers with an Apple signing key. The operator refuses duplicate names and unused entries. It joins these values into the kernel's private fleet configuration. The public record omits them. Tenant sign-in settings remain in the tenant API.

On the UniConfig path the operator writes the OAuth Apple key and, when enabled, the mailbox Gmail credential directly to the corresponding `<svc>-pipeline-secrets` Secret before installing or upgrading the workloads. The existing init container turns that Secret into `/etc/tacplus/secrets.yaml`. Removing a credential from the document clears its key for the enabled service. Each consuming pod template carries a checksum of its own keys so a credential change rolls only that service.

Disabling mailbox stops reconciliation of its Secret. To retire a Gmail credential, remove the Gmail configuration and key while mailbox is enabled, verify the key was cleared, then disable mailbox.

Stop separate pipeline writes to these keys when switching to UniConfig. Legacy deployments continue to use pipeline-managed Secrets. Dry runs show the rollout checksums and never write the Secrets. Pipeline assembly is tracked by tacplus-dev/fleet-seatrials#28.
