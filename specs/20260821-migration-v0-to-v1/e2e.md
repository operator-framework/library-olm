# E2E Test Strategy — OLMv0 → OLMv1 Migration

This document tracks the implemented portion of the Phase 8 E2E plan from
[validation.md](validation.md). It uses deterministic fixture scenarios for migration and
rejection paths, real-operator smoke scenarios, COS supersession, and an in-cluster Job that
verifies ServiceAccount authentication.

The suites install experimental OLMv1 because migration requires its COD and COS APIs. The
system-managed namespace scenario uses the same profile, so standard-profile availability is
not a migration gap. Dependency and APIService fixtures verify intentional compatibility
refusals, not features this library is expected to implement.

## Test environments

### COD transition

The library API dependency and COD CI controller both use commit `a2b85064875b`.
The handoff test checks that the ownerless migration COD
has `app.kubernetes.io/managed-by: operator-controller` before CE creation and
retains the label and COD UID after adoption.
Migration COS revisions carry `app.kubernetes.io/managed-by: object-controller`.
The handoff test checks this value on the initial revision and on
the COD-generated catalog revision. Unit tests reject missing COD prerequisites; the COD controller stamps its own generated revisions.

Unit regressions cover definitive create rejection recovery, terminal rollout
diagnostics, and rollback retries with dangling references to verified COD UIDs.

Migration always creates a COD named after the CE. Missing, deleting, unestablished,
or unreadable COD CRDs block migration before OLMv0 mutations. No direct-COS fallback exists.
COD migration requires the COD API/controller and the COD-backed CE applier merged in
operator-controller PR #3058. The library's pinned API dependency alone does not
install that controller. Unit tests exercise creation, preflight, readiness and
rollback ownership and invalid-template diagnostics. The existing handoff scenario
also checks COD identity preservation, CE ownership of the COD, and COD ownership
of all revisions. Only the initial revision uses `None`; every subsequent revision
must use `Prevent`, including any intermediate revisions during handoff.
The `migration/test-e2e-cod-rollback` target now automates those rollback assertions and
collects CLI coverage. A separate CI job builds and installs operator-controller from
pinned commit `a2b85064875b25dccc9f0d8ecdbb1b2d4c041abf`, then runs the handoff and
rollback targets. Default suites also build this pinned controller from source,
using upstream build targets and the experimental installer. Docker, Git, Python 3, and
`envsubst` must be available locally. Setup loads the built images into a new
kind cluster or an existing cluster without OLM installed. Live setup also
installs upstream's `operatorhubio` ClusterCatalog and waits for it to serve;
the catalog-migration test uses its resolved image digest. Fixture setup skips
that public catalog and uses the locally built fixture catalog.

COS/COD are experimental: only the current typed `inlineManifest`/`secretRef`
entries are supported. There is no conversion of older experimental resource
schemas. Setup refuses clusters containing OLM namespaces or COS/COD APIs,
including partial installations. Teardown deletes the entire Kind cluster named
by `E2E_CLUSTER_NAME`, including all its workloads. Use a dedicated cluster name
for E2E runs; do not point `E2E_CLUSTER_NAME` at a cluster you need to keep.
Before repeating setup, run:

```bash
E2E_CLUSTER_NAME=<cluster-name> make migration/e2e-teardown
```

Fixture rollback verifies
restoration, not OLMv0 reconciliation, because fixture clusters have no OLMv0
controllers.

The covered targets verify revision encoding, COD adoption, and workload-preserving
rollback. Rerun them against the pinned controller whenever updating the API dependency.

### Existing suites

| Suite | Cluster | Catalog content | Purpose |
|---|---|---|---|
| `fixture` | kind + OLMv1 + OLMv0 CRDs only (no OLMv0 controllers) | Committed OLMv0-install snapshots and a locally built FBC served by an in-cluster TLS registry | Deterministic migration and rejection coverage without a remote catalog. |
| `real-operator` | separate kind cluster with OLMv0 + OLMv1 | OLMv0's installed OperatorHub catalog | Covers V5.2–V5.6 plus cleanup, healthy rollback, and remigration (V5.8). V5.7 upgrade remains a gap. |
| `in-cluster-job` | fixture cluster | A replayed ecr-secret-operator installation | Proves both CLIs authenticate and migrate using only a Pod ServiceAccount. |

The live suite intentionally follows the upstream `operatorhubio` catalog tag.
Quay removes superseded catalog manifests, so pinning its resolved digest does not
provide a durable test input. The catalog-creation test uses the currently resolved
digest and reports failure if that content disappears during the run. Use fixture
suites for reproducible catalog content. Setup waits for object-controller,
operator-controller, and catalogd on every run. Controller builds fix image names
to match generated manifests, regardless of caller image overrides.

Pin controller versions and installers in CI; the public live catalog above is an
explicit exception. The fixture
registry's `latest` tag is private to the disposable cluster and rebuilt from committed inputs on
every setup. The default bootstrap pins OLMv0 to `v0.46.0`, OLMv1 to commit `a2b85064875b`, and kind to
`v0.33.0` with the digest-pinned Kubernetes `v1.37.0` node image; CI should
mirror those release artifacts and override the URLs when it cannot access GitHub. The job inputs
are the kind node image, OLMv0 manifest URL and digest, operator-controller source commit, and (only for the smoke suite) the catalog image/package/channel/CSV
version. The fixture catalog is constructed from committed snapshots on every fixture-cluster
setup, so it does not rely on a retained Quay digest or a mutable external catalog tag.

## Bootstrap

1. For the live suite, run `make migration/e2e-setup` to create (or use an empty) an isolated kind cluster named `library-olm-e2e` using
   [`test/e2e/migration/kind-config.yaml`](../../test/e2e/migration/kind-config.yaml), exporting an explicit
   Kind-generated kubeconfig at `.kubeconfig/library-olm-e2e`. `E2E_KUBECONFIG` is only
   an optional override for that generated output path.
2. Live only: apply the pinned OLMv0 quickstart manifest and wait for both `olm-operator` and
   `catalog-operator` deployments to be Available.
3. Live only: build and install the pinned experimental operator-controller and wait for its deployment,
   catalogd, cert provider, and required CRDs to be established.
4. For the fixture suite, run `make migration/e2e-fixture-setup` to create (or use an empty) the separate
   `library-olm-fixture-e2e` cluster and generate `.kubeconfig/library-olm-fixture-e2e`. This
   path applies OLMv0 CRDs without installing OLMv0 controllers, installs the pinned experimental
   operator-controller release, builds bundle and FBC images from committed snapshots, publishes
   them over TLS to the in-cluster fixture registry, and applies the fixture `CatalogSource`.
   The registry certificate is issued by OLMv1's `olmv1-ca`; publishing uses the CA and an HTTPS
   port-forward, not an insecure HTTP registry connection.
5. The fixture test migrates the `CatalogSource` with `migrate-catalogs-v0-to-v1` and waits for
   the resulting `ClusterCatalog` to become `Serving=True`.
6. Before each fixture scenario, reset the relevant migration resources and replay the
   selected snapshot into its named namespace. On failure, collect namespaced resources and
   events, cluster-scoped migration objects, and available controller logs under
   `artifacts/e2e`.

The upstream projects currently provide a checked-in OLMv0 quickstart manifest and an
operator-controller kind/E2E installation flow. This repository owns version pinning and
the combined-cluster compatibility check rather than copying either project's mutable
installer. See the [OLMv0 quickstart manifest](https://github.com/operator-framework/operator-lifecycle-manager/blob/master/deploy/upstream/quickstart/olm.yaml)
and [operator-controller E2E guidance](https://github.com/operator-framework/operator-controller/blob/main/AGENTS.md).

## Fixtures

The committed fixture inputs capture steady-state OLMv0 installs for three real packages:
`ecr-secret-operator`, `external-secrets-operator`, and `redis-operator`. Each snapshot has its
OLMv0 resources, namespaced resources, CRDs, and any preinstall ServiceAccount needed for replay.
Fixture setup turns those inputs into bundle images and an FBC image using `crane`, then publishes
them to a TLS registry in `migration-e2e-registry`. The in-cluster `CatalogSource` points at that
registry; fixture replay never installs an OLMv0 controller and never pulls an OperatorHub catalog
from Quay.

This is deliberately a snapshot test, not a synthetic operator catalog. Unit tests cover many
individual compatibility and recovery boundaries. Fixture E2E now also runs a four-state batch,
thirteen acknowledgment/refusal cases, and explicit cross-namespace migration alongside the
three baseline snapshot conversions. Catalog edge cases and large-payload/shared-resource E2E
scenarios remain in the target matrix below; PRs #64 and #70 added catalog-edge and large-bundle
unit coverage, respectively.

## Scenario matrix

This is the target matrix derived from `validation.md`, not a claim that every row is implemented.
The currently implemented coverage is described in the Fixtures and CI sections.

| Validation IDs | Scenario | Required assertions |
|---|---|---|
| V1.1, V1.2, V1.3, V3.1–V3.7 | Baseline fixture migration | `check`, dry-run showing the prepared ClusterExtension name, COD rollout completion and availability before CE creation, CE `Installed=True`, field mappings, CE backups/audit, Sub/CSV cleanup. |
| V4.7 | Cross-namespace fixture migration | Target namespace is created with copied PSA/SCC labels; source Deployments are scaled to zero before target creation; CE and rendered Deployment use the target; collected source Deployment is removed while the source namespace remains. |
| V4.7 | Acknowledged live namespace deletion | A real OLMv0 installation is converted with `--acknowledge-namespace-delete`; after CE installation in the target namespace, OLMv0 finalizes the CSV and the source namespace is deleted. |
| V4.8 | System-managed namespace fixture migration | Against the experimental controller profile, verify the explicit opt-in omits `spec.namespace`, migration imports the prepared bundle-metadata namespace into its COS, the catalog COS takes ownership, OLMv1 manages the target Deployment there, and source copies are removed. Unit tests verify unsupported CRDs reject the mode before mutation. |
| V1.4, V3.18 | Rollback and remigration | Refusal without acknowledgment for installed CE; a name-only rollback uses that ClusterExtension; a Subscription lookup fails when no annotated target matches or more than one matches; CE/COS deletion and Subscription restoration with acknowledgment; preserved Deployments lose OLMv1 ownership metadata, retain their UIDs, and are adopted by new COS revisions on a second conversion; on-disk backup files exist before deletion. |
| V1.5, V4.1 | Conflict cleanup | CE stays; Subscription and OLMv0 artifacts are removed; shared OperatorGroup is retained. |
| V1.6–V1.8, V2.10 | Batch and argument behavior | Four-section ordering; only Eligible converts; a live batch stops on the first failure unless `--continue-on-error` is set; `convert --all --dry-run` reports a per-target error and continues; a Subscription named `check` works. |
| V2.1–V2.9, V4.3–V4.5 | Eligibility matrix | One test per incompatibility, expected reason, no mutation on refusal, acknowledgment flips only soft cases. |
| V2.11 | Non-image source refusal | A non-image CatalogSource referenced by the Subscription or selected by an InstallPlan bundle lookup remains ineligible even if another ClusterCatalog serves the package; conversion leaves OLMv0 resources untouched. |
| V3.8–V3.11, V3.13–V3.17, V3.19–V3.20 | Catalog migration | image, poll interval, priority, unsupported source, dedup/adoption, overflow, fresh-reference deletion checks, and image/name conflicts. |
| V3.12, V4.2, V4.6 | Collection and adoption | Deployment config survives an OLMv1 upgrade, shared CRD adoption succeeds, and large payload uses Secrets. |
| V5.1–V5.9 | Real-operator smoke | Bootstrap, install a pinned AllNamespaces operator, catalog migration, conversion, upgrade, rollback, and four-state batch scan. |

PR #74 added fixture acceptance cases for V2.11, dependent warnings (V4.4), command-named
Subscriptions (V1.8), and DeploymentConfig mapping (V3.12), plus a live four-state batch with
two eligible operators (V5.9). The fixture and live CI jobs run these cases.

## Test implementation and coverage

The focused `make migration/test-e2e-recovery-cleanup` fixture target tests
`cleanup-recovery` after COD adoption. It previews exact CE annotation keys,
checks refusal without rollback-loss acknowledgment, removes backups, checks
that rollback is then unavailable, and retries optional metadata cleanup. The
target uses the same fixture cluster and contributes CLI coverage in CI.
`cleanup-recovery` edits ClusterExtension annotations only. It preserves the
`migrated-from-subscription` provenance marker and leaves COD templates and COS
revisions untouched so cleanup does not trigger another rollout.

Use Go's `testing` package with `testify`-free polling helpers and `client-go` against the
kind kubeconfig. Tests are in `test/e2e/migration`, protected by the `e2e` build tag so `make migration/test-unit`
remains unit-only. The test process invokes the built CLIs for command behavior; it uses
the Kubernetes client only for setup and assertions. Every wait has a bounded timeout and
prints current objects/events on timeout.

Live setup waits for the source InstallPlan to reach `Complete` before checking CSV health.
`AtLatestKnown` alone does not prove installation has finished. The live namespace-deletion
scenario also enforces this prerequisite when invoked directly, and failure diagnostics include
both OLMv0 controller logs to identify installations racing the cutover.

The operator CLI routes single conversion through `Migrator.Migrate`, preview through
`Check` and `Gather`, and rollback/cleanup through `Rollback` and `Cleanup`. Gather
returns the prepared ClusterExtension name that Migrate would create. A rollback
or cleanup request that supplies only a ClusterExtension name uses that name.
A request that also supplies a Subscription checks the migrated-from annotation,
including when the explicit name is the Subscription name. An invalid explicit
name can resolve to its sanitized form, such as `ext-3scale-operator`. Fixture
refusal tests exercise the public check and preview paths before any mutation; live
tests exercise the same public conversion and recovery paths against OLMv0.
`Migrator.Progress` emits typed step/status events to the CLI, including warnings
and failures; consumers should not parse message text to infer progress state.
The operator CLI defaults to human-readable output. Use `--output=jsonl` on
`check`, `convert` (including `--dry-run`), `rollback`, or `cleanup` to stream
one JSON object per line. Records have a `type` (`progress`, `scan`, `check`,
`dry-run`, `result`, or `error`); progress records include `step`, `status`,
`command`, and, for single-operator work, `target`.
For example, `migrate-operators-v0-to-v1 convert my-operator -n operators
--dry-run --output=jsonl` emits a structured preview without raw resource data,
followed by a completion result record. A successful convert names the created
ClusterExtension in text, including the `rollback` command, and in the JSONL
result field `data.clusterExtension`.
The catalog CLI also accepts `--output=jsonl`; its records use the same progress,
result, and terminal-error envelope. Each catalog result includes its per-source
outcome (`created`, `adopted`, `skipped`, `error`, or `dry-run`), reason, and notes.
Library callers receive typed progress through `CatalogMigrator.Progress` and can
use `migration/pkg/clioutput` for text or JSONL rendering.
Both CLIs fail on text or JSONL progress-write errors. Operator unit tests cover
the first structured error, text-write failure, and a failed batch result rather
than a success result. They also cover the `--ce-name` hint when every generated
target name is taken. Catalog unit tests cover text and JSONL failures even when
the result set is empty. These output tests do not need a cluster.

`make migration/test-e2e-fixture-matrix` runs only deterministic fixture scenarios. `make
migration/test-e2e-live-matrix` runs only the real-operator smoke scenarios. Both use the
Kind-generated kubeconfig by default and require their cluster to have been bootstrapped first.
Both commands write diagnostics below `E2E_ARTIFACTS` (default: `artifacts/e2e`).

The migration binaries run outside the Go test process, so E2E coverage is collected separately.
E2E CLI binaries are built with `go build -cover`, and coverage-producing E2E targets write data
under `artifacts/e2e/coverage`. `make migration/test-unit` writes the unit profile under
`artifacts/coverage`; after the E2E suites have run, `make migration/report-coverage-all` merges
their profiles and displays the combined result. `make migration/test-coverage-all` reruns unit
tests before displaying that report. The in-cluster Job is intentionally uninstrumented and does
not contribute coverage. Combined unit and coverage-producing E2E profiles are reported for
`migration/pkg/...` inspection. The previously stated 80% figure is informational; no
percentage will be enforced by Make, CI, or the Phase 8 exit criteria.

## CI status

The `migration-test` workflow runs unit coverage, fixture E2E, live-operator E2E, the
in-cluster Job E2E, COS-supersession E2E, and pinned COD handoff/rollback E2E as independent jobs. Unit, fixture,
live, COS-supersession, and COD tests publish coverage inputs; a dependent coverage job displays
their combined report. The Job intentionally does not upload diagnostics or coverage artifacts.

The supersession check is deliberately separate from the conversion matrix. With the pinned
experimental controller, migration creates revision 1 with collision protection `None`;
the protected handoff and ClusterExtension creation produce newer revisions with
collision protection `Prevent`. The check requires initial migration and catalog
completion, preserves ownership assertions, and permits intermediate protected revisions.

## CI rollout

The live matrix's `TestMigration` verifies conflict cleanup and rollback. Cleanup retains
operator Deployments, CRDs, OperatorGroups, and the ClusterExtension, while orphan-deleting
the conflicting primary CSV and removing its OLMv0 artifacts. The injected conflict uses
manual approval to prevent an automatic install from racing cleanup. Its unapproved test-only
InstallPlan is removed before rollback; the original source InstallPlan is retained.
An unacknowledged rollback
preserves CE backup annotations and COS revisions; an acknowledged rollback starts CE orphan deletion while retaining its backup with a rollback finalizer, then must remove all
CE/COS management, including revision annotations on preserved workloads, and restore the original Subscription spec before releasing that finalizer. It then waits for an `AtLatestKnown` Subscription,
a `Succeeded` CSV, and available Deployments within ten minutes. The test then runs `convert` again, waits for the new CE to install, and checks that the same Deployment UIDs have revision annotations and controller references to new COS revisions. Unit tests additionally verify
orphan deletion policies, preservation of unrelated revisions, revision-list preflight failures,
and recovery creation/reconciliation failures without changing the backup. Conflict-cleanup
regressions cover CSV discovery without Subscription status, refusal to remove shared or
mismatched-package CSVs, and propagation of discovery/deletion errors. Failure artifacts
include OLMv0 Subscriptions, CSVs, InstallPlans, OperatorGroups, and OperatorConditions, and
rollback timeouts identify the resource and reconciliation state still blocking recovery.

After `make migration/e2e-fixture-setup`, run `make migration/test-e2e-batch`
to exercise four-state `check --all`, non-mutating `convert --all --dry-run`, and
conversion of Eligible operators only (V1.6/V5.9). The target replays a fresh
ecr-secret fixture and collects CLI coverage in `coverage/fixture/batch`; the fixture
CI job runs it and includes its data in combined coverage. Unit tests inject
multiple conversion/preview failures to verify stop-on-error, continuation, and
nonzero results after partial failure (V1.7). A dry-run preview reports each failure,
including a legal name that is already planned, and continues. Unit tests also verify that batch
classification applies acknowledgment flags and rejects `-n` or `--ce-name` with `--all`.

`make migration/test-e2e-live-batch` repeats the four-state selection check with
Redis and external-secrets installed by OLMv0 and three isolated state markers.
This avoids the ecr-secret bundle’s invalid custom-resource sample in repeated
conversions; ecr-secret remains covered by the live migration matrix. It asserts
that both eligible operators are selected and converted. It has its own
CLI coverage directory and runs in the live CI job.
The live batch and fixture acceptance targets verify that their kubeconfig
identifies the corresponding Kind cluster before deleting any test resources.

`make migration/test-e2e-acceptance` replays the ecr-secret snapshot separately for
four focused cases: non-image CatalogSource refusal before mutation (V2.11),
dependent-operator warnings during check, dry-run, and conversion (V4.4),
conversion of a Subscription named like a CLI command (V1.8), and full
deploymentConfig mapping into both the ClusterExtension and operator Deployment
(V3.12, except post-upgrade persistence). Each case contributes CLI coverage.

After `make migration/e2e-fixture-setup`, run
`make migration/test-e2e-acknowledgments` for V2.1–V2.10, including V2.1a. Each of thirteen cases
replays the ecr-secret snapshot independently. Soft checks cover scoped target
namespaces, a namespace selector, OperatorCondition usage, OLMv0 API access,
a scoped ServiceAccount, Subscription state, and CSV phase. Each refuses
conversion without the matching flag (including an unrelated-flag attempt),
accepts a non-mutating preview with the correct flag, then converts and verifies
the CE's audit annotation. Dependency properties, APIServices, generated dependency
Subscriptions, missing catalog packages, and CSVs without AllNamespaces support remain blocked even with all soft
acknowledgments enabled. Refusals preserve source Subscription/CSV/OperatorGroup
identity and content and create no CE/COS. The fixture CI job collects each case's
instrumented CLI coverage under `coverage/fixture/acknowledgments`, automatically
included by `make migration/report-coverage-all`.
Dry-run now runs readiness, compatibility, and catalog resolution rather than
previewing an operator that actual conversion would reject.

After `make migration/e2e-fixture-setup`, run `make migration/test-e2e-backup`
for V3.18. Three independently replayed ecr-secret cases verify that dry-run
does not write files; successful conversion creates the requested directory
and preserves source GVK, identity, spec, and status in Subscription,
OperatorGroup, CSV, and associated InstallPlan YAML; and a deterministic disk
write failure warns but still installs the CE with authoritative backup annotations.
An impersonated read-only user can inspect resources and port-forward catalogd,
but cannot delete the Subscription: the CLI reaches that denial only after all
backup files exist, with source resources and OLMv1 management unchanged.
An extra associated plan is saved; an unrelated plan is excluded. Unit tests
cover each filesystem failure, private file permissions, optional resources,
exact manifest GVKs, snapshot isolation, informational plan-list failures, and
same-name plans from different namespaces. Fixture CI collects
CLI coverage under `coverage/fixture/backup`, included in combined reporting.

1. The `migration-test` workflow runs unit coverage, fixture E2E, live-operator E2E, COS
   supersession E2E, COD handoff/rollback E2E, and the in-cluster Job E2E independently. Unit, fixture, live,
   and COD rollback tests collect CLI coverage; COS and COD handoff collect direct `migration/...` package coverage. A
   final job merges all of those profiles and displays the total report.
2. Run all jobs for pull requests, merge queues, and pushes to `main`. The fixture,
   live-operator, COS-supersession, COD handoff/rollback, and in-cluster Job suites are required merge gates.
   Preserve diagnostics and coverage artifacts for every coverage-producing suite; the focused
   in-cluster Job check uploads neither.
3. Retry only provisioning/image-pull failures once; never retry a failed assertion automatically.

## Run order

Run each suite independently from the repository root. The live and fixture suites use
different Kind clusters and kubeconfigs.

### Unit tests

`make migration/test-unit` is fully independent of E2E setup: it does not create or contact a Kind
cluster, require a kubeconfig, or run files behind the `e2e` build tag.

```bash
make migration/test-unit
```

### Live-operator tests

This suite creates its own live environment with OLMv0 and OLMv1. The matrix installs each
operator through OLMv0 and deletes it as an OLMv1 extension afterward.

```bash
make migration/e2e-setup
make migration/test-e2e-live-matrix
make migration/test-e2e-live-batch
make migration/test-e2e-live-namespace-delete
make migration/e2e-teardown
```

### Fixture tests

This suite uses a separate cluster containing OLMv1 and OLMv0 CRDs, but no OLMv0
controllers. It replays the committed OLMv0 snapshots.

```bash
make migration/e2e-fixture-setup
make migration/test-e2e-fixture-matrix
make migration/test-e2e-batch
make migration/test-e2e-acceptance
make migration/test-e2e-acknowledgments
make migration/test-e2e-backup
make migration/test-e2e-cross-namespace
make migration/test-e2e-system-managed-namespace
E2E_CLUSTER_NAME=library-olm-fixture-e2e make migration/e2e-teardown
```

`migration/test-e2e-live-matrix` installs each package through OLMv0 itself, so neither
`migration/e2e-install-v0` nor `migration/e2e-snapshot-v0` is part of the normal run order.

### Optional snapshot refresh

Snapshots in `test/e2e/migration/fixtures/snapshots/` are committed test data. To deliberately update that
baseline, use a live cluster before running its migration matrix:

```bash
make migration/e2e-setup
make migration/e2e-install-v0 E2E_OPERATOR=all
make migration/e2e-snapshot-v0 E2E_OPERATOR=all
git add test/e2e/migration/fixtures/snapshots/
git diff --cached
git commit --signoff -m 'test: refresh OLMv0 operator snapshots'
make migration/e2e-teardown
```

For a single package, replace `all` with its name from `test/e2e/migration/operators.tsv`, for example
`make migration/e2e-install-v0 E2E_OPERATOR=redis-operator`. Snapshot capture must occur while the
operator remains OLMv0-managed. Fixture CI never captures snapshots, so it can run
independently and in parallel with the live suite.

### In-cluster Job test

This focused test is independent of coverage collection. After fixture setup, it uses the fixture
cluster, builds and loads a locally built, uninstrumented image into Kind, then runs catalog and operator migration
from a Job using projected ServiceAccount credentials (with a test-only `cluster-admin` binding).
It intentionally retains the Job namespace for log inspection; the next invocation removes it
before creating a fresh Job.

```bash
make migration/e2e-fixture-setup
make migration/test-e2e-in-cluster-job
E2E_CLUSTER_NAME=library-olm-fixture-e2e make migration/e2e-teardown
```

Readiness reporting includes lightweight COS and COD API availability checks; these are diagnostic, not a guarantee that a later write will succeed. Operator migration uses COD and requires the experimental COD API. Gather (including CLI dry-run) and migration validate the prepared revision with a strict server-side dry-run create before removing OLMv0 management. Validation and creation share the same revision and Secret-reference builders; dry-run does not persist revisions or packed Secrets. The API server validates schema, admission, and permissions, but does not run controller-level validation of referenced workloads. Rollback permits verified newer sibling handoffs while retaining resource-UID, owner, and management-label checks.

Setup refuses existing OLM namespaces or APIs, including partial installations. Run `E2E_CLUSTER_NAME=<cluster-name> make migration/e2e-teardown` before repeating setup. It installs the pinned controller from scratch and waits for the revision APIs, object-controller, operator-controller, and catalogd. Test targets reuse the prepared cluster without invoking setup.

The live namespace-deletion target uses Redis. The ecr-secret-operator bundle includes a custom-resource sample with `spec.aws_iam_secret`, which is absent from its CRD schema and can block OLMv1 preflight in a new namespace. Ecr-secret-operator remains in the live migration matrix; the focused Redis scenario preserves all source-namespace deletion and label-transfer assertions.

Rollback persists verified resource identities and UIDs on the restored Subscription before deleting the CE backup. Remigration includes still-unowned retained resources (including catalog-generated RBAC) omitted from the OLMv0 inventory; missing resources are skipped, replacements and newly controlled resources are rejected, and normal collection is deduplicated.

Revision collision observations during COD rollout are retried within the existing timeout. Only current-generation completion and availability allow migration to continue; persistent collisions fail with the controller diagnostic and retain staging resources.


### Recovering a handoff that stopped before CE creation

Migration stores the original Subscription and OperatorGroup specs on its retained
staging resource using the same backup annotations as the CE. These annotations
are written with resource creation, before any rollout wait or handoff can fail,
and are propagated to COD-generated revisions. This does not depend on `--backup`.

Export the retained COD before removing any staging resources. If the COD is no
longer available but an orphaned COD-generated COS retains the migration backup
annotations, export that revision instead. Failed COD creation does not leave a
directly staged COS: this migration path creates revisions only through a COD.

```bash
kubectl get clusterobjectdeployment "$ce_name" -o json > staging.json
# Alternative: set cos_name to the orphaned COD-generated revision retaining the backup.
# kubectl get clusterobjectset "$cos_name" -o json > staging.json
jq -e '
  .metadata.annotations as $a |
  ($a["olm.operatorframework.io/migrated-from-subscription"] | split("/")) as $source |
  {apiVersion: "operators.coreos.com/v1alpha1", kind: "Subscription",
   metadata: {namespace: $source[0], name: $source[1]},
   spec: ($a["olm.operatorframework.io/migration-subscription-backup"] | fromjson)}
' staging.json > subscription-recovery.json
jq -e '.metadata.annotations["olm.operatorframework.io/migration-operatorgroup-backup"] | fromjson' staging.json > operatorgroup-spec-recovery.json
```

Exporting does not restore OLMv0. Before restoring the Subscription, stop the target
controllers, release their workload ownership, and verify the source namespace and
OperatorGroup are usable; otherwise OLMv0 and OLMv1 could reconcile concurrently.
The ordinary rollback CLI requires a CE and does not automate this pre-CE recovery.
Library callers can decode the saved spec into `Backup.Subscription` and use
`RecoverFromBackup` after safely releasing the target. Keep the exported files until
recovery has succeeded.

After capturing the backup and before removing OLMv0 management, validate the staging COD with its recovery annotations. Reject a candidate whose total annotation size exceeds Kubernetes' 256 KiB limit before creating it.

### Protected COD-only handoff

Migration creates a COD with `None` and without its CE-adoption label, waits for
initial rollout completion and availability, then enables `Prevent` and clears
permissive phase/object overrides in a guarded patch. After the protected rollout
completes, a separate guarded patch enables CE adoption before creating the CE. Failed or uncertain handoffs preserve staging resources.
The protection-only template update may create an intermediate protected revision.

`make migration/test-e2e-cos-supersession` also runs
`TestCODProtectedRolloutCollision`, which verifies that a later COD rollout refuses
an unrelated existing object. Both cases collect package coverage and run in the
existing handoff CI jobs. Unit regressions cover readiness, identity changes,
patch conflicts, uncertain patch outcomes, and refusal to create a CE on failure.

COD-only migration waits for the protected staging rollout to complete after changing the template to `Prevent`, before creating the ClusterExtension. Stale initial-generation readiness must not authorize catalog handoff.
