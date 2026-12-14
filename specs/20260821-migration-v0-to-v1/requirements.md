# Requirements — OLMv0 → OLMv1 Migration

Synthesized from the "OLMv0 to OLMv1 Migration" RFC,
[OCPSTRAT-2693](https://redhat.atlassian.net/browse/OCPSTRAT-2693), and design review.
Requirements are labeled `R1`–`R10`; [validation.md](validation.md) traces each to a
verifiable check.

API groups referenced:
- OLMv0: `operators.coreos.com/v1alpha1` (`Subscription`, `CatalogSource`, `ClusterServiceVersion`, `InstallPlan`), `operators.coreos.com/v1` (`OperatorGroup`, `Operator`, `OperatorCondition`)
- OLMv1: `olm.operatorframework.io/v1` (`ClusterExtension`, `ClusterObjectSet`, `ClusterCatalog`)

---

## R1. Functional requirements

**R1.1 — Library API.** A Go package exposes, at minimum:
- `ScanAll(ctx)` → all OLMv0 `Subscription`s classified into the four `OperatorStatus` states (R1.3), including a per-operator catalog-availability check.
- `Check(ctx, opts)` → run all readiness & compatibility checks for one operator; no cluster mutations.
- `Gather(ctx, opts)` → collect and return everything that would be migrated, including the prepared ClusterExtension name; no cluster mutations (backs the CLI `convert --dry-run`). A Subscription name that ClusterObjectDeployment rejects is replaced with the same sanitized name `Migrate` would create.
- `Migrate(ctx, opts)` → perform the full migration (phased, with recovery); backs the CLI `convert`. The target name is resolved before OLMv0 resources are deleted.
- `Rollback(ctx, opts)` → restore an operator to OLMv0 management. A caller that supplies only a ClusterExtension name uses that name. A Subscription lookup uses the migrated-from annotation. No match, or more than one match, is an error. An explicit name is honored even when it equals the Subscription name, and it must be annotated for that Subscription.
- `Cleanup(ctx, opts)` → finish a partial migration (Conflict state). It resolves the ClusterExtension with the same rules as `Rollback`.
- A separate catalog-migration API for `CatalogSource` → `ClusterCatalog`.
  `CatalogMigrator.Progress` uses the same typed `ProgressEvent` callback as operator migration;
  its existing per-source result slice remains the authoritative outcome report.

**R1.2 — CLI command surface.** Two binaries. `migrate-catalogs-v0-to-v1` (with
`--dry-run`) migrates catalogs. `migrate-operators-v0-to-v1` follows a kubectl/`oc`-style
verb-plus-target model: every action is a verb subcommand taking either an operator name
**or** `--all`. Because the target is an argument, an operator named `check`/`convert`/etc.
is never ambiguous.

| Command | Target | Library call | Mutating? |
|---|---|---|---|
| `check <operator>` / `check --all` | Subscription(s) | `Check` / `ScanAll` | no |
| `convert <operator>` / `convert --all` | Subscription(s) | `Migrate` (`Gather` when `--dry-run`) | yes (no when `--dry-run`) |
| `rollback <ce-name>` / `rollback --all` | ClusterExtension(s) | `Rollback` | yes |
| `cleanup <ce-name>` / `cleanup --all` | ClusterExtension(s) | `Cleanup` | yes |

Flags: `-n/--namespace`, `--all`, `--dry-run` (on `convert`), `--backup <directory>` (on
`convert`; writes OLM-related objects to disk before deletions — see R2.6),
`--delete-operatorgroup` (on `convert`; deletes the OperatorGroup when no Subscriptions
remain — both conditions required), `--install-namespace` (on single-operator `convert`;
defaults to the Subscription namespace), `--acknowledge-namespace-delete` (on a
cross-namespace conversion; permits deletion of the source namespace only after a successful
migration), `--continue-on-error` (on `convert --all`),
`--acknowledge-installed` (on `rollback`), and the eligibility-override flags (R3):
`--acknowledge-watch-scope-change`, `--acknowledge-operator-condition`,
`--acknowledge-olmv0-api-access`, `--acknowledge-scoped-serviceaccount`,
`--acknowledge-not-steady-state`. `check`/`convert` target a `Subscription` (name + `-n`
namespace); `rollback`/`cleanup` target the resulting `ClusterExtension`.

**OLMv1 system-managed namespace:** `--system-managed-install-namespace` is an explicit,
experimental-controller mode. It omits `ClusterExtension.spec.namespace` and lets OLMv1 manage
the namespace selected from bundle metadata. Migration capability-checks the installed CRD and
rejects controllers that require `spec.namespace` before mutation. Because the COS precedes the
CE, migration creates that metadata-derived namespace before applying COS objects and includes
it in the migration COS so the catalog-derived COS can take over ownership. It then relocates
the operator objects there and removes their source copies after installation. Omitting `--install-namespace` continues to mean
the Subscription namespace and never selects this mode.

For `migrate-catalogs-v0-to-v1`: `--delete-catalogsource` deletes the source `CatalogSource`
after creating the `ClusterCatalog`, but only when no `Subscription` references it — both
conditions required. Default: leave the `CatalogSource` in place.
`--acknowledge-priority-overflow` caps an out-of-range `spec.priority` at `math.MaxInt32` /
`math.MinInt32` and proceeds rather than skipping the CatalogSource.
Both CLIs accept `--output=text|jsonl` (default `text`). JSONL uses one record per line
for progress, per-target results, and terminal errors; catalog result data retains the
per-source outcome, reason, and informational notes. Library callers can use the same
progress callback and `migration/pkg/clioutput` rendering utilities.
Both CLIs must exit nonzero when progress output cannot be written in text or
JSONL mode. The operator CLI must not emit a successful check, scan, or conversion
result after a progress-write failure. A successful `convert` names the
ClusterExtension it created, in the text completion line and in the JSONL result
`data.clusterExtension` field, and text also prints the matching `rollback` command.
`convert --all` does the same for each operator that succeeds. A catalog progress-write failure must
cause a nonzero exit even when no CatalogSources were found; per-source result
reporting remains otherwise unchanged.

**R1.3 — Four-state classification.** Every `Subscription` is `Eligible`, `Ineligible`,
`AlreadyMigrated`, or `Conflict`, each with a specific human-readable reason.

**R1.4 — `--all` output ordering.** For `check --all` and `convert --all`, sections are
printed in order: **Conflict** (warn prominently; never auto-migrate) → **Ineligible**
(reason per operator) → **AlreadyMigrated** → **Eligible**. `convert --all` then migrates
the Eligible operators sequentially. Eligibility classification applies the supplied
`--acknowledge-*` overrides before selecting operators. Because `--all` scans every
namespace, it rejects `-n/--namespace` and `--ce-name` rather than silently ignoring
them. Each Eligible operator uses its own resolved ClusterExtension name. `convert --all
--dry-run` remembers names already planned in that preview, so a later operator does not
show a name the live batch would not use. A legal name already planned in that preview is
an error for that operator, and the error says the name is already planned.

**R1.5 — Batch failure handling.** `convert --all` stops on the first failure by default;
pass `--continue-on-error` to log the failure and continue with the remaining operators.
`convert --all --dry-run` reports each operator's error and continues, then exits non-zero
if any preview failed.

**R1.6 — Non-interactive.** No prompts. `convert --dry-run` is the preview mechanism; all
overrides are explicit `--acknowledge-*` flags.

**R1.7 — Downtime.** Close-to-zero downtime when the install namespace is unchanged (only
the management plane changes; workloads keep running). When a namespace change is required,
downtime is unavoidable but must be minimized.

**R1.8 — Recovery.** Every mutating phase has a recovery path. Deletions use orphan
cascading to preserve operator workloads. The `Subscription` and `OperatorGroup` specs are
backed up as CE annotations (R2.5) so `rollback` is self-contained. A `--backup <directory>`
flag (R2.6) saves all OLM-related objects to disk for auditing and manual recovery.
Rollback starts orphan deletion with a rollback finalizer, then records verified
resource identities on the ClusterExtension before deleting revisions. This stops
new revision creation and keeps the backup available if a partial rollback must
resume. If an in-flight reconciliation creates another revision, rollback merges
its verified ownership of the same resource UID into the saved snapshot before
deleting it. After the revision set remains empty and orphan propagation completes,
rollback releases OLMv1 metadata from those preserved resources. It restores the
Subscription before removing the finalizer, so creation failures retain the backup.
On retry, an existing Subscription is accepted only if its spec matches the backup.

---

## R2. Architectural requirements

**R2.1** — Standalone `v0` Go module (`github.com/operator-framework/library-olm`);
breaking API changes permitted while `v0`. Two binaries. Prow + GitHub Actions CI
(build, test, lint, api-diff).

**R2.2** — Target OLMv1's `ClusterObjectSet` (COS). The `perdasilva` prototype uses the
old `ClusterExtensionRevision` name throughout; all references must be updated to
`ClusterObjectSet` / `ClusterObjectSetList`.

**R2.3** — The migration tool creates a COD and waits for its current-generation
rollout to complete and become available before creating the ClusterExtension.
The COD controller creates migration COS revisions; the library never creates a
COS directly. The CE adopts the same COD and its catalog template produces a new
revision. The tool must not write status on any OLMv1 API.

**R2.4** — Collected objects are stored via boxcutter's **SecretPacker** (Secret-backed,
not inline in the COS spec) to support large bundles, with
`CollisionProtection: None` for the migration revision. The controller-created catalog revision
uses `Prevent`; the explicit two-revision handoff is verified in E2E.

**R2.5 — Migration annotations.** The `migrated-from-subscription` annotation is set on **both** the `ClusterObjectSet` and the `ClusterExtension`:
- On the **COS**: `olm.operatorframework.io/migrated-from-subscription: <ns>/<name>` — ties the revision to its OLMv0 origin; makes migrated COSes discoverable independently of the CE and provides provenance even if the CE annotation is lost.
- On the **CE**: `olm.operatorframework.io/migrated-from-subscription: <ns>/<name>` — the key for `AlreadyMigrated`/`Conflict` detection during scan.

The CE also carries:
- `olm.operatorframework.io/migration-subscription-backup: <json>` — the original `Subscription` spec (package, channel, source, sourceNamespace, installPlanApproval, startingCSV), so `rollback` is self-contained and machine-independent. The `Subscription` is deleted during migration, so it cannot be used as the backup.
- `olm.operatorframework.io/migration-operatorgroup-backup: <json>` — the original `OperatorGroup` spec (selector, targetNamespaces, serviceAccountName, upgradeStrategy) from the Subscription's namespace, so `rollback` can also restore the OperatorGroup if needed.
- `olm.operatorframework.io/acknowledged-<flag>: "true"` — one per acknowledgment flag used at migration time, for audit.

**R2.6 — `--backup <directory>` flag.** On `convert`, optionally write all OLM-related objects for the operator to YAML files under the specified directory before any deletions occur. Files written:
- `subscription.yaml` — full `Subscription` object
- `operatorgroup.yaml` — full `OperatorGroup` object from the Subscription's namespace
- `clusterserviceversion.yaml` — the installed `ClusterServiceVersion`
- `installplans/` — the profiled current `InstallPlan` (if present), plus plans in the Subscription namespace whose `spec.clusterServiceVersionNames` or `status.plan[].resolving` names the installed CSV. Deduplicate by namespace and name. Write `<name>.yaml` normally; if the same plan name occurs in multiple namespaces, write each as `<namespace>/<name>.yaml` so neither is lost.

The directory is created if it does not exist. Failure to list associated plans warns and retains the profiled current plan. Backup does not gate migration — it is informational and aids manual recovery if the CE annotation backup is insufficient. If the directory write fails, `convert` warns and continues (the CE annotation backup is the authoritative recovery path).

**R2.7 — Boxcutter phase 2.** Support one `ClusterObjectDeployment` (COD) per
ClusterExtension, with controller-managed COS revisions. COD is the only migration path. Missing, deleting, unestablished, or unreadable COD CRDs block check, dry-run, and migration before OLMv0 resources change. COD migration requires an established
COD CRD and operator-controller's COD-backed ClusterExtension applier (upstream PR #3058).
Create the deployment with collision protection `None` and no CE-adoption label.
Wait for current-generation rollout completion and availability, then change protection
to `Prevent` and remove phase/object overrides in a resource-version-guarded patch.
Wait for the protected rollout to complete before adding `app.kubernetes.io/managed-by:
operator-controller` in a separate guarded patch. Recheck UID, generation, migration
invocation, readiness, protection, and absence of controller ownership before enabling
adoption. Create the CE only after both rollouts and the adoption-label patch succeed. Failures

preserve the potentially active COD and its Secrets and refuse automatic OLMv0 recovery.
Later rollouts must reject unrelated existing objects rather than blindly adopt them.

Preserve the same COD UID through adoption; owner-kind and
owner-name metadata alone do not authorize adoption. The adoption label is not
required on the COS template or operator workload objects.
Controller-created migration COS revisions carry `app.kubernetes.io/managed-by:
object-controller`.

COD-generated COS revisions receive this label from object-controller. The two
manager values apply to different resources and must not be interchanged.
Use the current revision object union (`type: InlineManifest` with `inlineManifest`,
or `type: SecretReference` with `secretRef`). COS and COD are experimental APIs;
compatibility with older COS/COD schemas and COS `Succeeded`/`Available` conditions is not supported. COS completion uses `status.completedAt`, and workload readiness uses `Ready=True`. Install a controller
with matching API definitions before migration. The COS and COD prerequisites must reject deleting CRDs and schemas that prune inline manifests or Secret-reference name, namespace, and key fields. Check the served COS/COD schemas for typed revision entries during readiness and preflight; reject incompatible definitions before any OLMv0 mutation.
Reject existing deployments/revision groups before destructive work. Finding a prior
migration target under a different name requires permission to list
ClusterExtensions, ClusterObjectDeployments, and ClusterObjectSets. One
migration reads that inventory once, and later preparation and creation reuse it. Rollback must stop the
deployment with orphan deletion before removing revisions and restoring OLMv0 management.
Persist verified deployment UIDs on the CE before deletion so late revisions with
dangling references can be safely orphan-deleted, including on rollback retries.
Reject unverified controller identities. Definitively rejected COS/COD creates
(forbidden, unauthorized, invalid, or bad request) permit automatic recovery;
ambiguous creation outcomes continue to require explicit recovery.
Carry bundle and migration annotations and extension identity labels through
`spec.template.metadata` onto generated COS revisions. Report current-generation
terminal `Progressing=False` conditions other than successful rollout completion immediately, preserving the
controller's diagnostic message; ignore stale-generation failure conditions.

---

## R3. Eligibility & compatibility rules

Blocks are **soft** (overridable by an explicit `--acknowledge-*` flag that records a CE
annotation, R2.5) or **hard** (must be remediated first — no override).

| # | Check | Ineligible when… | Override flag |
|---|---|---|---|
| C1 | AllNamespaces watch scope | OperatorGroup targets specific namespaces (Own/Single/Multi) | `--acknowledge-watch-scope-change` |
| C1a | AllNamespaces bundle support *(hard)* | Installed CSV does not declare `AllNamespaces` with `supported: true` in `spec.installModes` | none — acknowledgment changes the requested watch scope, not the bundle's capabilities |
| C2 | No dependency resolution *(hard)* | CSV declares `olm.package.required` or `olm.gvk.required` | none — OLMv1 fundamentally does not resolve dependencies; migrating without them would leave the operator broken |
| C3 | No APIService definitions *(permanent hard block)* | CSV `spec.apiservicedefinitions.owned` is non-empty | none — OLMv1 does not support APIService-owning operators, so migration must reject them with no override. |
| C4 | No active OperatorCondition | `OperatorCondition.status.conditions` has entries (see R9) | `--acknowledge-operator-condition` |
| C5 | OLMv0-API RBAC without OLMv1 RBAC | The installed RBAC (from live cluster, sourced from bundle manifests or CSV) grants access to `operators.coreos.com` resources (`subscriptions`/`installplans`/`clusterserviceversions`/`catalogsources`, **excluding** `operatorconditions`) **and** does not also grant equivalent OLMv1 API access — operators updated for OLMv1 compatibility will carry both and pass | `--acknowledge-olmv0-api-access` |
| C6 | No scoped ServiceAccount | OperatorGroup `spec.serviceAccountName` is set | `--acknowledge-scoped-serviceaccount` |
| C7 | Catalog availability *(hard)* | Package not served by any `ClusterCatalog` | none — run `migrate-catalogs-v0-to-v1` first |
| C8 | Steady state | CSV not `Succeeded`, or Subscription state not `AtLatestKnown`/`UpgradePending` | `--acknowledge-not-steady-state` |
| C9 | Not an OLMv0-managed dependency *(hard)* | Subscription carries the `olm.generated-by` annotation — the operator was auto-installed as a dependency of another operator | none — operators that are OLMv0-managed dependencies must not be individually migrated; they are part of a dependency graph that OLMv0 owns and OLMv0 would attempt to reinstall them if their Subscription is removed |
| C10 | Image-backed source CatalogSources *(hard)* | Either the Subscription's referenced CatalogSource or the effective CatalogSource selected by an InstallPlan bundle lookup is missing, is not `grpc`, or has no `spec.image` | none — both references must be image-backed; a matching package in another ClusterCatalog does not make either source migratable |

---

## R4. Subscription field handling (`operators.coreos.com/v1alpha1`)

The on-wire JSON keys differ from the Go field names — a tool reading raw objects must key
off the JSON names shown. `spec` is a pointer and required.

| Field (JSON) | Go name | Handling |
|---|---|---|
| `spec.source` | `CatalogSource` | Locate the `CatalogSource` (with `sourceNamespace`) to obtain its image; used to resolve the target `ClusterCatalog`. Not copied to the CE directly. |
| `spec.sourceNamespace` | `CatalogSourceNamespace` | Namespace of the `CatalogSource`; used with `source`. |
| `spec.name` | `Package` | → `CE.spec.source.catalog.packageName`. Also forms the `migrated-from-subscription` annotation and the `Operator` CR name `<package>.<ns>`. |
| `spec.channel` | `Channel` | When set: → `CE.spec.source.catalog.channels` (single-element list). When **empty**: OLMv0 resolves via the catalog's `defaultChannel` — a concept OLMv1 does not carry forward. OLMv1 with no `channels` considers upgrade edges across *all* channels, which may differ from OLMv0's default. Mitigation: query the resolved `ClusterCatalog` for the package's declared default channel and set it explicitly on the CE. Warn the admin if the default channel cannot be determined. |
| `spec.startingCSV` | `StartingCSV` | Not carried to the CE. Preserved in the backup; on `rollback`, reset to `status.installedCSV`. |
| `spec.installPlanApproval` | `InstallPlanApproval` | `Manual` → pin `CE.spec.source.catalog.version` to the installed version (preserve manual upgrade control). `Automatic` (or empty, which defaults to `Automatic`) → leave version unset for channel-based auto-upgrade. |
| `spec.config` | `Config` (`SubscriptionConfig`) | **Maps directly** to `CE.spec.config.inline.deploymentConfig`. OLMv1's `DeploymentConfig` is a Go **type alias** of `SubscriptionConfig` (`internal/operator-controller/config/config.go`), and the registry+v1 renderer applies it to the operator Deployment on **every** render — installs *and* upgrades — so overrides persist. Sub-fields map 1:1 — `env`, `envFrom`, `volumes`, `volumeMounts`, `tolerations`, `resources`, `nodeSelector`, `affinity`, `annotations` — **except `selector`**, which OLMv1 omits (never honored in v0; drop it, harmless). |
| `status.installedCSV` | — | **Primary input.** The migration operates on the CSV actually installed. |
| `status.currentCSV` | — | May differ from `installedCSV` during `UpgradePending` (manual approval). Acceptable; ignore it and operate on `installedCSV`. |
| `status.state` | — | Readiness gate (C8): must be `AtLatestKnown` or `UpgradePending`. |
| `status.installPlanRef` | — | Used as a **supplementary** source for resource collection (see R5). Not the primary source; see note below. `status.install` is the deprecated equivalent — fall back if the ref is absent. |
| `status.installPlanGeneration`, `status.catalogHealth`, `status.conditions`, `status.reason`, `status.lastUpdated` | — | Controller-managed; read-only signals, not migrated as user intent. |
| annotation `olm.generated-by` | — | If present, the Subscription was auto-generated by OLMv0 to satisfy another operator's dependency → C9 hard block; do not migrate. |

### R5. Resource collection strategy

The migration tool must collect all resources that belong to the operator's installation so
they can be placed into the `ClusterObjectSet` for OLMv1 to manage. No single OLMv0
mechanism is complete; the strategy combines multiple sources and deduplicates by
GVK+namespace+name.

**Primary source — `Operator` CR `status.components.refs`:** The `Operator` CR
(`operators.coreos.com/v1`, named `<package>.<namespace>`) is maintained by OLMv0 via
label-based selection on `operators.coreos.com/<package>.<namespace>`. It represents the
**live cluster state** of everything OLMv0 currently associates with the operator, including
resources created or managed dynamically by the CSV controller after initial install. This is
more comprehensive than the InstallPlan (which is an install-time plan only) and should be
treated as the primary source of truth.

**Supplementary sources** (add anything not already in the Operator CR refs):
1. **`olm.owner` label query** — list all resources of the eligible kinds matching
   `olm.owner=<csv-name>` across the cluster; catches resources the Operator CR may have
   missed if the label propagation lagged.
2. **OwnerReference query** — in the Subscription namespace, list namespace-scoped resources
   with an ownerReference pointing to the CSV; catches resources (e.g., ServiceAccounts) that
   may lack the `olm.owner` label.
3. **InstallPlan steps** — parse the InstallPlan's `status.plan[]` steps where `resolving`
   matches the CSV name, and fetch each live object. The InstallPlan does **not** cover
   resources managed by the CSV controller after install, so it is a fallback supplement
   rather than a primary source.

**Excluded from collection:** `ClusterServiceVersion`, `Subscription`, `InstallPlan`,
`Operator`, `OperatorGroup`, `OperatorCondition` — these are OLMv0 management resources
cleaned up separately.

---

## R6. OperatorGroup field handling (`operators.coreos.com/v1`)

| Field | Handling |
|---|---|
| `spec.targetNamespaces` | If set → not AllNamespaces (Single/Multi) → C1 watch-scope block. When set, `selector` is ignored. |
| `spec.selector` | If set/non-empty → selector-based targeting → C1 watch-scope block. Empty/nil `selector` **and** empty `targetNamespaces` ⇒ AllNamespaces (eligible). |
| `spec.serviceAccountName` | Scoped install SA → C6. OLMv1 runs via operator-controller's cluster-admin SA; a scoped SA cannot be represented. Override `--acknowledge-scoped-serviceaccount` (operator will run with OLMv1's privileges). There is **no** CE target field for this — CE `spec.serviceAccount` is deprecated and ignored (see R7). |
| `spec.upgradeStrategy` | `Default` → fine. `TechPreviewUnsafeFailForward` → not mapped and not equivalent to `SelfCertified`; informational warning only, ignored. |
| `spec.staticProvidedAPIs` | No OLMv1 equivalent (OLMv1 does not use the `olm.providedAPIs` annotation). Ignored (note only). |
| `status.namespaces` | Read to compute the effective install mode (AllNamespaces vs Own/Single). |
| `status.serviceAccountRef`, `status.conditions`, `status.lastUpdated` | Controller-managed; not migrated. |
| Cleanup | OperatorGroup deletion requires **both** `--delete-operatorgroup` **and** no other `Subscription`s remaining in the namespace. If either condition is not met, the OperatorGroup is left in place. When deleted: first strip `olm.owner` / `olm.owner.namespace` / `olm.owner.kind` / `olm.managed` labels from the OperatorGroup aggregation ClusterRoles (`olm.og.<name>.<view\|admin\|edit>-<hash>`) so RBAC is retained without OLMv0 ownership. |

---

## R7. ClusterExtension result — how each CE spec field is populated

The migration produces one `ClusterExtension` (`olm.operatorframework.io/v1`) from the
Subscription + OperatorGroup inputs above.

| CE field | Source | Notes |
|---|---|---|
| `metadata.name` | Resolved ClusterExtension name | The Subscription name when it is a legal ClusterObjectDeployment name: 1–52 characters, starting with a letter, then lowercase letters, digits, or hyphens. Otherwise illegal characters are removed, `ext-` is added when the result would not start with a letter, and `-2` through `-50` avoids an unrelated occupant. A 52-character candidate that already ends in one of those suffixes is not counted twice; the search then uses `-51` so 50 distinct names remain. A shorter name never receives `-51`. When every distinct name is taken, the error says to pass `--ce-name`. A legal name already planned by an earlier operator in the same dry-run is reported as planned, because that ClusterExtension has not been created. `--ce-name` overrides the requested name. A target already annotated for this Subscription, including one created under a different name, is an error. If only a ClusterObjectDeployment remains, the error says to preserve its backup and managed resources before releasing it and retrying. Finding a prior target requires list permission on ClusterExtensions, ClusterObjectDeployments, and ClusterObjectSets; one migration reads that inventory once and reuses it. |
| `metadata.annotations` | migration metadata | See R2.5 (`migrated-from-subscription`, `migration-subscription-backup`, `acknowledged-*`). |
| `spec.namespace` | Subscription namespace (default), `--install-namespace`, or omitted by `--system-managed-install-namespace` | The default and explicit namespace are immutable. For a different explicit namespace, migration creates or updates the target, copies PSA and SCC-sync labels, and rewrites collected namespaced resources. An existing target must explicitly declare an equal or less restrictive PSA `enforce` level when the source declares one; migration fails closed rather than infer an unknown cluster PSA default. The explicit system-managed mode is supported only by an installed experimental CRD whose schema makes the field optional; it omits the field, prepares the bundle-metadata namespace for COS ordering, and lets OLMv1 manage it. |
| `spec.serviceAccount` | **do not set** | Deprecated and **ignored** in current OLMv1 (operator-controller uses its own cluster-admin SA). The RFC/prototype `<ce>-installer` SA concept is obsolete — do not create or set it. |
| `spec.source.sourceType` | constant `Catalog` | Only implemented source type. |
| `spec.source.catalog.packageName` | Subscription `spec.name` | Required, immutable. |
| `spec.source.catalog.channels` | Subscription `spec.channel` | Single-element list if set. If empty, resolve the package's `defaultChannel` from the `ClusterCatalog` content and set it explicitly (see R4 channel row). |
| `spec.source.catalog.version` | installed CSV version — only if `installPlanApproval == Manual` | Pin for manual control; unset for Automatic. |
| `spec.source.catalog.selector` | resolved `ClusterCatalog` | `matchLabels: {olm.operatorframework.io/metadata.name: <catalog>}` — pins to the catalog resolved from the CatalogSource image (ties to R8). |
| `spec.source.catalog.upgradeConstraintPolicy` | always `CatalogProvided` | Hardcoded to `CatalogProvided` (or left unset to pick up the OLMv1 default). OperatorGroup `TechPreviewUnsafeFailForward` is not mapped — it is a different concept from `SelfCertified` and has no equivalent. |
| `spec.install.preflight.crdUpgradeSafety` | not mapped | No OLMv0 equivalent; leave default (`Strict`). |
| `spec.config.inline.deploymentConfig` | Subscription `spec.config` (`SubscriptionConfig`) | 1:1 — `DeploymentConfig` is a type alias of `SubscriptionConfig`; all sub-fields except `selector` (R4). Applied to the operator Deployment on every render. Requires the `NewOLMConfigAPI` feature on the target cluster. |

---

## R8. CatalogSource → ClusterCatalog mapping (`migrate-catalogs-v0-to-v1`)

For each eligible `CatalogSource` (`operators.coreos.com/v1alpha1`), the tool first checks
whether a suitable `ClusterCatalog` already exists by matching on `spec.source.image.ref`.
This handles the common case where Red Hat's default catalogs (e.g. `redhat-operators`,
`certified-operators`, `community-operators`) are already present as ClusterCatalogs.

**ClusterCatalog resolution order for a given CatalogSource:**
1. **Existing ClusterCatalog, image matches** (by name or by image scan) → adopt it; report as already covered.
2. **No match** → create a new ClusterCatalog (per the naming strategy below) and wait for `Serving=True`.

When more than one existing `ClusterCatalog` has the same matching image, selection is
deterministic: prefer the catalog with the name selected by the naming strategy; otherwise
use the lexicographically first matching name. If the selected name already belongs to a
`ClusterCatalog` with a different image and no image match exists, report that CatalogSource
as an error and leave both objects unchanged.

**Migration annotation:** When a ClusterCatalog is first created or first adopted by this
tool, set `olm.operatorframework.io/migrated-from-catalogsource: <namespace>/<name>` where
`<namespace>/<name>` is the CatalogSource being processed. The annotation is written **once
and never overwritten** — if it is already present (e.g. because a different CatalogSource
from another namespace already triggered adoption), leave it unchanged. This ensures the
annotation is idempotent even when multiple CatalogSources in different namespaces map to
the same ClusterCatalog.

The `CatalogSource` is **left in place** by default — it is deleted only when
`--delete-catalogsource` is passed **and** no remaining `Subscription` references it.
Both conditions must be met. This is evaluated for every consolidated source, not just the
first source that created or adopted a shared `ClusterCatalog`. Re-list Subscriptions immediately
before each deletion decision; if the list fails, retain the CatalogSource and report an error.
An already-absent CatalogSource counts as successfully cleaned up. A dry-run reports whether an
unreferenced source would be deleted without changing it.

| CatalogSource field | ClusterCatalog target | Notes |
|---|---|---|
| `spec.sourceType` | `spec.source.type` | Only `grpc` **with** `spec.image` maps to OLMv1 `Image`. `configmap` / `internal` / address-only sources have **no** OLMv1 equivalent → report as **not migratable** and skip. |
| `spec.image` | `spec.source.image.ref` | Required for `Image` type. |
| `spec.updateStrategy.registryPoll.interval` | `spec.source.image.pollIntervalMinutes` | Duration string (default 15m) → integer minutes. **Forbidden with digest-based refs** → drop the poll if the ref is a digest. |
| `spec.priority` (`int`) | `spec.priority` (`int32`) | Validate that the value fits in `int32` range (−2,147,483,648 to 2,147,483,647) before casting. If it does not fit: report a warning and mark the CatalogSource as not migratable by default. Pass `--acknowledge-priority-overflow` to proceed anyway, capping the value at `math.MaxInt32` (positive overflow) or `math.MinInt32` (negative overflow). In practice OLMv0 documentation describes the range as positive-to-negative int32, but Go's `int` is 64-bit on 64-bit platforms so out-of-range values are theoretically possible. |
| `spec.secrets` | — | No equivalent (OLMv1 uses the cluster global pull secret). Note if present. |
| `spec.grpcPodConfig.*` | — | No equivalent (catalogd manages the serving pod). Note if present. |
| `spec.displayName` / `description` / `publisher` / `icon` | — | Metadata; dropped. |
| `spec.configMap`, `spec.address` | — | Non-image sources; not migratable (see `sourceType`). |
| *(n/a)* | `spec.availabilityMode` | OLMv1-only; default `Available`. |
| `metadata.name` | `metadata.name` (with deduplication — see below) | CatalogSource is namespace-scoped; ClusterCatalog is cluster-scoped. Naming strategy: (1) **Same name, same image across namespaces** → consolidate into a single ClusterCatalog using that name (they serve identical content; all Subscriptions referencing any of those CatalogSources will resolve to the same ClusterCatalog). (2) **Same name, different image across namespaces** → cannot consolidate; use `<name>-<namespace>` for each conflicting CatalogSource to avoid collision. (3) **Unique name** → use `metadata.name` directly. The tool must scan all CatalogSources across all namespaces before creating any ClusterCatalogs to determine which strategy applies to each name. The resulting ClusterCatalog name becomes the `olm.operatorframework.io/metadata.name` value the CE selector (R7) pins to. |

---

## R9. Edge cases

- **Multiple operators in one namespace** → OperatorGroup deletion requires `--delete-operatorgroup` AND no Subscriptions remaining; in a multi-operator namespace the second condition won't be met until all operators are migrated (R6).
- **Multiple operators sharing a cluster resource** (e.g. the same CRD across Own/Single installs) → preserve safe collision handling; verify the controller-created `Prevent` revision does not conflict.
- **Operator not at steady state** → C8 (soft; overridable with `--acknowledge-not-steady-state`).
- **Dependency relationships** → an operator that depends on others is blocked by C2; migrating an operator that *others depend on* proceeds but must warn about dependents.
- **OperatorCondition detection** → OLMv0 stamps OperatorCondition RBAC onto **every** operator's service account, so RBAC is **not** a usage signal. Usage is detected **only** via `OperatorCondition.status.conditions` (C4); C5 explicitly excludes `operatorconditions` from the OLMv0-API RBAC check.
- **Certificate handling** → OLMv0 manages TLS certs directly; OLMv1 delegates to cert-manager (upstream) / service-ca (downstream). Expect pod restarts across the pivot; document as known behavior.
- **Large bundles** → SecretPacker (R2.4) avoids Kubernetes object-size limits.
- **Namespace change** → copy PSA labels (`pod-security.kubernetes.io/*`) and the OpenShift SCC sync label (`security.openshift.io/scc.podSecurityLabelSync`) from the old namespace to the new one. An existing target with an unknown PSA default is rejected when the source declares `enforce`; do not weaken an unobservable cluster default. Before creating the target CE, scale collected source Deployments to zero so controllers cannot overlap with independent leader-election Leases. Restore their original replica counts only when target COS creation failed before it could reconcile; if the target may be active, retain the source at zero, do not automatically restore OLMv0 management, and report the state for recovery. After the target CE is installed, delete the collected source-namespace operator resources. Delete the old namespace **only** with `--acknowledge-namespace-delete` (it may contain non-operator resources).
- **OLMv1 system-managed namespace** → an explicit opt-in checks that the installed
  ClusterExtension CRD makes `spec.namespace` optional, then omits it. OLMv1 creates the
  bundle-metadata namespace if it is absent; migration deterministically resolves and prepares
  the same namespace before its COS, includes it in the migration revision for ownership
  handoff, then relocates resources and cleans up source copies. The default
  source-namespace behavior is unchanged.
- **Disconnected / mirrored** → catalogs must be migrated first; the operator tool never auto-creates catalogs.

---

## R10. Non-goals / out of scope

- Dependency resolution (operators declaring `olm.package.required` / `olm.gvk.required`) is
  unsupported by OLMv1; C2/C9 refusal is intentional, not a migration implementation gap.
- APIService-owning operators are unsupported by OLMv1; C3 refusal is intentional even though
  unregistered renderer code exists in operator-controller.
- Standard-profile availability of system-managed install namespaces is not required. The
  migration COS already requires the experimental OLMv1 profile; that profile also supplies
  the optional-namespace CRD used by the explicit system-managed mode.
- Operators relying on scoped service accounts (without explicit acknowledgment).
- OwnNamespace / SingleNamespace as a *permanent* mode (migration converts to AllNamespaces).
- Hosted Control Planes — OLMv1 is not supported on HCP yet; the design must not foreclose it (e.g. don't hardcode a single kubeconfig).
- Binary packaging / `oc` plugin / container images — deferred to the downstream TP phase ([OCPSTRAT-2692](https://redhat.atlassian.net/browse/OCPSTRAT-2692)).
- Console UI.

Readiness reporting includes lightweight COS and COD API availability checks; these are diagnostic, not a guarantee that a later write will succeed. Operator migration uses COD and requires the experimental COD API. Gather (including CLI dry-run) and migration validate the prepared revision with a strict server-side dry-run create before removing OLMv0 management. Validation and creation share the same revision and Secret-reference builders; dry-run does not persist revisions or packed Secrets. The API server validates schema, admission, and permissions, but does not run controller-level validation of referenced workloads. Rollback permits verified newer sibling handoffs while retaining resource-UID, owner, and management-label checks.

Rollback persists verified resource identities and UIDs on the restored Subscription before deleting the CE backup. Remigration includes still-unowned retained resources (including catalog-generated RBAC) omitted from the OLMv0 inventory; missing resources are skipped, replacements and newly controlled resources are rejected, and normal collection is deduplicated.

Revision collision observations during COD rollout are retried within the existing timeout. Only current-generation completion and availability allow migration to continue; persistent collisions fail with the controller diagnostic and retain staging resources.

Recovery before CE creation must not rely only on an in-memory backup. Persist the
original Subscription and OperatorGroup specs on retained staging resources at
creation, before rollout/handoff failures can strand the operator. Preserve them
on failed or uncertain handoffs and refuse automatic OLMv0 restart. Regression
tests must decode the server-side backup after discarding the original plan and
verify it can restore the original Subscription spec after safe target release.

After capturing the backup and before removing OLMv0 management, validate the staging COD with its recovery annotations. Reject a candidate whose total annotation size exceeds Kubernetes' 256 KiB limit before creating it.

COD-only migration waits for the protected staging rollout to complete after changing the template to `Prevent`, before creating the ClusterExtension. Stale initial-generation readiness must not authorize catalog handoff.
