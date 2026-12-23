## Requirements

Formance Connectivity requires:
- **Ledger v3**: Connectivity ingests double-entry transactions into the stack ledger through its gRPC API. The effective Ledger version must be a semantic major v3 version. Ledger v2 migration previews and opaque development references are not supported because they do not select the primary v3 topology.
- **Gateway**: Connectivity reaches the Ledger gRPC API through the stack gateway. The Operator waits for a Gateway on the stack before it provisions the delegated resource.
- **Ledger operator**: its Credentials CRD and controller must support `spec.superuser`. Install the compatible Ledger operator and CRD before deploying this Operator.
- **Connectivity operator**: the module delegates the actual workload to a `connectivity.formance.com/Connectivity` resource; the Connectivity v1 CRDs (`v1.0.0-alpha.1` or later) must be installed on the cluster.
- **PostgreSQL** (optional): see [PostgreSQL storage](#postgresql-storage-optional).

## Connectivity Object

:::info
You can find all the available parameters in [the comprehensive CRD documentation](../09-Configuration%20reference/02-Custom%20Resource%20Definitions.md#connectivity).
:::

```yaml
apiVersion: formance.com/v1beta1
kind: Connectivity
metadata:
  name: formance-dev
spec:
  stack: formance-dev
```

The Operator provisions the delegated resource bound to the stack ledger, and exposes the combined Core tenant API through the `connectivity-api` Service and the stack gateway under `/api/connectivity`. The delegated resource receives:
- the in-cluster gateway address `gateway:8080` as its Ledger gRPC address. The gateway listener serves h2c, so no `ledgerTLS` is set. The gateway routes `ledger.BucketService` to the ledger and handles the ledger TLS itself.
- an Ed25519 credential registered on the ledger. The gateway forwards it unchanged to the ledger, which verifies it.

The tenant API uses the Core image and pull secrets. Use a Connectivity
Operator that renders Admin, worker and HTTP roles in one Core Deployment.

## Connectivity TLS

The Stack Operator reconciles a namespaced cert-manager issuer, CA and Admin
serving certificate for each Connectivity installation. cert-manager writes the
serving key and certificate to the `connectivity-admin-tls` Secret in the stack
namespace. The certificate covers `connectivity-admin.<stack>.svc.cluster.local`.
Set the delegated Connectivity Operator's `adminTLSSecret` registration input
to `connectivity-admin-tls` so Core mounts the serving Secret.

Once the Admin serving certificate verifies against the stack CA, the Stack
Operator publishes the public CA as `ca.crt` in a same-namespace, immutable
`connectivity-ca-<digest>` Opaque Secret. This Secret and the delegated
Connectivity resource have the same Stack Connectivity controller owner.
The delegated `spec.tls.caSecretRef` references the CA for Admin RPCs and
Core-to-connector TLS. Connector serving certificates can use the namespaced
`connectivity-admin` Issuer with their own Service DNS names. The CA signing key
stays in the issuer's TLS Secret. Earlier public CA Secret versions remain
available until the Stack Connectivity owner is deleted.

Install the delegated Connectivity CRD with `spec.tls.caSecretRef` and roll out
an operator that consumes it before deploying this Stack Operator. The Stack
Operator keeps the tenant route closed while the CRD or verified CA projection
is unavailable. Before removing the global Admin trust bundle, verify an
authenticated Admin request and a Core-to-connector TLS connection with the
delegated reference. Ledger TLS and PostgreSQL binding are provisioned separately.

## PostgreSQL storage (optional)

Connectivity Core uses PostgreSQL storage only when the stack resolves a `postgres.connectivity.uri` Setting. The `postgres.*.uri` wildcard also matches. Without such a Setting, the Operator creates no `Database` and leaves `spec.storage` and `spec.serviceAccountName` unset on the delegated resource.

When the Setting resolves, the Operator:
1. reads the `connectivity.formance.com` Connectivity CRD. If its served `v1alpha1` schema lacks a field the configuration needs (`spec.storage.postgresql`, plus `spec.storage.postgresql.auth.password` for an inline password, or `spec.serviceAccountName` and `spec.storage.postgresql.aws.iam` for IAM), the Operator creates no `Database`, logs the reason, and reports a `ConnectivityStorage` condition with reason `StorageUnsupported` naming the missing fields. The module stays ready and Connectivity runs without PostgreSQL storage.
2. when a ServiceAccount is configured, copies it into the stack namespace through a `ResourceReference` named `<connectivity>-connectivity-service-account`, and waits for it.
3. creates a `Database` for the `connectivity` service, like the other modules, and waits until it is ready. Until then the module reports `StoragePending`.
4. writes `spec.storage.postgresql` from the ready `Database`:

| `spec.storage.postgresql` field | Source |
|---|---|
| `host`, `port` | URI host and port; `port` defaults to `5432` |
| `database` | the provisioned database name (`<stack>-connectivity`) |
| `additionalArgs` | URI query without the Operator parameters (`secret`, `awsRole`, `secretCredentialsEncoding`); `disableSSLMode=true` becomes `sslmode=disable` |
| `auth.usernameSecretKeyRef`, `auth.passwordSecretKeyRef` | `?secret=<name>`: the `username` and `password` keys of that Secret |
| `auth.username`, `auth.password` | inline `user:password` in the URI, URL-decoded |
| `aws.iam`, `auth.username` | a configured ServiceAccount (see below): IAM authentication with the inline URI username; a URI without an inline username is rejected |
| `connectionPool` | `modules.connectivity.database.connection-pool`: `max-open` → `maxOpenConns`, `max-idle` → `maxIdleConns`, `max-idle-time` → `connMaxIdleTime`, `max-lifetime` → `connMaxLifetime` |

Connectivity Core passes Secret values to PostgreSQL as is, so a `?secret=` Secret must hold the raw username and password, as with `secretCredentialsEncoding=raw`. URL-encoded values are not decoded. An inline password is stored in plain text in the delegated resource; use `?secret=` to keep it in a Secret.

The Core ServiceAccount is the `modules.connectivity.service-account` Setting when it resolves, otherwise `aws.service-account`. The Operator projects its name to `spec.serviceAccountName`. Supply the ServiceAccount with the stack label and grant it catalogue read access separately. The optional `aws.service-account` Setting enables PostgreSQL IAM for both the provisioner and Core. In IAM mode the Core ServiceAccount must carry the IAM role annotation. A module-specific ServiceAccount on a password-authenticated stack preserves password authentication. Both keys apply only with PostgreSQL storage.

The Operator does not run a migration Job and does not set `autoUpgrade`: Core migrates its schema itself by default. `Database` deletion and the `clear-database` Setting behave as for the other modules. Removing the Setting removes `spec.storage` and `spec.serviceAccountName` from the delegated resource but keeps the `Database`.

## API authentication

When the stack has an **Auth** module, the `connectivity-api` is protected like the other stack modules: it validates OIDC bearer tokens against the stack auth issuer. Without an Auth module on the stack, the API runs unauthenticated.

The public gateway route is exposed only after the Operator has verified that the delegated API Deployment and Service match the desired authentication state, including an explicitly unauthenticated state. The route is temporarily revoked while that rollout is changing or cannot be verified, so the module fails closed at the cost of brief API unavailability during those transitions.

During reconciliation, the Operator may adopt same-name ownerless delegated Connectivity and Ledger Credentials resources by setting the expected controller reference, after which it manages their desired state and lifecycle. A resource already controlled by another object is rejected. During teardown, direct reads delete only resources whose controller ownership matches the current Connectivity chain; resources that are foreign-owned or ownerless at that point are preserved. Deletes use UID preconditions so a same-name replacement cannot be removed accidentally. This contract also applies to the scoped Ledger credential.

## Ledger credential

The Operator provisions a cluster-scoped `ledger.formance.com/Credentials` named `connectivity-<stack>`, selected onto the stack's ledger Cluster with `spec.selector.matchLabels[formance.com/stack]`, with superuser mode disabled and exactly the scope set Connectivity's ingestion path requires:

- `ledger:ReadAccount` — cursor `GetAccount`
- `ledger:WriteLedger` — `CreateLedger`, `SaveNumscript`
- `ledger:WriteIndexes` — `CreateIndex` for each profile index (Ledger v3.0.0-rc.6 and later)
- `ledger:ExecuteNumscript` — mapped stored or dynamic scripts in the same `Apply` batch as the cursor
- `ledger:WriteMetadata` — plugin metadata actions and cursor save in `Apply`
- `ledger:WriteQuery` — `CreatePreparedQuery`
- `ledger:ReadQuery` — `AnalyzeNumscript` before provisioning stored templates

The scope list is owned by the integration contract (see the [Ledger capability matrix](https://github.com/formancehq/connectivity/blob/main/docs/architecture/core/ledger-capabilities.md)); it is not configurable through the Connectivity CRD and follows the scopes enforced by the supported Ledger version. The delegated binding uses the supported `spec.auth.keyIdSecretKeyRef` and `spec.auth.secretKeyRef`, referencing `key-id` and `seed.hex` in the same Ledger-distributed Secret, with `spec.auth.subject=connectivity`. Reconciliation replaces the auth map to remove old inline or bundle fields. The Connectivity operator watches both Secret keys and restarts Core when either changes. The Operator creates no credential bundle or additional signing Secret.

An existing Credentials with RC.1 scope names (`ledger:AccountRead`, `ledger:LedgerWrite`, `ledger:TransactionWrite`, `ledger:MetadataWrite`, `ledger:QueryWrite`), the previous five canonical scopes without `ledger:ReadQuery`, the six-scope set with `ledger:WriteTransaction` instead of `ledger:ExecuteNumscript`, the previous six canonical scopes without `ledger:WriteIndexes`, or superuser grants converges to the canonical spec on the next reconciliation, retaining its key ID and distributed Secret. After any credential update, the Operator waits for `status.phase=Ready` and `status.observedGeneration` to match `metadata.generation` before proceeding with delegation. This status confirms credential distribution; Ledger Cluster reconciliation applies the grants separately. Coordinate this change with [Connectivity #595](https://github.com/formancehq/connectivity/pull/595) and its [Ledger #2634](https://github.com/formancehq/ledger/pull/2634) prerequisite. The Operator replaces `ledger:WriteTransaction` with `ledger:ExecuteNumscript`; older Core versions that claim `ledger:WriteTransaction` or submit `CreateTransaction` are incompatible with the new exact grant set. Deploy a compatible Connectivity Core that emits scoped tokens with these scopes before narrowing the registered key; older Core versions that emit `superuser=true` will fail authentication after the change. Before releasing this Operator change, exercise the migration with an existing credential against a real Ledger, verify continued ingestion and denial of unrelated privileges, and record the exact Core, Operator and Ledger revisions. Kubernetes readiness alone does not prove authorization.

### Migrating RC.1 scope names

Coordinate this Operator with a Connectivity Core that claims the canonical scopes above and a Ledger version providing the `ExecuteNumscript` action required by Connectivity #595. RC.2 scope names alone do not establish action compatibility. A Core that still claims the RC.1 names cannot authenticate with a key narrowed to the new scopes; the canonical Core cannot use RC.1's granular authorization contract. Existing manually supplied credentials and bundles must be migrated by their owner as well.

Reconciliation updates `Credentials.spec.scopes` in place and waits for its new observed generation. Before resuming ingestion, verify that the Ledger Cluster controller has applied the seven canonical grants to the existing registered key, then exercise a real authenticated provisioning and ingestion call. Credentials readiness alone confirms distribution and does not prove that the registered Ledger grants have converged. Preserve the existing key and Secret; scope updates do not require key rotation. Rolling back to an Operator that omits `ledger:ExecuteNumscript` removes that grant on reconciliation and prevents mapped script execution; omitting `ledger:ReadQuery` also prevents stored-template provisioning.

If Ledger reports authorization errors, check the Credentials' current observed generation, `spec.superuser=false`, the seven scopes, the registered key grants, and the deployed Core token behavior. A version or scope mismatch requires compatible Core/Operator versions. A rollback must restore matching Core token claims, Operator-desired grants and Ledger authorization semantics together; rolling back only the scope list can interrupt ingestion. Any rollback to a superuser-producing Operator widens privileges and requires deployment approval.

The Stack Operator checks the single-replica Core Deployment before opening
the public route. The container runs `serve` with the Admin, worker and API
roles. Its literal `AUTH_ENABLED`, `AUTH_ISSUER` and `AUTH_CHECK_SCOPES` values
must match `spec.api.auth`. The ClusterIP `connectivity-api` Service must
select that workload and target its HTTP port. The route stays revoked with
`ConnectivityAPIPending` until the rollout and these checks pass.

Connectivity currently accepts only the stack's primary auth issuer. Additional issuers configured through the `auth.issuers` Setting are not propagated to `connectivity-api`, so tokens issued exclusively by one of those additional issuers are rejected.

Scope enforcement (`connectivity:read` / `connectivity:write`) follows the platform convention and is enabled by default when authentication is enabled. To disable it explicitly, use the standard check-scopes Setting:

```yaml
apiVersion: formance.com/v1beta1
kind: Settings
metadata:
  name: connectivity-check-scopes
spec:
  key: auth.connectivity.check-scopes
  value: "false"
  stacks:
    - "*"
```
