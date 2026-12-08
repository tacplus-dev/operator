# The uni-config: one document defines a deployment

A deployment is defined by one document, the **uni-config** (#17, Jody 2026-11-01). It says which services run, at which
pins, with which settings, its identity and trust material, the deployment's own sign-in and its secrets. The operator
consumes only that document. No ConfigMap and no other Secret carries a deployment's configuration or secrets, and a pod's
environment holds only what the uni-config says (Jody, 2026-11-02: "I dont mind using env vars. They just need to come
from the uni-config and not be created directly").

The rules behind it are in tacplus-dev/roadmap `decisions/deterministic-deployments-2026-11-02.md` (the known-good
uni-config, its addenda "deployment and tenant uni-configs never mix" and "no magic environment") and
`decisions/skipper-and-admiral-2026-11-01.md` (the 2026-11-19 addenda: the uni-config is the deployment's system side).

## The schema

`operatorv1.UniConfig`, in [proto/services/uniconfig.proto](../proto/services/uniconfig.proto). The version is in the
package name: a change that breaks a deployment's document is a new package (`operatorv2`), never a new meaning for an
existing field. The package is `operatorv1`, not `operator.v1`, because tacplus names the Go package after the proto
package and a dotted name is not a Go identifier.

| Field | What it holds | Where it came from before |
|---|---|---|
| `operator` | the operator's `Config`: topology, FQDN, mode, optional services, `image_digests`, `local_images` | `operator.yaml`, `images.yaml` |
| `services` | each platform or app service's config, keyed by service name, as YAML text | `services/<name>.yaml` |
| `opa_policies` | the OPA entitlements policy: each file under `services/opa/`, keyed by its path | `services/opa/**` |
| `secret_versions` | for each field of `secrets`, the immutable secret version its value is: `projects/<p>/secrets/<s>/versions/<n>` | `secret-versions.yaml` (new) |
| `secrets.crypto` | `crypto.yaml`: the PKI, the shared LLM credential, the registry token | `crypto.yaml` |
| `secrets.oauth_apple_signin_key_p8`, `secrets.mailbox_gmail_service_account_json` | oauth's and mailbox's own `Secrets` fields | the `<svc>-pipeline-secrets` Secrets the pipeline wrote |

Every secret value goes under `secrets`, and every one is named by its version in `secret_versions`. The committed part
carries no secret of the operator's own: `operator.pki`, `operator.llm_credential` and `operator.gitlab_registry_token`
are refused there. `secrets` is one `(spec.sensitive_message)` of strings in this package, so tacplus's generated
`RedactUniConfig` (tacplus-dev/tacplus#274) covers all of it, and a set value must clear a 128-bit entropy floor: a
placeholder such as `REDACTED` or `changeme` is refused, so a redacted view can never be applied.

`deploy.list`, the local development filter of `set-deploy-list`, is not part of a uni-config.

### Nothing of a tenant's

The uni-config is the deployment's. A tenant's settings, sign-in providers and secrets are that tenant's own
configuration, never a field of this document; a tenant reaches the deployment only as derived state (its record, tid
and placement). The `tenants` field that held each tenant's IdP config (`tenants/<name>/oauth.yaml`) is retired, a
document that sets `tenants`, `tenant_configs` or `tenant_secrets` is refused as tenant-scoped, and `assemble` refuses a
config dir with a `tenants/<name>/` directory.

`operator.tenants` and `operator.tenant_ids` still list the tenants and their tids: tenant existence, which the
operator renders into kernel's bootstrap tenants and namespaces. They move to the system tenant's registry
(tacplus-dev/kernel#69) as a change of its own (PROPOSALS.md).

## Record, digest and the redacted view

- **`schematic-operator uni-config record <file|->`** prints the **record**: the document with every secret value
  dropped and every secret version kept. It is non-secret and reproducible: from it and the versions it names, the
  deployment is rebuilt identically. A pipeline keeps it as a **candidate**, and once the deployment's checks pass, as
  **known good**. Promotion and rollback apply a known-good record, with the values of the versions it names, as it is.
- **`schematic-operator uni-config digest <file|->`** prints `sha256:<hex>` of the record's deterministic binary
  encoding. A record and the document applied from it have the same digest, which identifies both.
- **`schematic-operator uni-config show --redacted <file|->`** prints the generated `RedactUniConfig`: each set secret
  value is `REDACTED`, an unset one stays empty, and every version is named. It is deterministic, so two records' views
  diff. It is the only view a person or a model is shown; there is no other `show`.

Every image is pinned by digest (`operator.image_digests`): `validate` refuses a deployment that would deploy an image on
a tag, the chart's own init image included. A dev cluster's `local_images` (a registry of the deployment's own, under
the `local` tag) is the one exception, and such a document is not a known-good record.

## Validation

`schematic-operator validate <file|->` is what the pipeline's `diff` stage runs on the document before apply. It refuses:

- **a tenant-scoped key** (above);
- **an unknown field**, named by its path, wherever it is (`operator.topology.kmaker_nodes (retired)`,
  `secrets.apple_key`). The generated parser would drop it silently, so validate checks every key against the message
  first;
- **a missing secret or secret version**, by its name: `crypto` always, `oauth_apple_signin_key_p8` when an oauth
  provider is a Sign in with Apple provider, `mailbox_gmail_service_account_json` when mailbox's `gmail` is set; a
  secret value no version names; a version that is not immutable (`versions/latest`);
- **secret material in the committed part** (above);
- **a deployment that does not build**: each service's config is checked against that service's `Config` in the
  registry the operator embeds (an unknown service key is named), and the generated configs must satisfy what their
  consumers enforce, as `generate` checks them;
- **an image not pinned by digest**.

`validate --record <file|->` checks a record: the same document checks, with secret versions and no secret value.
Nothing of the document is printed.

## The carrier

One namespaced Secret, **`uni-config`**, in the deployment's namespace. Its single key, `uni-config`, holds the
serialized `UniConfig` with its secrets' values: YAML, JSON or binary proto. A Secret and not a custom resource, because
a CRD is cluster-scoped to install and a deployment has no rights outside its namespace
(decisions/deployments-per-cluster-2026-10-26.md in tacplus-dev/roadmap). A Secret also matches the content.

## The pipeline

The deployment's pipeline (tacplus-dev/fleet-seatrials#28) builds the uni-config in the job's memory from the committed
config dir and the values of the secret versions it names (Secret Manager, tacplus-dev/cloud). It validates it, records
its record and digest (and the redacted view beside them), and applies it as the Secret. It never saves the document
with its values as an artifact and never prints it. The operator offers the assembly:

```sh
schematic-operator uni-config assemble -c deploy/bootstrap \
    --crypto-from-env FLEET_CRYPTO_YAML \
    --secret-from-env oauth_apple_signin_key_p8=FLEET_APPLE_KEY_P8 \
    --secret-from-env mailbox_gmail_service_account_json=CREW_MAIL_SA_KEY_JSON
```

`assemble` reads the config dir: `operator.yaml`, `images.yaml`, `services/`, `secret-versions.yaml` (the committed map
of `secret_versions`), and `crypto.yaml` if it is there. `--crypto-from-env` reads `crypto.yaml`'s content from a
variable instead of a file. Each `--secret-from-env` sets one field of `secrets` from a variable: the job fetched each
named version into it. An unknown field or an unset variable is refused. The YAML goes to stdout, to be piped into
`validate -` and into the Secret, for example
`kubectl create secret generic uni-config --from-file=uni-config=/dev/stdin --dry-run=client -o yaml | kubectl apply -f -`.

A secret or setting changes by a new secret version or a commit, assembled and applied as a new uni-config.

## The operator

The operator chart ([helm/](../helm)) mounts the `uni-config` Secret and runs the operator with
`--uni-config=/etc/schematic/uni-config/uni-config`. It renders no config of its own from helm values, so no secret is
stored in a helm release record, and its pod sets `enableServiceLinks: false` and carries no env: the operator writes its
own chassis bootstrap at tacplus 2.8's fixed `/etc/tacplus/bootstrap.yaml`, naming its kernel token in `k8s_token_file`
(#75). `--home=/tmp` puts the process's and the helm SDK's homes on the `/tmp` emptyDir, as a
flag and not as env.

With `--uni-config`, any command (the in-cluster operator, `generate`, `apply`) parses and validates the document. It
then expands the document into its config directory: `--dir`, which must be empty, or a private temporary one. Every
command works from that directory, and the operator writes its working state (`configs/`, the kernel delegates) there.
The directory is rebuilt from the uni-config at every start and is never a second source. The secret files in it
(`crypto.yaml`, `service-secrets.yaml`) are readable by their owner only. `--uni-config -` reads stdin, so the CLI can
run straight from the pipeline's in-memory document.

The in-cluster operator polls its mounted uni-config. When the pipeline applies a new one and the kubelet refreshes the
mount, the operator restarts and renders from it. Helm then changes only the objects whose content changed, and a pod
rolls only when its own config or secrets changed. Each service's secrets are rendered into that service's own Secret,
`<service>-secrets`, which only that service's pods read. Its content is a checksum on their pod template.

## Environment variables

Every pod the operator renders sets `enableServiceLinks: false` and takes no env wholesale (`envFrom`). Each variable it
does carry is rendered from a uni-config field, or is one the services still read and names what removes it:
`TestEveryPodEnvVarTracesToTheUniConfig` (pkg/helm/pod_env_test.go) fails on any other.

| Env var | Source |
|---|---|
| `SERVICE_ADVERTISE_HOST`, `HOSTNAME` | the pod's cluster FQDN, from `operator.deployment` (or `operator.namespace`) |
| `WEB_ROOT` | `operator.web_root`: dev-only gateway hot reload |
| `PROTO_SERVICES_*_SECRETS_*` | `secrets.*`, through the service's own `<svc>-secrets` Secret, until the services read `SECRETS_PATH` (below) |
| `BOOTSTRAP_CONFIG` | not yet: every pod also has its bootstrap at the fixed `/etc/tacplus/bootstrap.yaml`, where a chassis built on tacplus 2.8 reads it (tacplus-dev/tacplus#262); the variable goes once every service image is built on 2.8 |
| `KERNEL_K8S_TOKEN_FILE` | not yet: a 2.8 chassis reads `Config.k8s_token_file` (tacplus-dev/tacplus#262); it goes once every service image is built on 2.8 and the operator writes that field into each service's config |
| `KERNEL_K8S_TOKEN_AUDIENCE` | not yet: only kernel reads it (tacplus-dev/kernel#93) |
| `JDK_JAVA_OPTIONS`, `GOMEMLIMIT` | not yet: runtime sizing the operator derives; Jody's decision puts it in the uni-config per service (PROPOSALS.md) |
| `POD_NAME`, `NODE_NAME` (downward API) | not yet: the chassis' pod identity, which tacplus still reads from env (tacplus-dev/tacplus#1061) |
| `BLOBSTORE_PEERS` | operator topology and namespace: retained for older blobstore images; newer images also read `Config.peers` (blobstore#10) |
| `NODE_MODE`, `STRATUM_*`, `SERVICE_CONFIG` | gone: `NODE_MODE` had no reader; stratum's seeds are kernel-delivered state (#2); letsencrypt is retired (#21) |
| `SCHEMATIC_OPERATOR_DIR`, `POD_NAMESPACE`, `SCHEMATIC_LOCAL_IMAGES`, `HOME`, `HELM_*_HOME` (operator pod) | gone: `--dir`, the service account's namespace mount, `Config.local_images`, `--home`. The CLI still honours `SCHEMATIC_OPERATOR_DIR` and `SCHEMATIC_LOCAL_IMAGES` from the shell that runs it. |

The check that a fleet's pods carry exactly what their uni-config says is `deploy/checks.sh` in the deployment's
repository (tacplus-dev/fleet-seatrials#28).
