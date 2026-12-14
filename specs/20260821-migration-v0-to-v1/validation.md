# Validation — OLMv0 → OLMv1 Migration

Verifiable acceptance criteria drawn from the RFC,
[OCPSTRAT-2693](https://redhat.atlassian.net/browse/OCPSTRAT-2693), and
[requirements.md](requirements.md). Each item is phrased so it can be asserted in a unit or
E2E test. IDs (`V*`) are referenced by the traceability table at the end.

Unit tests use `sigs.k8s.io/controller-runtime/pkg/client/fake`. Fixture E2E runs on a kind
cluster with OLMv1 and OLMv0 CRDs, but no OLMv0 controllers; live E2E runs on a separate
kind cluster with both OLMv0 and OLMv1 installed.

## V1. Per-command behavior

- **V1.1** `check <operator> -n <ns>` on a healthy AllNamespaces operator with an available catalog reports all checks green and exits 0; makes no cluster changes.
- **V1.2** `convert <operator> -n <ns> --dry-run` lists every resource that would be migrated (grouped by kind), including CRDs, and reports the prepared ClusterExtension and ClusterObjectDeployment name, including a sanitized name such as `ext-3scale-community-operator`. It reports the COD with an initial `CollisionProtection: None` template followed by `Prevent` before CE adoption; makes no cluster changes.
- **V1.3** `convert <operator> -n <ns>` results in a `ClusterExtension` reaching `Installed=True`; the `Subscription` and `CSV` are deleted; CRDs remain and are adopted by OLMv1. On success, text output names that ClusterExtension and the `rollback` command that uses it. JSONL puts the same name in the result record's `data.clusterExtension` field. `convert --all` reports the name of each operator that succeeds. Migration always uses COD: the COD's current-generation rollout completes and becomes available before the CE is created; the CE then owns the same COD and its catalog revision uses `CollisionProtection: Prevent`.
- **V1.4** `rollback <ce-name> --acknowledge-installed` uses that ClusterExtension name. A Subscription lookup fails when no annotated target matches, when more than one matches, or when an explicit name belongs to another Subscription. An explicit name equal to the Subscription name selects that ClusterExtension. Rollback then starts CE orphan deletion with a rollback finalizer to stop new revisions, records verified ownership from in-flight replacement revisions before deleting them, waits for orphaned resources to lose COS controller references, removes their OLMv1 revision metadata, restores the `Subscription` from the backup annotation, then removes the CE finalizer. A matching Subscription from a prior attempt permits retry; a conflicting Subscription or failed restoration retains the CE backup. The operator returns to OLMv0 management (`AtLatestKnown`/`UpgradePending`), and a subsequent migration can adopt preserved resources. Without `--acknowledge-installed` on an `Installed=True` CE, rollback refuses and exits non-zero.
  Verify CE-to-COD and COD-to-COS ownership and stop the COD with orphan deletion before removing its COS revisions, preventing replacement revisions during rollback. Before deletion and during subsequent revision discovery, reject controlled COS revisions unless the controller's API version, kind, name, and UID match the CE or its verified COD. Require the current `spec.group` identity even for unowned staging or orphaned revisions; a name or owner label alone cannot authorize deletion. Preserve workloads and retain the CE backup if cleanup or restoration fails.
- **V1.5** `cleanup <ce-name>` on a Conflict state deletes the `Subscription` and OLMv0 artifacts (Operator CR, OperatorCondition, copied CSVs, OperatorGroup if last) and leaves the CE intact. Cleanup resolves its target with the same rules as rollback: a name-only request uses that ClusterExtension, and a Subscription lookup does not guess among several annotated targets or follow another namespace.
- **V1.5a** `cleanup-recovery <ce-name> --dry-run` lists the exact CE recovery annotations without mutation. Actual cleanup refuses unless the source Subscription is absent, the current CE generation is Installed, and its controlled COD has completed a current-generation protected rollout. Removing a Subscription backup requires `--acknowledge-rollback-loss`; afterwards CLI rollback refuses. The optional `--include-migration-metadata` removes only CE invocation and acknowledgment annotations. Repeated cleanup succeeds without changes. Provenance, COD templates, COS revisions, and operator workloads remain intact.
- **V1.6** `check --all` and `convert --all` print sections in order Conflict → Ineligible → AlreadyMigrated → Eligible; Conflicts are never auto-migrated; `convert --all` migrates only the Eligible operators. Batch acknowledgment flags affect classification before selection; `convert --all` rejects `-n` and `--ce-name` rather than ignoring them.
- **V1.7** `convert --all` stops on the first failure by default; with `--continue-on-error` it logs the failure and continues, exiting non-zero if any operator failed. `convert --all --dry-run` reports each operator's error, including a planned-name collision, and continues, then exits non-zero if any preview failed.
- **V1.8** No command ever blocks on interactive input. An operator whose name collides with a verb (e.g. `check`) is migratable as a positional argument (`convert check -n <ns>`).
- **V1.9** COD is mandatory. Missing, deleting, or unestablished COD CRDs fail readiness, dry-run, and migration without mutating cluster resources; no COS is created directly. Discovery errors and unmet prerequisites fail before deleting OLMv0 resources. A Subscription name that is not a legal ClusterObjectDeployment name is sanitized, and an unrelated occupant receives the next free suffix rather than being overwritten. A 52-character name that repeats an earlier suffix also tries `-51`. When every generated name is taken, the error says to pass `--ce-name`. A dry-run collision on a legal name says that name is already planned. An existing COD or ClusterObjectSet for the chosen name is rejected. A target already annotated for this Subscription is rejected even when the requested name differs; if only a ClusterObjectDeployment remains, the error says to preserve its backup and managed resources before releasing it and retrying. CRD presence is the supported capability signal; controller-version detection is not required. Preflight regression cases cover deleting COS/COD CRDs, pruned inline manifests, nested pruning, missing Secret-reference fields, incorrect field types, and valid unknown-field preservation, without creating or deleting migration resources.
- **V1.10** The COD template preserves migration labels, annotations, packed Secret references, and initially `CollisionProtection: None`. Readiness requires completion and availability for the current generation; stale status cannot satisfy the wait. Invalid-specification and deadline failures report actionable errors. Once a COD may have reconciled, failure preserves migration resources and refuses automatic OLMv0 recovery.
  The COD itself carries `app.kubernetes.io/managed-by: operator-controller`
  only after both initial and protected rollouts are ready; the `Prevent` patch first removes phase/object overrides, and a separate guarded patch adds the label before CE creation. It has no controller owner during

  staging, then gains the CE controller reference while retaining its UID.
  The template continues to carry extension identity metadata without copying
  this COD-specific adoption label onto operator workloads.
  COD-generated migration COS revisions carry `app.kubernetes.io/managed-by:
  object-controller` and are owned by their COD during staging. COD-generated migration

  and catalog revisions carry the same COS label, while the COD retains its
  distinct `operator-controller` value.
  Assert inline and Secret-backed object encodings using the current COS/COD
  definitions, including workload preservation during rollback. Older experimental
  schemas are outside the compatibility requirements.
  Assert prompt failures for current-generation terminal `Progressing=False` reasons except successful completion and retryable revision collisions; preserve the controller's reason and message. Definitive COD create rejections restore OLMv0 and report that the target cannot be active; timeouts and transport failures refuse automatic recovery.

  Rollback persists verified COD UIDs before deletion and accepts matching dangling references even after restarting rollback. Unknown UIDs remain rejected, and failure to persist verified identity prevents COD deletion.

## V2. Eligibility matrix (one case per check, R3)

For each, a fixture operator produces the expected state + reason, and setting the override
flag flips it to `Eligible`:

- **V2.1 (C1)** OperatorGroup with `targetNamespaces` → Ineligible "watch scope"; `--acknowledge-watch-scope-change` → Eligible if the CSV supports AllNamespaces (migrates to AllNamespaces).
- **V2.1a (C1a)** CSV with `AllNamespaces` install mode absent or `supported: false` → Ineligible even with `--acknowledge-watch-scope-change`; a scoped OperatorGroup with an AllNamespaces-capable CSV becomes eligible when the scope change is acknowledged.
- **V2.2 (C2, hard)** CSV with `olm.package.required` → Ineligible "dependencies"; no override.
- **V2.3 (C2, hard)** CSV with `olm.gvk.required` → Ineligible "dependencies"; no override.
- **V2.4 (C3, permanent hard block)** CSV with owned APIServices → Ineligible "apiservices"; no override. OLMv1 does not support APIService-owning operators, so this refusal must remain covered by regression tests.
- **V2.5 (C4)** OperatorCondition with `status.conditions` entries → Ineligible "operator-condition"; `--acknowledge-operator-condition` → Eligible.
- **V2.6 (C5)** CSV `.clusterPermissions` granting `operators.coreos.com/subscriptions` → Ineligible "olmv0-api-access"; `--acknowledge-olmv0-api-access` → Eligible.
- **V2.7 (C6)** OperatorGroup with `serviceAccountName` → Ineligible "scoped serviceaccount"; `--acknowledge-scoped-serviceaccount` → Eligible.
- **V2.8 (C7, hard)** Package absent from all ClusterCatalogs → Ineligible "package not found; run migrate-catalogs-v0-to-v1 first"; no override.
- **V2.9 (C8)** CSV not `Succeeded` or Subscription not at `AtLatestKnown`/`UpgradePending` → Ineligible "not at steady state"; `--acknowledge-not-steady-state` → Eligible.
- **V2.10 (C9, hard)** Subscription carries `olm.generated-by` → Ineligible "OLMv0-managed dependency"; no override.
- **V2.11 (C10, hard)** The Subscription's CatalogSource or an effective CatalogSource substituted by an InstallPlan bundle lookup is missing, `configmap`, `internal`, or address-only → Ineligible with the offending reference and reason, even if another ClusterCatalog serves the package. Dry-run and conversion refuse without deleting OLMv0 resources.

## V3. Field-mapping assertions (R4/R6/R7/R8)

- **V3.1** Manual approval → `CE.spec.source.catalog.version` pinned to the installed version.
- **V3.2** Automatic approval → CE version unset (channel-based upgrades allowed).
- **V3.3** Subscription `spec.channel` → single-element `CE.spec.source.catalog.channels`; empty channel → omitted.
- **V3.4** `CE.spec.source.catalog.selector` pins to the resolved catalog via `olm.operatorframework.io/metadata.name`.
- **V3.5** `CE.spec.serviceAccount` is never set (deprecated/ignored), even when the OperatorGroup had a `serviceAccountName`.
- **V3.6** CE carries `migrated-from-subscription`, `migration-subscription-backup`, `migration-operatorgroup-backup`, and one `acknowledged-<flag>` annotation per flag used.
- **V3.7** OperatorGroup deleted only when both `--delete-operatorgroup` is passed AND no other Subscriptions remain in the namespace; left in place otherwise.
- **V3.8** CatalogSource `spec.image` → `ClusterCatalog.spec.source.image.ref`; ClusterCatalog `metadata.name` follows the deduplication strategy (V3.13/V3.14).
- **V3.9** CatalogSource `registryPoll.interval` → `pollIntervalMinutes` (integer minutes); dropped when the image ref is a digest.
- **V3.10** CatalogSource `priority` carried to ClusterCatalog `priority`.
- **V3.11** A `configmap`/`internal`/address-only CatalogSource is reported not-migratable and skipped.
- **V3.12** Subscription `spec.config` maps to `CE.spec.config.inline.deploymentConfig` with all sub-fields except `selector`; the operator Deployment reflects env/envFrom/resources/tolerations/nodeSelector/affinity/volumes/volumeMounts/annotations, and still does after an OLMv1-driven upgrade. A `spec.config.selector`, if present, is dropped (with a warning).
- **V3.13** Two CatalogSources in different namespaces share a name **and** the same image → `migrate-catalogs-v0-to-v1` creates a single `ClusterCatalog` using that name; both Subscriptions' CE selectors resolve to the same ClusterCatalog.
- **V3.14** Two CatalogSources in different namespaces share a name **but** have different images → `migrate-catalogs-v0-to-v1` creates two ClusterCatalogs named `<name>-<namespace-A>` and `<name>-<namespace-B>`; each Subscription's CE selector resolves to the correct ClusterCatalog by image match.
- **V3.15** CatalogSource `spec.priority` value outside `int32` range → reported as not migratable and skipped by default; with `--acknowledge-priority-overflow` the value is capped at `math.MaxInt32` / `math.MinInt32` and migration proceeds.
- **V3.16** A pre-existing `ClusterCatalog` whose `spec.source.image.ref` matches the CatalogSource image is adopted (not duplicated); `migrate-catalogs-v0-to-v1` reports it as already covered and sets `olm.operatorframework.io/migrated-from-catalogsource: <namespace>/<name>` on the ClusterCatalog if the annotation is not already present. Running `migrate-catalogs-v0-to-v1` against the Red Hat default catalogs (which already exist as ClusterCatalogs) produces no new ClusterCatalogs and leaves the existing annotations unchanged.
- **V3.17** Two CatalogSources from different namespaces both map to the same ClusterCatalog (same image) → the `migrated-from-catalogsource` annotation is set exactly once by whichever CatalogSource is processed first; subsequent processing of the other CatalogSource leaves the annotation unchanged.
- **V3.18 (R2.6)** `convert <operator> -n <ns> --backup <directory>` writes Subscription, OperatorGroup, CSV, and InstallPlan YAML before any deletions. Include the profiled plan and only plans in the Subscription namespace whose CSV-name list or resolving step matches the installed CSV; omit unrelated plans. Deduplicate plans by namespace/name, retaining both when names collide across namespaces, while keeping `installplans/<name>.yaml` for unambiguous names. Verify each manifest's API version, kind, and identity. The directory is created if absent; listing or write failures warn without blocking migration or losing the authoritative CE annotation backup.
- **V3.19 (R1.2)** `migrate-catalogs-v0-to-v1 --delete-catalogsource` deletes the CatalogSource only when both conditions are met: the flag is passed **and** a fresh Subscription list shows no reference; when one or both conditions are not met, the CatalogSource is left in place. A list failure reports an error and retains the source; an already-deleted source is treated as cleaned up.
- **V3.20 (R1.2)** Catalog migration retains one result per CatalogSource while its progress callback emits typed scan, per-source, note, and failure events. `--output=jsonl` produces parseable progress, result, and terminal-error records with source targets and catalog outcome data; default text output remains readable. Invalid output formats fail before migration, and a failed progress write in either mode makes the command fail even when no catalog results exist. Operator commands likewise fail on text or JSONL progress-write errors without emitting a successful check, scan, or conversion result afterward.
- **V3.21** If the selected `ClusterCatalog` name already exists or was selected earlier in the same run with a different image, catalog migration reports an error and preserves the conflicting CatalogSource. If multiple existing catalogs match an image, selection is deterministic: prefer the selected name, then the lexicographically first name.

## V4. Edge-case tests (R9)

- **V4.1** Two operators in one namespace: migrating one leaves the OperatorGroup intact.
- **V4.2** Two operators sharing a CRD: migration and controller revisions handle the shared resource without a collision error.
- **V4.3** Operator not at steady state → Ineligible (C8) with a clear reason.
- **V4.4** Dependency operator (`olm.generated-by` present / declares requirements) → flagged; an operator others depend on migrates but emits a dependents warning.
- **V4.5** OperatorCondition disambiguation: an operator with OLMv0-stamped OperatorCondition RBAC but **empty** `status.conditions` is **Eligible** (RBAC is not treated as usage).
- **V4.6** Large bundle exceeding inline size limits migrates successfully via SecretPacker.
- **V4.7** Namespace change copies `pod-security.kubernetes.io/*` and `security.openshift.io/scc.podSecurityLabelSync` to the new namespace. An existing target with no explicit PSA `enforce` label is rejected when the source sets one, because its cluster default is not observable. Collected source Deployments scale to zero before target creation so two controllers do not overlap. They return to their original replica count only when target COD creation failed before it may have reconciled; otherwise migration reports that the target may be active, leaves the source scaled down, and refuses automatic OLMv0 recovery. The target operator resources are present and their collected source copies are removed. The fixture scenario retains the old namespace by default; the live scenario passes `--acknowledge-namespace-delete` and verifies the source namespace is deleted after OLMv0 finalizes its CSV.
- **V4.8** System-managed namespace: against the pinned experimental operator-controller revision,
  explicit system-managed conversion omits `ClusterExtension.spec.namespace`, prepares the
  bundle-metadata namespace for the COD rollout, includes it in the migration revision,
  and verifies the catalog revision takes Namespace ownership while OLMv1 manages the installation there.
  The same invocation against a CRD that requires the field is rejected before mutation with an
  actionable error. A conversion with neither namespace flag continues to use the Subscription
  namespace.

## V5. End-to-end scenario (kind)

- **V5.1** Bootstrap kind with OLMv0 + OLMv1 side-by-side.
- **V5.2** Install an AllNamespaces operator via an OLMv0 Subscription; confirm healthy.
- **V5.3** `migrate-catalogs-v0-to-v1` → CatalogSource becomes a serving ClusterCatalog.
- **V5.4** `check <operator> -n <ns>` → all green (catalog now found).
- **V5.5** `convert <operator> -n <ns> --dry-run` → lists resources incl. CRDs (`None`).
- **V5.6** `convert <operator> -n <ns>` → CE `Installed=True`; Subscription/CSV deleted; CRDs adopted (demonstrates close-to-zero downtime with namespace unchanged).
- **V5.7** Upgrade via OLMv1 → CRDs updated through the normal bundle lifecycle.
- **V5.8** `rollback <ce-name> --acknowledge-installed` → Subscription restored, CE and COS revisions deleted, preserved Deployments released from OLMv1 ownership; a second `convert` creates new CE/COS UIDs, installs successfully, and adopts the same Deployment UIDs.
  Also verify the COD is deleted and no COS remains in its group, while the Deployment UID and availability are preserved. Fixture tests assert restored Subscription state; OLMv0 reconciliation requires the live environment.
- **V5.9** Fresh cluster with operators in all four states → `check --all` → correct four-section output; `convert --all` warns on Conflicts and migrates only Eligible.
- **V5.10** On a COD-capable controller, fixture migration creates one COD named for the CE. Catalog handoff retains that COD's UID, establishes CE ownership of the COD and COD ownership of successive COS revisions in the same group, and retains the migration revision (`None`) alongside a new catalog revision (`Prevent`). Verify the migration COS retains its UID and all later revisions use Prevent while the initial revision retains None. Run handoff and fixture conversion/rollback (V5.8) in the dedicated COD CI job, collecting coverage separately from the other fixture tests.

## V6. Non-functional (Jira deployment considerations)

- **V6.1** Works on all node topologies: SNO, compact (3-node), and multi-node.
- **V6.2** No architecture-specific behavior (x86_64, aarch64, ppc64le, s390x).
- **V6.3** Works connected and in restricted networks (catalog resolution by package name against pre-mirrored catalogs).
- **V6.4** Only AllNamespaces install mode is produced (Own/Single converted with acknowledgment).
- **V6.5** Self-managed, classic (standalone) clusters. HCP explicitly not covered (R10).

## V7. Deliverable checks

- **V7.1** Repo at `/home/tshort/git/operator-framework/library-olm` with a pushed public personal remote; `specs/20260821-migration-v0-to-v1/` holds README, requirements, plan, validation.
- **V7.2** `requirements.md` covers every Subscription (R4), OperatorGroup (R6), and CatalogSource (R8) spec field, plus the full ClusterExtension target mapping (R7).
- **V7.3** `plan.md` has 8 phases + the cross-repo prerequisite, each with an exit criterion.
- **V7.4** This traceability table has no requirement without at least one validation item.

---

## Traceability

| Requirement | Validated by |
|---|---|
| R1.1 Library API | V1.1–V1.7 (via library calls), V3.*, V4.* |
| R1.2 Two CLIs | V1.*, V3.8–V3.11, V3.13–V3.19, V5 |
| R1.3 Four-state classification | V1.6, V2.1–V2.11, V5 |
| R1.4 `--all` ordering | V1.6 |
| R1.5 Batch failure / `--continue-on-error` | V1.7 |
| R1.6 Non-interactive | V1.8 |
| R1.7 Downtime posture | V5.6 (namespace unchanged), V4.7 (namespace change) |
| R1.8 Recovery | V1.4, V1.5 |
| R2.1 v0 module + CI | V7.1, V7.3 |
| R2.2 ClusterObjectSet rename | V1.3 (COD creates COS revisions), V4.6 |
| R2.3 Wait for COD rollout; no status writes | V1.3 |
| R2.4 SecretPacker + collision handling | V1.2, V4.2, V4.6 |
| R2.5 CE annotations | V3.6 |
| R2.6 `--backup <directory>` flag | V3.18 |
| R2.7 Boxcutter phase 2 | V1.2–V1.4, V1.9–V1.10, V5.8, V5.10 |
| R3 C1–C10 (including C1a) | V2.1–V2.11 (including V2.1a) |
| R4 Subscription fields | V3.1–V3.3, V3.12, V4.4 |
| R5 Resource collection strategy | V1.3, V4.2, V4.6 |
| R6 OperatorGroup fields | V2.1, V2.7, V3.5, V3.7, V4.7 |
| R7 ClusterExtension mapping | V3.1–V3.6, V3.12, V4.8 |
| R8 CatalogSource→ClusterCatalog | V3.8–V3.11, V3.13–V3.17, V3.19 |
| R9 Edge cases | V4.1–V4.8 |
| R10 Non-goals | V6.4, V6.5 |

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

The protected COD handoff must reject stale identity, generation, readiness, ownership,
and concurrent updates. Patch rejection or an uncertain response must not create a CE
or restart OLMv0. A subsequent template containing an unrelated existing ConfigMap
must report `RevisionObjectCollision` without changing its UID, data, labels, or owners.
The protection transition may create an intermediate protected COS before the catalog
revision; tests must validate every later revision uses `Prevent` without assuming
that the catalog revision is always revision 2.

COD-only migration waits for the protected staging rollout to complete after changing the template to `Prevent`, before creating the ClusterExtension. Stale initial-generation readiness must not authorize catalog handoff.
