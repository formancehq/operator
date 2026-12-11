Formance Ledger is a real-time money tracking microservice that lets you model and record complex financial transactions. It offers atomic, multi-posting transactions and is programmable using Numscript, a dedicated DSL (Domain Specific Language) to model and templatize such transactions.

## Requirements

Ledger versions before `v3.0.0-0` require:

- See the [PostgreSQL configuration](../05-Infrastructure%20services/01-PostgreSQL.md).
- (Optional) See the [message broker configuration](../05-Infrastructure%20services/02-Message%20broker.md).

Ledger versions at or after `v3.0.0-0` require the Ledger Operator and its
`ledger.formance.com/v1alpha1` CRDs, plus cert-manager with its `Issuer` and
`Certificate` CRDs, to be installed in the cluster. They use Ledger v3 native
storage and do not require a PostgreSQL `Database` resource.

## Ledger Object

:::info
You can find all the available parameters in [the comprehensive CRD documentation](../09-Configuration%20reference/02-Custom%20Resource%20Definitions.md#ledger).
:::

```yaml
apiVersion: formance.com/v1beta1
kind: Ledger
metadata:
  name: formance-dev
spec:
  stack: formance-dev
```

## Ledger v3 delegation

Disabling a Stack with an existing Ledger v3 Cluster requests reversible
`Cluster.spec.disabled: true`. The Cluster, its generated `clusterID`, TLS
Issuer/Certificate and retained PVCs remain. The Ledger module removes its
Gateway exposure before requesting suspension, then waits for
`Cluster.status.phase=Suspended` to finish disabling. Internal access may
remain available until the Ledger operator establishes its maintenance barrier.
Enabling the Stack clears the suspension request and waits for the original
members to reach `Running` at the current Cluster generation before applying
new Ledger configuration. Ledger v2
continues to use its existing resource cleanup before waiting for a v3 preview
Cluster alongside v2 to suspend. A blocked stop leaves the Ledger Pods running
without Gateway exposure and reports the safety reason on the Cluster.
The Stack operator refuses to suspend or resume a Cluster it does not control.
During disable, the Ledger v3 readiness condition reports `Suspending` and
`Ledger.status.ready` is false until the Cluster observes its disabled generation.
Once suspension completes, the serving readiness condition is removed,
`LedgerV3Suspended=True` records the state, and `Ledger.status.ready` becomes
true to mark the requested disable operation complete. The suspension condition
is removed when the Stack is re-enabled. If the installed
Cluster CRD discards `spec.disabled`, reconciliation reports an unsupported CRD
error and retains the Cluster. A resume marker keeps pending configuration
changes pinned until the resumed generation is observed; ordinary running
Cluster updates do not pass through this gate.
The gate also holds an externally re-enabled Cluster until its original members
are running. Ordinary reconciliation may re-adopt a Cluster after its Ledger
owner is recreated; suspension and resume still require the current owner UID.
If the Ledger v3 Cluster API is unavailable, disabling still removes owned
workloads and Gateway resources while preserving v3 identity and TLS resources.

Deploy the Ledger v3 CRD and suspension-aware Ledger operator before upgrading
the Stack operator. Do not roll back either operator while a v3 Cluster is
suspended. The Ledger operator rejects hostPath storage and PVC deletion
retention policies for reversible suspension.

When the effective Ledger version is at or after `v3.0.0-0`, the Formance
Operator delegates Ledger provisioning to the Ledger Operator. It creates a
`ledger.formance.com/v1alpha1` `Cluster` with the same name and namespace as the
stack instead of creating the legacy Ledger Deployments, Database, migration
jobs, and CronJobs.

The Ledger Operator generates and commits a random `Cluster.spec.clusterID`
when the shared LedgerConfiguration leaves it empty. Formance reconciliation
preserves that value; an explicit `LedgerConfiguration.spec.cluster.clusterID`
is respected. The `app.kubernetes.io/instance` pod label remains the stack
name for Service and NetworkPolicy selectors and does not follow the random
identity. The resolved ID is visible on the child Cluster and supplies Ledger's
default backup namespace unless a backup `bucketId` is configured.

The Ledger Operator must be installed before the Formance Operator starts so
that the latter can watch `Cluster` resources. If the CRD is unavailable, the
Ledger remains pending and no legacy resources are created.

Automatic in-place migration is intentionally not supported. If legacy Ledger
Deployments or a Database already exist when switching a stack to v3, the
Ledger reports that an explicit migration is required and does not create the
v3 `Cluster`. The reverse transition is guarded in the same way: legacy
resources are not created while a v3 `Cluster` still exists.

MCP, Orchestration, Reconciliation, TransactionPlane, Wallets, and Webhooks
currently support only Ledger versions before `v3.0.0-0`. During a v2 to v3
transition, their custom resources block creation of the primary Ledger v3
`Cluster`, while their existing v2 runtimes keep running. Disable these modules
before completing the Ledger migration.

If a primary v3 `Cluster` is already present with one of these incompatible
module objects, the Operator removes that module's active workloads, jobs,
broker consumers, credentials, and Gateway exposure. It preserves databases,
underlying broker streams, and other durable data for explicit migration or
recovery. This cleanup does not apply to a Ledger v3 preview cluster.

### Ledger v3 preview alongside Ledger v2

For migration preparation, a stack that still runs Ledger v2 can start a
separate Ledger v3 cluster without changing its module version:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-v3-preview
spec:
  stacks: ["formance-dev"]
  key: ledger.v3.preview-version
  value: "v3.0.0-alpha.11"
```

The value must be a Ledger version at or after `v3.0.0-0`. In this
mode, the Operator keeps all v2 Deployments and the v2 Database running, and
creates an isolated v3 `Cluster`. Gateway exposes the preview through:

- HTTP under `/api/ledger/v3`, while `/api/ledger/v2` and the other historical
  Ledger routes continue to target v2;
- gRPC service `ledger.BucketService`, which targets the TLS-enabled v3
  cluster.

The HTTP route is written once per reconcile. It always serves v2 and adds
`/v3` only once the preview is published, so a preview TLS, Cluster, or resume
error does not leave a healthy v2 Ledger inaccessible.

The Operator creates and mounts a cert-manager-managed CA for the Gateway to
verify the v3 gRPC backend. The gRPC route is published only after both the
`Certificate` and its TLS `Secret` are ready.

The preview also satisfies the Connectivity module's Ledger v3 requirement:
Connectivity binds to the preview cluster's gRPC endpoint exactly as it would
to a full v3 Ledger, so both modules can be enabled on a stack that still runs
Ledger v2. Connectivity waits for the preview cluster to be reconciled and
running before provisioning its workload. Removing the Setting closes that
gate again and tears down the delegated connectivity resources.

This preview mode does not start or supervise data mirroring. Mirroring and
client validation remain explicit migration steps. Changing the Ledger module
version to v3 is still blocked while legacy resources exist, even when the
preview cluster is already running. Removing the Setting deletes only preview
resources and routes; Ledger v2 remains active.

The v3 cluster size defaults to three replicas and can be configured per stack:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-v3-replicas
spec:
  stacks: ["formance-dev"]
  key: deployments.ledger.replicas
  value: "2"
```

This is the same setting used by legacy Ledger deployments. Ledger v3 requires
an odd replica count for its quorum: a positive even value is rounded up to the
next odd value (`2` becomes `3`, `4` becomes `5`). If the setting is absent,
Ledger v3 defaults to three replicas. Zero and negative values are rejected.

## Settings (v2.4+)

### Schema Enforcement Mode

Configure the schema enforcement mode for both the Ledger API and worker:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-schema-enforcement-mode
spec:
  stacks: ["*"]
  key: ledger.schema-enforcement-mode
  value: strict
```

### Disable Ledger Scope Optimization

By default, the Ledger skips the `ledger = ?` predicate on read queries when a
ledger is the only one in its bucket (the "alone-in-bucket" optimization). Set
this to `true` to always emit the predicate, as a performance/safety escape
hatch:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-disable-ledger-scope-optimization
spec:
  stacks: ["*"]
  key: ledger.disable-ledger-scope-optimization
  value: "true"
```

## Worker Settings (v2.3+)

Starting with Ledger v2.3, a separate worker process is deployed alongside the main Ledger API. The worker can be configured using the Settings CRD.

### Async Block Hasher

Configure the async block hasher behavior:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-worker-async-block-hasher
spec:
  stacks: ["*"]
  key: ledger.worker.async-block-hasher
  value: max-block-size=500, schedule="0 */5 * * * *"
```

Available fields:
- `max-block-size`: Maximum block size for the async block hasher
- `schedule`: Cron schedule for the async block hasher

### Bucket Cleanup (v2.4+)

Configure the worker bucket cleanup behavior:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-worker-bucket-cleanup
spec:
  stacks: ["*"]
  key: ledger.worker.bucket-cleanup
  value: retention-period=720h, schedule="0 0 * * *"
```

Available fields:
- `retention-period`: Retention period before bucket deletion
- `schedule`: Cron schedule for the bucket cleanup job

### Pipelines

Configure the worker pipelines behavior:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: ledger-worker-pipelines
spec:
  stacks: ["*"]
  key: ledger.worker.pipelines
  value: pull-interval=5s, push-retry-period=10s, sync-period=1m, logs-page-size=100
```

Available fields:
- `pull-interval`: Interval between pipeline pulls
- `push-retry-period`: Retry period for failed pushes
- `sync-period`: Synchronization period
- `logs-page-size`: Number of logs per page

### Worker gRPC network access

The worker runs an unauthenticated gRPC Replication service on TCP port `8081`. The Ledger API calls it at `ledger-worker.<stack>:8081` when `ledger.experimental-exporters` is enabled. The worker binary listens on this port even when the setting is disabled and no `ledger-worker` Service exists.

When `networkpolicies.enabled` is `true` and the Stack has a Ledger, the Operator restricts ingress to the worker:

- The `allow-same-namespace` policy excludes pods labeled `app.kubernetes.io/name: ledger-worker`.
- The `allow-ledger-worker-grpc` policy allows ingress to these pods only from Ledger API pods (`app.kubernetes.io/name: ledger`) in the same namespace, on TCP port `8081`.

The worker has no other inbound port: it pushes telemetry over OTLP and has no probes. Other pods in the Stack namespace, including the Gateway and a Ledger v3 preview, cannot reach the worker.

This is a network mitigation only. The gRPC service has no application authentication. The isolation applies only when `networkpolicies.enabled` is `true` and the cluster CNI enforces NetworkPolicies. Without them, every pod that can reach the worker pod IP can call the service. Restrict that access with your own NetworkPolicies, or enable `networkpolicies.enabled` (see [Settings](../09-Configuration%20reference/01-Settings.md)).
