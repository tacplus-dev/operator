<!-- Copyright (c) 2026 Jody Scott
     SPDX-License-Identifier: Apache-2.0 -->

# Deployment uni-config

`operatorv1.UniConfig` holds the operator YAML (including image digests), a map of service YAML by name, and OPA policy files by relative path. Its `secrets` message holds the crypto YAML and service credentials. Each value has an immutable entry in `secret_versions` of the form `projects/<project>/secrets/<name>/versions/<number>`. [Schema](../proto/services/uniconfig.proto)

| Command after `schematic-operator` | Result |
| --- | --- |
| `uni-config assemble --dir DIR` | Reads a config directory and writes the complete YAML, including secrets, to stdout. Pipe this output directly to its consumer. |
| `validate FILE` | Checks an applied document and builds its deployment configs. |
| `validate --record FILE` | Checks the record’s fields and required versions. A record must contain no secret values. |
| `uni-config record FILE` | Prints the document with secret values removed and their versions retained. |
| `uni-config digest FILE` | Prints the SHA-256 of the record’s deterministic binary protobuf encoding. The applied document and its record share this digest. |
| `uni-config show --redacted FILE` | Prints YAML with each set secret replaced by `REDACTED`. |

Use `-` for `FILE` to read stdin. Assembly reads `secret-versions.yaml` alongside `operator.yaml`, `images.yaml` and `services/`. It can read secret values from `crypto.yaml` and `service-secrets.yaml`, or from job variables named by `--crypto-from-env` and repeatable `--secret-from-env FIELD=VARIABLE`.

Validation reports unknown fields by path and marks retired fields. It requires crypto with a root CA, an Apple key for a configured Apple provider, and a Gmail service account when mailbox has a non-null top-level `gmail`. Generated validation rejects placeholders and secret values below 128 bits of estimated entropy. The public operator and service YAML may contain no non-empty `client_secret` at any depth. Operator PKI, LLM credentials and the registry token belong in `secrets.crypto`.

Every deployed container image, including init containers and local images, needs a digest. The chart's own init containers (config-select, secrets-file) run `helm.InitImage`, busybox 1.36.1 pinned by digest (#17 step 4), so a document whose service images are all pinned validates.

Top-level `tenants`, `tenant_configs` and `tenant_secrets` are refused, as is a `tenants/` directory during assembly. The fleet still uses `operator.tenants` and `operator.tenant_ids` when kernel refuses access to its records. Both remain accepted pending Jody’s answer to Q2 on tacplus-dev/operator#17 and the move tracked by tacplus-dev/kernel#69.

The persistent `--uni-config FILE` flag expands the document before the command runs. An explicit `--dir` must be new, empty or a previous expansion. Each file is `0600` and each directory is `0700`. With no `--dir`, the operator creates a private temporary directory and removes it on command exit. In-cluster mode checks a file input every 30 seconds and stops its manager when the bytes change.

## In the cluster: the `uni-config` Secret (#17 step 4)

The in-cluster operator (its chart's pod: `POD_NAMESPACE` set, run without `--uni-config`) reads a Secret named `uni-config` in its own namespace, key `uni-config` (the serialized document), with one GET through the API at start. The Secret is never mounted. Its chart's Role grants `get` on `secrets` with `resourceNames: [uni-config]`, in the operator's namespace only. If that namespace also hosts the fleet, Helm's Secret write permissions apply to `uni-config` there too. A deployment's operator (`operator.deployment` set) gets its Role from the deployment's pipeline, which must grant the same `get`.

- **Absent** (NotFound): the operator runs from the chart's `config.*` exactly as before. The chart renders the same bytes.
- **Present**: the Secret is the deployment's only source. It is checked as `validate` checks it (the deployment builds, every image pinned by digest), then expanded into `/tmp/uni-config` (the pod's `/tmp` emptyDir; `0700`, files `0600`, replaced whole at each start). The operator logs one line naming the Secret and the record's digest. It polls the Secret by GET every 30 seconds and exits when the content changes or the Secret is gone, so the container restarts on the new document. The services then roll through their own config checksums.
- **Present beside `config.*`**: refused at start, naming each `config.*` value that is set (`config.settings` and `config.crypto` when non-empty, `config.images` when set, `config.bundle` when anything else is in the config directory). Nothing is merged and nothing is compared. Install the chart without `config.*`, or delete the Secret.
- **Invalid or unreadable**: refused at start. Errors name the field (an unknown field, a missing required secret; an unknown key under `secrets` that is not field-shaped is reported as `secrets.<unnamed key>`) or the Secret and the HTTP status, and never a value. A Forbidden, a timeout or a missing in-cluster API is not treated as absent.

Pipeline assembly is tracked by tacplus-dev/fleet-seatrials#28. Pods still receive service secrets through the step 2 path, which turns the `<svc>-pipeline-secrets` Secret into `/etc/tacplus/secrets.yaml`.
