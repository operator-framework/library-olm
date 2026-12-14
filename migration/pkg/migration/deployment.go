package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	ocv1ac "github.com/operator-framework/operator-controller/applyconfigurations/api/v1"
)

const clusterObjectDeploymentCRDName = "clusterobjectdeployments.olm.operatorframework.io"

const rollbackDeploymentUIDsAnnotation = "olm.operatorframework.io/rollback-deployment-uids"

var deploymentNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// ensureClusterObjectDeploymentCRD requires a ready, non-deleting COD API with compatible revision entries.
func (m *Migrator) ensureClusterObjectDeploymentCRD(ctx context.Context) error {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := m.Client.Get(ctx, client.ObjectKey{Name: clusterObjectDeploymentCRDName}, &crd); err != nil {
		return fmt.Errorf("ClusterObjectDeployment CRD is required for COD migration: %w", err)
	}
	established := false
	for _, condition := range crd.Status.Conditions {
		established = established || condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue
	}
	if !established || crd.DeletionTimestamp != nil {
		return fmt.Errorf("ClusterObjectDeployment CRD is not established or is being deleted")
	}
	return nil
}

// prepareClusterObjectDeployment validates names and rejects occupied revision groups.
func (m *Migrator) prepareClusterObjectDeployment(ctx context.Context, name string, occupied map[string]deploymentOccupant) error {
	if len(name) > 52 || !deploymentNamePattern.MatchString(name) {
		return fmt.Errorf("ClusterObjectDeployment name %q must be 1–52 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit", name)
	}
	if err := m.ensureClusterObjectDeploymentCRD(ctx); err != nil {
		return err
	}
	var cod ocv1.ClusterObjectDeployment
	if err := m.Client.Get(ctx, client.ObjectKey{Name: name}, &cod); err == nil {
		return fmt.Errorf("ClusterObjectDeployment %s already exists", name)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check ClusterObjectDeployment %s: %w", name, err)
	}
	// An existing group must not be taken over merely because its deployment
	// is absent. Check conflicting labels and names too, before any OLMv0 objects are deleted.
	// A name already recorded in the inventory is rejected from that record.
	// A name the inventory left free is checked against the current list, because
	// a ClusterObjectSet may have appeared after name selection. Staging lists again.
	if occupied != nil {
		if state, taken := occupied[name]; taken {
			objectName := state.revision
			if objectName == "" {
				objectName = name
			}
			return fmt.Errorf("ClusterObjectSet %s already occupies migration group %s", objectName, name)
		}
		return m.ensureRevisionGroupAvailable(ctx, name)
	}
	var revisions ocv1.ClusterObjectSetList
	if err := m.Client.List(ctx, &revisions); err != nil {
		return fmt.Errorf("check migration revision group: %w", err)
	}
	for _, revision := range revisions.Items {
		if revision.Spec.Group == name || revision.Labels[LabelOwnerName] == name || revision.Name == name+"-1" {
			return fmt.Errorf("ClusterObjectSet %s already occupies migration group %s", revision.Name, name)
		}
	}
	return nil
}

// ensureRevisionGroupAvailable lists ClusterObjectSets again for one already
// chosen name. Name selection may reuse an earlier inventory, but staging must
// see a group that appeared after that list.
func (m *Migrator) ensureRevisionGroupAvailable(ctx context.Context, name string) error {
	var revisions ocv1.ClusterObjectSetList
	if err := m.Client.List(ctx, &revisions); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("check migration revision group: %w", err)
	}
	for _, revision := range revisions.Items {
		if revision.Spec.Group == name || revision.Labels[LabelOwnerName] == name || revision.Name == name+"-1" {
			return fmt.Errorf("ClusterObjectSet %s already occupies migration group %s", revision.Name, name)
		}
	}
	return nil
}

func (m *Migrator) createClusterObjectDeployment(ctx context.Context, opts Options, info *MigrationInfo, phases []*ocv1ac.ClusterObjectSetPhaseApplyConfiguration, marker string, resources *createdMigrationResources) error {
	cod, err := buildClusterObjectDeployment(opts, info, phases, marker)
	if err != nil {
		return err
	}
	// Create rather than apply: an existing deployment may already manage
	// workloads, and its mutable template must never be overwritten here.
	if err := m.Client.Create(ctx, cod); err != nil {
		if createWasRejected(err) {
			return fmt.Errorf("create ClusterObjectDeployment: %w", err)
		}
		if !apierrors.IsAlreadyExists(err) && m.resolveCreatedObject(context.WithoutCancel(ctx), cod, marker) {
			resources.cod = cod
		} else {
			resources.ownershipUnknown = true
		}
		return fmt.Errorf("create ClusterObjectDeployment: %w", err)
	}
	resources.cod = cod
	if err := m.waitForDeployment(ctx, cod); err != nil {
		return err
	}
	if err := m.protectDeploymentForAdoption(ctx, cod); err != nil {
		return err
	}
	// Keep the deployment non-adoptable until its protected rollout has completed.
	if err := m.waitForDeployment(ctx, cod); err != nil {
		return err
	}
	return m.enableDeploymentAdoption(ctx, cod)
}

// protectDeploymentForAdoption enables collision protection after the initial
// rollout without making the deployment adoptable. Concurrent changes fail closed.
func (m *Migrator) protectDeploymentForAdoption(ctx context.Context, created *ocv1.ClusterObjectDeployment) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cod ocv1.ClusterObjectDeployment
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(created), &cod); err != nil {
			return fmt.Errorf("get COD before protected handoff: %w", err)
		}
		if cod.UID != created.UID || cod.Generation != created.Generation || cod.DeletionTimestamp != nil || metav1.GetControllerOf(&cod) != nil || cod.Labels[controllerManagedByLabel] != "" || cod.Annotations[migrationInvocationAnnotation] != created.Annotations[migrationInvocationAnnotation] {
			return fmt.Errorf("migration ClusterObjectDeployment %s changed before protected handoff", cod.Name)
		}
		progress := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeProgressing)
		available := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeAvailable)
		if progress == nil || progress.ObservedGeneration != cod.Generation || progress.Status != metav1.ConditionFalse || progress.Reason != ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed || available == nil || available.ObservedGeneration != cod.Generation || available.Status != metav1.ConditionTrue {
			return fmt.Errorf("migration ClusterObjectDeployment %s is not ready for protected handoff", cod.Name)
		}
		before := cod.DeepCopy()
		cod.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionPrevent
		// PhaseSort and collected objects use None for initial adoption. Remove all
		// overrides so every subsequent object inherits the protected template.
		for i := range cod.Spec.Template.Spec.Phases {
			phase := &cod.Spec.Template.Spec.Phases[i]
			phase.CollisionProtection = ""
			for j := range phase.Objects {
				phase.Objects[j].CollisionProtection = ""
			}
		}
		if err := m.Client.Patch(ctx, &cod, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("protect COD before CE adoption: %w", err)
		}
		*created = cod
		return nil
	})
}

// enableDeploymentAdoption marks the COD adoptable only after its protected
// rollout has completed. Recheck identity and status on every conflict retry.
func (m *Migrator) enableDeploymentAdoption(ctx context.Context, created *ocv1.ClusterObjectDeployment) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cod ocv1.ClusterObjectDeployment
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(created), &cod); err != nil {
			return fmt.Errorf("get COD before enabling adoption: %w", err)
		}
		if cod.UID != created.UID || cod.Generation != created.Generation || cod.DeletionTimestamp != nil || metav1.GetControllerOf(&cod) != nil || cod.Labels[controllerManagedByLabel] != "" || cod.Annotations[migrationInvocationAnnotation] != created.Annotations[migrationInvocationAnnotation] || cod.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionPrevent {
			return fmt.Errorf("migration ClusterObjectDeployment %s changed before enabling adoption", cod.Name)
		}
		for _, phase := range cod.Spec.Template.Spec.Phases {
			if phase.CollisionProtection != "" {
				return fmt.Errorf("migration ClusterObjectDeployment %s has a phase collision-protection override", cod.Name)
			}
			for _, object := range phase.Objects {
				if object.CollisionProtection != "" {
					return fmt.Errorf("migration ClusterObjectDeployment %s has an object collision-protection override", cod.Name)
				}
			}
		}
		progress := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeProgressing)
		available := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeAvailable)
		if progress == nil || progress.ObservedGeneration != cod.Generation || progress.Status != metav1.ConditionFalse || progress.Reason != ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed || available == nil || available.ObservedGeneration != cod.Generation || available.Status != metav1.ConditionTrue {
			return fmt.Errorf("migration ClusterObjectDeployment %s protected rollout is not ready for adoption", cod.Name)
		}
		before := cod.DeepCopy()
		if cod.Labels == nil {
			cod.Labels = map[string]string{}
		}
		cod.Labels[controllerManagedByLabel] = "operator-controller"
		if err := m.Client.Patch(ctx, &cod, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("enable COD adoption: %w", err)
		}
		*created = cod
		return nil
	})
}

// waitForDeployment waits for the created deployment to complete its current rollout and become available.
func (m *Migrator) waitForDeployment(ctx context.Context, created *ocv1.ClusterObjectDeployment) error {
	var collision error
	err := wait.PollUntilContextTimeout(ctx, cosWaitPollInterval, cosWaitTimeout, true, func(ctx context.Context) (bool, error) {
		var cod ocv1.ClusterObjectDeployment
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(created), &cod); err != nil {
			return false, err
		}
		if cod.UID != created.UID || cod.Generation != created.Generation || cod.DeletionTimestamp != nil {
			return false, fmt.Errorf("migration ClusterObjectDeployment %s was replaced, changed or deleted", cod.Name)
		}
		collision = nil
		progress := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeProgressing)
		available := apimeta.FindStatusCondition(cod.Status.Conditions, ocv1.ClusterObjectDeploymentTypeAvailable)
		if progress != nil && progress.ObservedGeneration == cod.Generation {
			if progress.Status == metav1.ConditionFalse && progress.Reason != ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed {
				failure := fmt.Errorf("ClusterObjectDeployment %s rollout failed (%s): %s", cod.Name, progress.Reason, progress.Message)
				if progress.Reason != ocv1.ClusterObjectDeploymentReasonRevisionObjectCollision {
					return false, failure
				}
				// Ownership can briefly collide while sibling revisions hand off.
				// Continue observing; only actual completion permits migration.
				collision = failure
			}
			if progress.Status == metav1.ConditionFalse && progress.Reason == ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed &&
				available != nil && available.ObservedGeneration == cod.Generation && available.Status == metav1.ConditionTrue {
				return true, nil
			}
		}
		m.progress(ProgressEvent{Step: ProgressStepCreate, Status: ProgressWaiting, Message: fmt.Sprintf("Waiting for ClusterObjectDeployment %s rollout completion and availability", cod.Name)})
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.Join(err, collision)
	}
	return err
}

// rollbackDeployment permits the COD API to be absent, but never hides
// authorization or transport errors. A foreign deployment blocks rollback.
func (m *Migrator) rollbackDeployment(ctx context.Context, ce *ocv1.ClusterExtension) (*ocv1.ClusterObjectDeployment, error) {
	var cod ocv1.ClusterObjectDeployment
	if err := m.Client.Get(ctx, client.ObjectKey{Name: ce.Name}, &cod); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get rollback ClusterObjectDeployment: %w", err)
	}
	owner := metav1.GetControllerOf(&cod)
	if owner != nil {
		if owner.Kind != ocv1.ClusterExtensionKind || owner.Name != ce.Name || owner.UID != ce.UID || owner.APIVersion != ocv1.GroupVersion.String() {
			return nil, fmt.Errorf("ClusterObjectDeployment %s is controlled by another owner", cod.Name)
		}
	} else if cod.Annotations[migrationInvocationAnnotation] == "" || cod.Annotations[MigratedFromSubscriptionAnnotation] != ce.Annotations[MigratedFromSubscriptionAnnotation] {
		return nil, fmt.Errorf("ClusterObjectDeployment %s has no verified migration ownership", cod.Name)
	}
	return &cod, nil
}

// stopRollbackDeployment runs after CE deletion begins, including on each
// rollback poll to catch a CE reconciliation that was already in flight.
func (m *Migrator) stopRollbackDeployment(ctx context.Context, ce *ocv1.ClusterExtension) (bool, error) {
	cod, err := m.rollbackDeployment(ctx, ce)
	if err != nil || cod == nil {
		return cod == nil && err == nil, err
	}
	// Retain verified identity across orphan deletion, late-created revisions,
	// and retries. A dangling reference is safe only when its UID was verified.
	if err := m.rememberRollbackDeployment(ctx, ce, cod); err != nil {
		return false, err
	}
	if cod.DeletionTimestamp == nil {
		if err := m.deleteTrackedResource(ctx, cod, client.PropagationPolicy("Orphan")); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("stop rollback ClusterObjectDeployment: %w", err)
		}
	}
	return false, nil
}

func rollbackDeploymentUIDs(ce *ocv1.ClusterExtension) ([]types.UID, error) {
	var uids []types.UID
	if saved := ce.Annotations[rollbackDeploymentUIDsAnnotation]; saved != "" {
		if err := json.Unmarshal([]byte(saved), &uids); err != nil {
			return nil, fmt.Errorf("decode verified rollback deployment UIDs: %w", err)
		}
	}
	return uids, nil
}

// rememberRollbackDeployment must only receive a COD verified by rollbackDeployment.
func (m *Migrator) rememberRollbackDeployment(ctx context.Context, ce *ocv1.ClusterExtension, cod *ocv1.ClusterObjectDeployment) error {
	if cod == nil {
		return nil
	}
	if cod.UID == "" {
		return fmt.Errorf("cannot record rollback ClusterObjectDeployment %s without UID", cod.Name)
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current ocv1.ClusterExtension
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &current); err != nil {
			return err
		}
		if current.UID != ce.UID {
			return fmt.Errorf("ClusterExtension %s changed during rollback", ce.Name)
		}
		uids, err := rollbackDeploymentUIDs(&current)
		if err != nil {
			return err
		}
		if !slices.Contains(uids, cod.UID) {
			before := current.DeepCopy()
			data, err := json.Marshal(append(uids, cod.UID))
			if err != nil {
				return err
			}
			if current.Annotations == nil {
				current.Annotations = map[string]string{}
			}
			current.Annotations[rollbackDeploymentUIDsAnnotation] = string(data)
			if err := m.Client.Patch(ctx, &current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
		*ce = current
		return nil
	})
	if err != nil {
		return fmt.Errorf("save verified rollback deployment UID: %w", err)
	}
	return nil
}

// listMigrationRevisions selects migration revisions and rejects conflicting ownership identities.
func (m *Migrator) listMigrationRevisions(ctx context.Context, ce *ocv1.ClusterExtension, list *ocv1.ClusterObjectSetList) error {
	if err := m.Client.List(ctx, list); err != nil {
		return err
	}
	selected := list.Items[:0]
	for _, revision := range list.Items {
		if revision.Spec.Group == ce.Name || revision.Labels[LabelOwnerName] == ce.Name || revision.Name == ce.Name+"-1" {
			if err := m.validateRollbackRevision(ctx, &revision, ce); err != nil {
				return err
			}
			selected = append(selected, revision)
		}
	}
	list.Items = selected
	return nil
}

// validateRollbackRevision requires the expected revision group and verifies controller ancestry before deletion.
func (m *Migrator) validateRollbackRevision(ctx context.Context, revision *ocv1.ClusterObjectSet, ce *ocv1.ClusterExtension) error {
	name := ce.Name
	if revision.Spec.Group != name {
		return fmt.Errorf("migration ClusterObjectSet %s belongs to another group %q", revision.Name, revision.Spec.Group)
	}
	if owner := revision.Labels[LabelOwnerName]; owner != "" && owner != name {
		return fmt.Errorf("migration ClusterObjectSet %s belongs to another extension %q", revision.Name, owner)
	}
	owner := metav1.GetControllerOf(revision)
	if owner == nil {
		// Staging revisions and revisions orphaned during rollback have no
		// controller. Their required group was verified above.
		return nil
	}
	unverified := fmt.Errorf("migration ClusterObjectSet %s is controlled by another or unverified owner", revision.Name)
	if owner.APIVersion != ocv1.GroupVersion.String() || owner.Name != name || owner.UID == "" {
		return unverified
	}
	switch owner.Kind {
	case ocv1.ClusterExtensionKind:
		if owner.UID == ce.UID {
			return nil
		}
	case ocv1.ClusterObjectDeploymentKind:
		uids, err := rollbackDeploymentUIDs(ce)
		if err != nil {
			return err
		}
		if slices.Contains(uids, owner.UID) {
			return nil
		}
		cod, err := m.rollbackDeployment(ctx, ce)
		if err != nil {
			return err
		}
		if cod != nil && owner.UID == cod.UID {
			return nil
		}
	}
	return unverified
}

// buildClusterObjectDeployment constructs the same candidate for validation and creation.
func buildClusterObjectDeployment(opts Options, info *MigrationInfo, phases []*ocv1ac.ClusterObjectSetPhaseApplyConfiguration, marker string) (*ocv1.ClusterObjectDeployment, error) {
	annotations := map[string]string{
		MigratedFromSubscriptionAnnotation: fmt.Sprintf("%s/%s", opts.SubscriptionNamespace, opts.SubscriptionName),
		migrationInvocationAnnotation:      marker,
		LabelPackageName:                   info.PackageName,
		LabelBundleName:                    info.BundleName,
		LabelBundleVersion:                 info.Version,
	}
	addStagingBackup(annotations, info)
	if info.BundleImage != "" {
		annotations[LabelBundleReference] = info.BundleImage
	}
	configuration := ocv1ac.ClusterObjectDeployment(opts.ClusterExtensionName).
		WithAnnotations(annotations).
		WithLabels(map[string]string{LabelOwnerKind: ocv1.ClusterExtensionKind, LabelOwnerName: opts.ClusterExtensionName}).
		WithSpec(ocv1ac.ClusterObjectDeploymentSpec().WithTemplate(
			ocv1ac.ClusterObjectDeploymentTemplate().
				WithMetadata(ocv1ac.ClusterObjectDeploymentTemplateMetadata().
					WithLabels(map[string]string{LabelOwnerKind: ocv1.ClusterExtensionKind, LabelOwnerName: opts.ClusterExtensionName}).
					WithAnnotations(annotations)).WithSpec(
				ocv1ac.ClusterObjectDeploymentTemplateSpec().WithPhases(phases...).WithCollisionProtection(ocv1.CollisionProtectionNone))))
	data, err := json.Marshal(configuration)
	if err != nil {
		return nil, fmt.Errorf("marshal ClusterObjectDeployment: %w", err)
	}
	var cod ocv1.ClusterObjectDeployment
	if err := json.Unmarshal(data, &cod); err != nil {
		return nil, fmt.Errorf("decode ClusterObjectDeployment: %w", err)
	}
	return &cod, nil
}

// ensureValidClusterExtensionName keeps a target name that already passes
// deploymentNamePattern. A Classic Subscription name that does not, such as
// 3scale-community-operator, is replaced with an ext- prefix. The Subscription
// name itself is left unchanged so rollback can still find the source.
// An existing target annotated for this Subscription is an error. That includes
// a collision suffix and a name chosen earlier with --ce-name. A suffix is used
// only when an earlier generated name belongs to an unrelated object. A legal
// name already chosen by an earlier operator in this batch dry-run stops the
// preview. Nothing has been created, so the error says that name is already planned.
func (m *Migrator) ensureValidClusterExtensionName(ctx context.Context, opts Options) (Options, error) {
	opts.ApplyDefaults()
	subRef := fmt.Sprintf("%s/%s", opts.SubscriptionNamespace, opts.SubscriptionName)
	occupied, err := m.deploymentNameIndex(ctx, subRef)
	if err != nil {
		return opts, err
	}
	opts.deploymentNames = occupied
	if err := existingOwnedTargetError(occupied, subRef); err != nil {
		return opts, err
	}
	current := opts.ClusterExtensionName
	if deploymentNameValid(current) {
		if slices.Contains(opts.ReservedTargetNames, current) {
			return opts, fmt.Errorf("ClusterExtension %s is already planned by an earlier operator in this dry-run", current)
		}
		m.ResolvedClusterExtensionName = opts.ClusterExtensionName
		return opts, nil
	}
	unique, err := uniqueDeploymentName(fallbackDeploymentName(current), subRef, occupied, opts.ReservedTargetNames)
	if err != nil {
		return opts, err
	}
	opts.ClusterExtensionName = unique
	m.ResolvedClusterExtensionName = unique
	m.progress(ProgressEvent{
		Step:    ProgressStepPrepare,
		Status:  ProgressNote,
		Message: fmt.Sprintf("Target name %q is not valid for ClusterObjectDeployment. Using %q.", current, unique),
	})
	return opts, nil
}

func deploymentNameValid(name string) bool {
	return len(name) <= 52 && deploymentNamePattern.MatchString(name)
}

// fallbackDeploymentName turns an illegal target into a legal one without
// changing names that are already legal.
func fallbackDeploymentName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), "-")
	if cleaned == "" {
		cleaned = "operator"
	}
	if cleaned[0] < 'a' || cleaned[0] > 'z' {
		cleaned = "ext-" + cleaned
	}
	return fitDeploymentName(cleaned, "")
}

// matchesSanitizedDeploymentName reports whether actual is a name
// uniqueDeploymentName can select for requested. The first candidate is the
// ext- form. Later candidates are the collision suffixes -2 through -50.
// A 52-character candidate that already ends in one of those suffixes is not
// counted twice. The search then uses -51 so 50 distinct names remain.
// A shorter name never receives -51.
func matchesSanitizedDeploymentName(requested, actual string) bool {
	for _, candidate := range deploymentNameCandidates(fallbackDeploymentName(requested)) {
		if candidate == actual {
			return true
		}
	}
	return false
}

// deploymentNameCandidates returns up to 50 distinct legal names derived from
// base. The search stops at the first 50 unique names and does not go past -51.
func deploymentNameCandidates(base string) []string {
	candidates := make([]string, 0, 50)
	seen := make(map[string]struct{}, 50)
	for n := 1; len(candidates) < 50 && n <= 51; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		candidate := fitDeploymentName(base, suffix)
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		candidates = append(candidates, candidate)
	}
	return candidates
}

// uniqueDeploymentName returns the first legal candidate that no other object
// occupies. subRef is "<namespace>/<name>" of the source Subscription. occupied
// is the inventory ensureValidClusterExtensionName already loaded. Any object
// already annotated for that Subscription is an error, including a target
// whose name this sanitizer would not generate, such as --ce-name three-scale.
// reserved lists target names already chosen by earlier operators in this
// batch dry-run; they are treated as taken. A suffix is selected only when
// the earlier candidates are occupied by unrelated objects.
func uniqueDeploymentName(base, subRef string, occupied map[string]deploymentOccupant, reserved []string) (string, error) {
	seen := make(map[string]deploymentOccupant, len(occupied)+len(reserved))
	for k, v := range occupied {
		seen[k] = v
	}
	for _, name := range reserved {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; !ok {
			seen[name] = deploymentOccupant{}
		}
	}
	if err := existingOwnedTargetError(seen, subRef); err != nil {
		return "", err
	}
	for _, candidate := range deploymentNameCandidates(base) {
		if _, taken := seen[candidate]; !taken {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no available migration target name based on %q; pass --ce-name to choose a ClusterExtension name", base)
}

// existingOwnedTargetError reports every target already annotated for subRef.
// Names are sorted so the error stays stable when several targets match.
// The remedy depends on what was left behind. A ClusterExtension owned by this
// Subscription can be rolled back. A ClusterObjectDeployment without one may
// hold the only backup, so the error says to preserve it rather than delete it.
func existingOwnedTargetError(occupied map[string]deploymentOccupant, subRef string) error {
	var names, extensions, deployments []string
	for name, state := range occupied {
		if !state.owned {
			continue
		}
		names = append(names, name)
		if state.extensionOwned {
			extensions = append(extensions, name)
		}
		if state.deploymentOwned {
			deployments = append(deployments, name)
		}
	}
	slices.Sort(names)
	slices.Sort(extensions)
	slices.Sort(deployments)
	var base string
	switch len(names) {
	case 0:
		return nil
	case 1:
		base = fmt.Sprintf("migration target %s already exists for Subscription %s", names[0], subRef)
	default:
		base = fmt.Sprintf("migration targets %s already exist for Subscription %s", strings.Join(names, ", "), subRef)
	}
	if len(extensions) > 0 {
		return fmt.Errorf("%s; rollback or cleanup ClusterExtension %s", base, strings.Join(extensions, ", "))
	}
	if len(deployments) > 0 {
		return fmt.Errorf("%s; no ClusterExtension exists. Preserve the backup and managed resources in ClusterObjectDeployment %s before releasing it, then retry", base, strings.Join(deployments, ", "))
	}
	return fmt.Errorf("%s", base)
}

func fitDeploymentName(base, suffix string) string {
	limit := 52 - len(suffix)
	if limit < 1 {
		limit = 1
	}
	name := base
	if len(name) > limit {
		name = name[:limit]
	}
	name = strings.TrimRight(name, "-")
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = "ext"
	}
	name += suffix
	if len(name) > 52 {
		name = strings.TrimRight(name[:52], "-")
	}
	return name
}

// deploymentOccupant records a name that already has a migration object.
// owned is true when one of those objects is annotated for the source Subscription.
// revision is the ClusterObjectSet object name when the key came from a revision.
// extension and deployment record which object kinds were seen under this name.
// extensionOwned and deploymentOwned stay separate so a shared name does not
// attribute one Subscription's ClusterExtension to another Subscription's deployment.
type deploymentOccupant struct {
	owned           bool
	revision        string
	extension       bool
	deployment      bool
	extensionOwned  bool
	deploymentOwned bool
}

// deploymentNameIndex records every ClusterExtension, ClusterObjectDeployment,
// and ClusterObjectSet group that already occupies a migration target name.
// Listing those cluster-scoped resources is required even for a legal requested
// name, because a prior target may use a different name. A missing API is
// ignored. A permission error is returned to the caller. Presence in the map
// means the name is taken.
func (m *Migrator) deploymentNameIndex(ctx context.Context, subRef string) (map[string]deploymentOccupant, error) {
	index := map[string]deploymentOccupant{}
	note := func(name string, annotations map[string]string, revision string, extension, deployment bool) {
		if name == "" {
			return
		}
		state := index[name]
		owned := subRef != "" && annotations[MigratedFromSubscriptionAnnotation] == subRef
		if extension {
			state.extension = true
			state.extensionOwned = state.extensionOwned || owned
		}
		if deployment {
			state.deployment = true
			state.deploymentOwned = state.deploymentOwned || owned
		}
		state.owned = state.owned || owned
		if revision != "" {
			state.revision = revision
		}
		index[name] = state
	}

	var extensions ocv1.ClusterExtensionList
	if err := m.Client.List(ctx, &extensions); err != nil {
		if !apimeta.IsNoMatchError(err) {
			return nil, fmt.Errorf("check ClusterExtension names: %w", err)
		}
	} else {
		for _, extension := range extensions.Items {
			note(extension.Name, extension.Annotations, "", true, false)
		}
	}

	var deployments ocv1.ClusterObjectDeploymentList
	if err := m.Client.List(ctx, &deployments); err != nil {
		if !apimeta.IsNoMatchError(err) {
			return nil, fmt.Errorf("check ClusterObjectDeployment names: %w", err)
		}
	} else {
		for _, deployment := range deployments.Items {
			note(deployment.Name, deployment.Annotations, "", false, true)
		}
	}

	var revisions ocv1.ClusterObjectSetList
	if err := m.Client.List(ctx, &revisions); err != nil {
		if !apimeta.IsNoMatchError(err) {
			return nil, fmt.Errorf("check migration target names: %w", err)
		}
	} else {
		for _, revision := range revisions.Items {
			note(revision.Spec.Group, revision.Annotations, revision.Name, false, false)
			if revision.Labels != nil {
				note(revision.Labels[LabelOwnerName], revision.Annotations, revision.Name, false, false)
			}
			if strings.HasSuffix(revision.Name, "-1") {
				// The object name is not a second migration target. Marking the
				// trimmed name occupied must not copy this revision's owner.
				note(strings.TrimSuffix(revision.Name, "-1"), nil, revision.Name, false, false)
			}
		}
	}
	return index, nil
}
