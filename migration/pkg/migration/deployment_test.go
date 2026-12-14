package migration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
)

func readyDeployment() *ocv1.ClusterObjectDeployment {
	return &ocv1.ClusterObjectDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "deployment", Generation: 2},
		Status: ocv1.ClusterObjectDeploymentStatus{Conditions: []metav1.Condition{
			{Type: ocv1.ClusterObjectDeploymentTypeProgressing, Status: metav1.ConditionFalse, Reason: ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed, ObservedGeneration: 2},
			{Type: ocv1.ClusterObjectDeploymentTypeAvailable, Status: metav1.ConditionTrue, ObservedGeneration: 2},
		}},
	}
}

func TestDeploymentReadiness(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*ocv1.ClusterObjectDeployment)
		wantError   bool
		wantMessage string
	}{
		{name: "completed and available", change: func(*ocv1.ClusterObjectDeployment) {}},
		{name: "stale completion", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[0].ObservedGeneration = 1 }, wantError: true},
		{name: "stale availability", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[1].ObservedGeneration = 1 }, wantError: true},
		{name: "still progressing", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[0].Status = metav1.ConditionTrue }, wantError: true},
		{name: "unavailable", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[1].Status = metav1.ConditionFalse }, wantError: true},
		{name: "deadline exceeded", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Status.Conditions[0].Reason = ocv1.ClusterObjectDeploymentReasonProgressDeadlineExceeded
			c.Status.Conditions[0].Message = "rollout exceeded its progress deadline"
		}, wantError: true, wantMessage: "rollout exceeded its progress deadline"},
		{name: "replaced", change: func(c *ocv1.ClusterObjectDeployment) { c.UID = "replacement" }, wantError: true},
		{name: "template changed", change: func(c *ocv1.ClusterObjectDeployment) { c.Generation++ }, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := readyDeployment()
			current := created.DeepCopy()
			tc.change(current)
			m := migrationTestClient(t, current)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			err := m.waitForDeployment(ctx, created)
			if (err != nil) != tc.wantError {
				t.Fatalf("wait error = %v, want error %v", err, tc.wantError)
			}
			if tc.wantMessage != "" {
				if !strings.Contains(err.Error(), tc.wantMessage) {
					t.Fatalf("wait error = %v, want diagnostic %q", err, tc.wantMessage)
				}
				if ctx.Err() != nil {
					t.Fatalf("wait exhausted context instead of failing promptly: %v", ctx.Err())
				}
			}
		})
	}
}

// TestPrepareDeployment covers invalid names, unavailable APIs, and occupied deployment identities.
func TestPrepareDeployment(t *testing.T) {
	crd := establishedClusterObjectDeploymentCRD()
	ctx := context.Background()
	if err := migrationTestClient(t).prepareClusterObjectDeployment(ctx, "example", nil); err == nil {
		t.Fatal("accepted missing CRD")
	}
	if err := migrationTestClient(t, crd).prepareClusterObjectDeployment(ctx, "example", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "Upper", "1example", "trailing-", strings.Repeat("a", 53)} {
		if err := migrationTestClient(t, crd).prepareClusterObjectDeployment(ctx, name, nil); err == nil {
			t.Fatalf("accepted invalid name %q", name)
		}
	}
	if err := migrationTestClient(t, crd, readyDeployment()).prepareClusterObjectDeployment(ctx, "example", nil); err == nil {
		t.Fatal("accepted existing deployment")
	}
	for _, revision := range []*ocv1.ClusterObjectSet{
		{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: ocv1.ClusterObjectSetSpec{Group: "example"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{LabelOwnerName: "example"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "example-1"}},
	} {
		if err := migrationTestClient(t, crd, revision).prepareClusterObjectDeployment(ctx, "example", nil); err == nil {
			t.Fatal("accepted occupied revision group")
		}
	}
	crd.Status.Conditions = nil
	if err := migrationTestClient(t, crd).prepareClusterObjectDeployment(ctx, "example", nil); err == nil {
		t.Fatal("accepted unestablished CRD")
	}
}

func TestDeploymentInvalidSpecification(t *testing.T) {
	cod := readyDeployment()
	cod.Status.Conditions[0].Reason = ocv1.ClusterObjectDeploymentReasonInvalidSpecification
	cod.Status.Conditions[0].Message = "invalid template annotation"
	m := migrationTestClient(t, cod)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := m.waitForDeployment(ctx, cod)
	if err == nil || !strings.Contains(err.Error(), "invalid template annotation") || ctx.Err() != nil {
		t.Fatalf("expected immediate diagnostic, got %v (context: %v)", err, ctx.Err())
	}
	cod.Status.Conditions[0].ObservedGeneration--
	m = migrationTestClient(t, cod)
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.waitForDeployment(ctx, cod); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stale invalid specification must not fail current rollout: %v", err)
	}
}

func TestDeploymentTerminalRevisionFailures(t *testing.T) {
	for _, reason := range []string{
		ocv1.ClusterObjectDeploymentReasonRevisionInvalidSpecification,
		ocv1.ClusterObjectDeploymentReasonUnmanagedRevision,
		"FutureTerminalReason",
	} {
		t.Run(reason, func(t *testing.T) {
			cod := readyDeployment()
			cod.Status.Conditions[0].Reason = reason
			cod.Status.Conditions[0].Message = "actionable controller diagnostic"
			m := migrationTestClient(t, cod)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := m.waitForDeployment(ctx, cod)
			if err == nil || !strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), cod.Status.Conditions[0].Message) || ctx.Err() != nil {
				t.Fatalf("expected immediate diagnostic for %s, got %v (context: %v)", reason, err, ctx.Err())
			}
			cod.Status.Conditions[0].ObservedGeneration--
			m = migrationTestClient(t, cod)
			staleCtx, cancelStale := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancelStale()
			if err := m.waitForDeployment(staleCtx, cod); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stale terminal reason must not fail the current rollout: %v", err)
			}
		})
	}
}

// TestRequiredDeploymentPrerequisite rejects absent or unavailable COD support without falling back to direct COS creation.
func TestRequiredDeploymentPrerequisite(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		present, established, failDiscovery bool
	}{
		{name: "absent blocks migration"},
		{name: "present uses COD", present: true, established: true},
		{name: "unready does not fall back", present: true},
		{name: "discovery failure does not fall back", failDiscovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cosCRD := establishedClusterObjectSetCRD()
			m := migrationTestClient(t, cosCRD)
			if tc.present {
				codCRD := establishedClusterObjectDeploymentCRD()
				codCRD.Name = clusterObjectDeploymentCRDName
				codCRD.ResourceVersion = ""
				if !tc.established {
					codCRD.Status.Conditions = nil
				}
				if err := m.Client.Create(context.Background(), codCRD); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failDiscovery {
				m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == clusterObjectDeploymentCRDName {
						return errors.New("discovery denied")
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			// Missing or unreadable COD support must never fall back to direct COS creation.
			_, err := m.PrepareClusterObjectSet(context.Background(), Options{SubscriptionName: "example", SystemNamespace: "controller"})
			wantError := tc.failDiscovery || !tc.present || !tc.established
			if (err != nil) != wantError {
				t.Fatalf("error = %v, want error %v", err, wantError)
			}
		})
	}
}

func TestRollbackDeploymentOwnership(t *testing.T) {
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns/sub"}}}
	for _, tc := range []struct {
		name        string
		owner       *metav1.OwnerReference
		annotations map[string]string
		wantError   bool
	}{
		{name: "controlled", owner: metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))},
		{name: "foreign controller", owner: &metav1.OwnerReference{APIVersion: ocv1.GroupVersion.String(), Kind: ocv1.ClusterExtensionKind, Name: ce.Name, UID: "foreign", Controller: func() *bool { b := true; return &b }()}, wantError: true},
		{name: "migration staging", annotations: map[string]string{migrationInvocationAnnotation: "invocation", MigratedFromSubscriptionAnnotation: "ns/sub"}},
		{name: "unowned", wantError: true},
		{name: "different subscription", annotations: map[string]string{migrationInvocationAnnotation: "invocation", MigratedFromSubscriptionAnnotation: "other/sub"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cod := readyDeployment()
			cod.Annotations = tc.annotations
			if tc.owner != nil {
				cod.OwnerReferences = []metav1.OwnerReference{*tc.owner}
			}
			m := migrationTestClient(t, cod)
			_, err := m.rollbackDeployment(context.Background(), ce)
			if (err != nil) != tc.wantError {
				t.Fatalf("ownership error = %v, want error %v", err, tc.wantError)
			}
		})
	}
}

type completingDeploymentClient struct{ client.Client }

// Create simulates controller completion for deployment creation tests.
func (c completingDeploymentClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if cod, ok := obj.(*ocv1.ClusterObjectDeployment); ok {
		if cod.Labels[controllerManagedByLabel] != "" || cod.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionNone {
			return errors.New("initial COD must use None without its adoption label")
		}
		ready := readyDeployment()
		cod.UID, cod.Generation, cod.Status = ready.UID, ready.Generation, ready.Status
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestCreateDeploymentTemplate(t *testing.T) {
	m := migrationTestClient(t)
	m.Client = completingDeploymentClient{m.Client}
	resources := &createdMigrationResources{}
	err := m.createClusterObjectDeployment(context.Background(), Options{ClusterExtensionName: "example", SubscriptionNamespace: "ns", SubscriptionName: "sub"}, &MigrationInfo{PackageName: "package", BundleName: "bundle", Version: "1.0"}, nil, "invocation", resources)
	if err != nil {
		t.Fatal(err)
	}
	if resources.cod == nil || resources.cod.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionPrevent {
		t.Fatalf("unexpected deployment: %+v", resources.cod)
	}
	if resources.cod.Annotations[migrationInvocationAnnotation] != "invocation" {
		t.Fatal("missing recovery ownership marker")
	}
	if !reflect.DeepEqual(resources.cod.Spec.Template.Metadata.Annotations, resources.cod.Annotations) {
		t.Fatal("template must propagate bundle and migration annotations to revisions")
	}
	if resources.cod.Labels["app.kubernetes.io/managed-by"] != "operator-controller" {
		t.Fatal("missing COD adoption label required by operator-controller")
	}
	if metav1.GetControllerOf(resources.cod) != nil {
		t.Fatal("staging COD must remain ownerless until the CE adopts it")
	}
	if !reflect.DeepEqual(resources.cod.Spec.Template.Metadata.Labels, map[string]string{LabelOwnerKind: ocv1.ClusterExtensionKind, LabelOwnerName: "example"}) {
		t.Fatal("template must propagate extension identity labels to revisions")
	}
	var revisions ocv1.ClusterObjectSetList
	if err := m.Client.List(context.Background(), &revisions); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 0 {
		t.Fatal("migration created revisions instead of delegating to COD")
	}
	if err := m.createClusterObjectDeployment(context.Background(), Options{ClusterExtensionName: "example"}, &MigrationInfo{}, nil, "other", &createdMigrationResources{}); err == nil {
		t.Fatal("overwrote existing deployment")
	}
}

func TestRollbackRejectsForeignRevisionsBeforeStoppingDeployment(t *testing.T) {
	for _, tc := range []struct {
		name, revisionName, group, owner string
		controller                       *metav1.OwnerReference
	}{
		{name: "foreign initial group", revisionName: "example-1", group: "foreign"},
		{name: "foreign initial owner", revisionName: "example-1", owner: "foreign"},
		{name: "conflicting group member", revisionName: "example-2", group: "example", owner: "foreign"},
		{name: "foreign COD controller", revisionName: "example-2", group: "example", controller: metav1.NewControllerRef(&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "foreign"}}, ocv1.GroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind))},
		{name: "foreign CE controller", revisionName: "example-1", group: "example", controller: metav1.NewControllerRef(&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "foreign"}}, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension", Annotations: map[string]string{
				MigratedFromSubscriptionAnnotation:    "source/sub",
				MigrationSubscriptionBackupAnnotation: `{"name":"example","source":"catalog","sourceNamespace":"olm"}`,
			}}}
			cod := readyDeployment()
			cod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
			revision := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: tc.revisionName, Labels: map[string]string{LabelOwnerName: tc.owner}}, Spec: ocv1.ClusterObjectSetSpec{Group: tc.group}}
			if tc.controller != nil {
				revision.OwnerReferences = []metav1.OwnerReference{*tc.controller}
			}
			m := migrationTestClient(t, ce, cod, revision, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source"}})
			// Reject every mutation, including the finalizer update that precedes deletion.
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Fatal("rollback updated resources before validating revision ownership")
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("rollback deleted resources before validating revision ownership")
					return nil
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("rollback restored OLMv0 despite a foreign revision")
					return nil
				},
			})
			if err := m.Rollback(ctx, Options{ClusterExtensionName: ce.Name, AcknowledgeInstalled: true}); err == nil || (!strings.Contains(err.Error(), "belongs to another") && !strings.Contains(err.Error(), "controlled by another")) {
				t.Fatalf("rollback error = %v, want foreign revision rejection", err)
			}
		})
	}
}

// TestRollbackRevisionControllerOwnership checks that rollback rejects unrelated or unverified revision controllers.
func TestRollbackRevisionControllerOwnership(t *testing.T) {
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension"}}
	cod := readyDeployment()
	cod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
	for _, tc := range []struct {
		name       string
		owner      *metav1.OwnerReference
		missingCOD bool
		wantError  bool
	}{
		{name: "orphaned revision"},
		{name: "CE controller", owner: metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))},
		{name: "COD controller", owner: metav1.NewControllerRef(cod, ocv1.GroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind))},
		{name: "missing COD cannot verify UID", owner: metav1.NewControllerRef(cod, ocv1.GroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind)), missingCOD: true, wantError: true},
		{name: "wrong API group", owner: metav1.NewControllerRef(cod, corev1.SchemeGroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind)), wantError: true},
		{name: "wrong kind", owner: metav1.NewControllerRef(cod, ocv1.GroupVersion.WithKind("Other")), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := migrationTestClient(t, ce)
			if !tc.missingCOD {
				if err := m.Client.Create(context.Background(), cod.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
			revision := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "example-2"}, Spec: ocv1.ClusterObjectSetSpec{Group: ce.Name}}
			if tc.owner != nil {
				revision.OwnerReferences = []metav1.OwnerReference{*tc.owner}
			}
			if err := m.validateRollbackRevision(context.Background(), revision, ce); (err != nil) != tc.wantError {
				t.Fatalf("validation error = %v, want error %v", err, tc.wantError)
			}
		})
	}
	// A matching name cannot substitute for the required group.
	m := migrationTestClient(t, ce)
	for _, name := range []string{"example-1", "unrelated"} {
		revision := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{LabelOwnerName: ce.Name}}}
		if err := m.validateRollbackRevision(context.Background(), revision, ce); err == nil {
			t.Fatalf("validation of %s = %v", name, err)
		}
	}
}

func TestRollbackDeploymentAndUnlabelledRevisions(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension", Annotations: map[string]string{
		MigratedFromSubscriptionAnnotation:    "source/sub",
		MigrationSubscriptionBackupAnnotation: `{"name":"example","source":"catalog","sourceNamespace":"olm"}`,
	}}}
	cod := readyDeployment()
	cod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
	first := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "example-1", UID: "first"}, Spec: ocv1.ClusterObjectSetSpec{Group: ce.Name}}
	second := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "example-2", UID: "second"}, Spec: ocv1.ClusterObjectSetSpec{Group: ce.Name}}
	// The fake client deliberately leaves these references dangling when the
	// COD is deleted, simulating revisions not yet observed by the GC graph.
	first.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cod, ocv1.GroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind))}
	second.OwnerReferences = first.OwnerReferences
	unrelated := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "other-1"}, Spec: ocv1.ClusterObjectSetSpec{Group: "other"}}
	m := migrationTestClient(t, ce, cod, first, second, unrelated, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source"}})
	recorder := &deploymentDeletionClient{Client: m.Client, t: t}
	m.Client = recorder
	if err := m.Rollback(ctx, Options{ClusterExtensionName: ce.Name, AcknowledgeInstalled: true}); err != nil {
		t.Fatal(err)
	}
	if !recorder.stopped {
		t.Fatal("deployment was not stopped")
	}
	for _, obj := range []client.Object{ce, cod, first, second} {
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Fatalf("retained %T: %v", obj, err)
		}
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(unrelated), unrelated); err != nil {
		t.Fatal(err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: "source", Name: "sub"}, &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackRemembersDeletedDeploymentAcrossRetries(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension"}}
	cod := readyDeployment()
	cod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
	m := migrationTestClient(t, ce, cod)
	if _, err := m.stopRollbackDeployment(ctx, ce); err != nil {
		t.Fatal(err)
	}
	var retriedCE ocv1.ClusterExtension
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &retriedCE); err != nil {
		t.Fatal(err)
	}
	revision := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "late-revision", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cod, ocv1.GroupVersion.WithKind(ocv1.ClusterObjectDeploymentKind))}}, Spec: ocv1.ClusterObjectSetSpec{Group: ce.Name}}
	if err := m.validateRollbackRevision(ctx, revision, &retriedCE); err != nil {
		t.Fatalf("verified dangling owner rejected on retry: %v", err)
	}
	revision.OwnerReferences[0].UID = "unverified"
	if err := m.validateRollbackRevision(ctx, revision, &retriedCE); err == nil {
		t.Fatal("accepted unknown dangling owner UID")
	}
	retriedCE.Annotations[rollbackDeploymentUIDsAnnotation] = "invalid JSON"
	if err := m.validateRollbackRevision(ctx, revision, &retriedCE); err == nil {
		t.Fatal("ignored corrupt saved ownership")
	}
}

func TestRollbackPreservesDeploymentIfUIDCannotBeSaved(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "extension"}}
	cod := readyDeployment()
	cod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ce, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
	m := migrationTestClient(t, ce, cod)
	writeErr := errors.New("cannot save verified UID")
	m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return writeErr
		},
	})
	if _, err := m.stopRollbackDeployment(ctx, ce); !errors.Is(err, writeErr) {
		t.Fatalf("stop error = %v, want persistence failure", err)
	}
	var retained ocv1.ClusterObjectDeployment
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cod), &retained); err != nil || retained.DeletionTimestamp != nil {
		t.Fatalf("COD deletion started without persisting verified UID: %v", err)
	}
}

type deploymentDeletionClient struct {
	client.Client
	t       *testing.T
	stopped bool
}

// Delete checks that rollback stops the deployment before removing its revisions.
func (c *deploymentDeletionClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	options := (&client.DeleteOptions{}).ApplyOptions(opts)
	switch obj.(type) {
	case *ocv1.ClusterObjectDeployment:
		if options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationOrphan {
			c.t.Fatal("deployment deletion must orphan revisions")
		}
		c.stopped = true
	case *ocv1.ClusterObjectSet:
		if !c.stopped {
			c.t.Fatal("deleted revision while deployment was still active")
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// establishedClusterObjectDeploymentCRD returns an established COD API for fake-client lifecycle tests.
func establishedClusterObjectDeploymentCRD() *apiextensionsv1.CustomResourceDefinition {
	crd := establishedClusterObjectSetCRD()
	crd.Name = clusterObjectDeploymentCRDName
	return crd
}

func TestDeploymentCollisionWait(t *testing.T) {
	for _, resolves := range []bool{false, true} {
		t.Run(fmt.Sprint("resolves=", resolves), func(t *testing.T) {
			created := readyDeployment()
			current := created.DeepCopy()
			current.Status.Conditions[0].Reason = ocv1.ClusterObjectDeploymentReasonRevisionObjectCollision
			current.Status.Conditions[0].Message = "existing object is still owned"
			m := migrationTestClient(t, current)
			reads := 0
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				reads++
				if resolves && reads > 1 {
					obj.(*ocv1.ClusterObjectDeployment).Status = created.Status
				}
				return nil
			}})
			timeout := 50 * time.Millisecond
			if resolves {
				timeout = 2 * cosWaitPollInterval
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			err := m.waitForDeployment(ctx, created)
			if resolves {
				if err != nil || reads < 2 {
					t.Fatalf("transient collision did not resolve: %v", err)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "existing object is still owned") {
				t.Fatalf("persistent collision lost deadline or diagnostic: %v", err)
			}
		})
	}
}

// TestMissingCODBlocksMigrationBeforeMutation checks that missing COD support prevents destructive migration work.
func TestMissingCODBlocksMigrationBeforeMutation(t *testing.T) {
	sub, csv := healthySubscriptionFixtures()
	sub.Spec.CatalogSource = "catalog"
	sub.Spec.CatalogSourceNamespace = "catalogs"
	catalog := &operatorsv1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "catalog", Namespace: "catalogs"},
		Spec: operatorsv1alpha1.CatalogSourceSpec{
			SourceType: operatorsv1alpha1.SourceTypeGrpc,
			Image:      "registry.example/catalog:latest",
		},
	}
	m := migrationTestClient(t, sub, csv, catalog, establishedClusterObjectSetCRD())
	m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("created a resource without COD support")
			return nil
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			t.Fatal("updated a resource without COD support")
			return nil
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			t.Fatal("deleted a resource without COD support")
			return nil
		},
	})
	ctx := context.Background()
	opts := Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace}
	report, err := m.CheckReadiness(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, check := range report.Checks {
		if check.Name == "ClusterObjectDeployment API" && !check.Passed && strings.Contains(check.Message, clusterObjectDeploymentCRDName) {
			found = true
		}
	}
	if !found || len(report.FailedChecks()) != 1 {
		t.Fatalf("readiness did not report missing COD support: %+v", report)
	}
	if _, err := m.Gather(ctx, opts); err == nil || !strings.Contains(err.Error(), clusterObjectDeploymentCRDName) {
		t.Fatalf("dry-run Gather did not reject missing COD: %v", err)
	}
	if err := m.Migrate(ctx, opts); err == nil || !strings.Contains(err.Error(), "readiness checks failed (1 issues)") {
		t.Fatalf("migration did not reject missing COD at readiness: %v", err)
	}
}

// TestCreateMigrationResourcesSharesDefaults verifies COD and CE creation use the
// same defaulted identity and namespace, while retaining explicit CE names.
func TestCreateMigrationResourcesSharesDefaults(t *testing.T) {
	for _, name := range []string{"", "custom"} {
		t.Run("name="+name, func(t *testing.T) {
			m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					switch resource := obj.(type) {
					case *ocv1.ClusterObjectDeployment:
						ready := readyDeployment()
						resource.UID, resource.Generation, resource.Status = ready.UID, ready.Generation, ready.Status
					case *ocv1.ClusterExtension:
						resource.UID = "extension"
						resource.Status.Conditions = []metav1.Condition{{Type: ocv1.ClusterExtensionTypeInstalled, Status: metav1.ConditionTrue}}
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			opts := Options{SubscriptionName: "subscription", SubscriptionNamespace: "source", ClusterExtensionName: name, SystemNamespace: "controller"}
			if _, err := m.CreateMigrationResources(ctx, opts, &MigrationInfo{PackageName: "package", Channel: "stable"}, &Backup{}); err != nil {
				t.Fatal(err)
			}
			expected := name
			if expected == "" {
				expected = "subscription"
			}
			var cod ocv1.ClusterObjectDeployment
			if err := m.Client.Get(ctx, client.ObjectKey{Name: expected}, &cod); err != nil {
				t.Fatal(err)
			}
			var ce ocv1.ClusterExtension
			if err := m.Client.Get(ctx, client.ObjectKey{Name: expected}, &ce); err != nil {
				t.Fatal(err)
			}
			if cod.Spec.Template.Metadata.Labels[LabelOwnerName] != expected || ce.Spec.Namespace != "source" {
				t.Fatalf("inconsistent defaults: COD owner label=%q CE namespace=%q", cod.Spec.Template.Metadata.Labels[LabelOwnerName], ce.Spec.Namespace)
			}
		})
	}
}

// TestProtectedCODHandoff verifies the protection patch and refuses stale identity,
// status, ownership, and concurrent-write outcomes without enabling adoption.
func TestProtectedCODHandoff(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*ocv1.ClusterObjectDeployment)
		patchError error
	}{
		{name: "ready"},
		{name: "replacement", change: func(c *ocv1.ClusterObjectDeployment) { c.UID = "replacement" }},
		{name: "changed template", change: func(c *ocv1.ClusterObjectDeployment) { c.Generation++ }},
		{name: "stale progress", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[0].ObservedGeneration-- }},
		{name: "unavailable", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[1].Status = metav1.ConditionFalse }},
		{name: "already adoptable", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Labels = map[string]string{controllerManagedByLabel: "operator-controller"}
		}},
		{name: "different invocation", change: func(c *ocv1.ClusterObjectDeployment) { c.Annotations[migrationInvocationAnnotation] = "other" }},
		{name: "controlled", change: func(c *ocv1.ClusterObjectDeployment) {
			c.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(&ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "foreign", UID: "foreign"}}, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
		}},
		{name: "conflict", patchError: apierrors.NewConflict(schema.GroupResource{Resource: "clusterobjectdeployments"}, "example", errors.New("changed"))},
		{name: "transport", patchError: errors.New("connection reset")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := readyDeployment()
			created.Annotations = map[string]string{migrationInvocationAnnotation: "invocation"}
			created.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionNone
			created.Spec.Template.Spec.Phases = []ocv1.ClusterObjectSetPhase{{Name: "deploy", CollisionProtection: ocv1.CollisionProtectionNone, Objects: []ocv1.ClusterObjectSetObject{{CollisionProtection: ocv1.CollisionProtectionNone}}}}
			current := created.DeepCopy()
			if tc.change != nil {
				tc.change(current)
			}
			m := migrationTestClient(t, current)
			patched := false
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patched = true
				cod := obj.(*ocv1.ClusterObjectDeployment)
				data, err := patch.Data(obj)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), "resourceVersion") {
					t.Fatal("handoff patch lacks optimistic locking")
				}
				if cod.Labels[controllerManagedByLabel] != "" || cod.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionPrevent || cod.Spec.Template.Spec.Phases[0].CollisionProtection != "" || cod.Spec.Template.Spec.Phases[0].Objects[0].CollisionProtection != "" {
					t.Fatal("protection patch must keep adoption disabled and remove overrides")
				}
				if tc.patchError != nil {
					return tc.patchError
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			err := m.protectDeploymentForAdoption(t.Context(), created)
			wantError := tc.change != nil || tc.patchError != nil
			if (err != nil) != wantError {
				t.Fatalf("error=%v wantError=%v", err, wantError)
			}
			if tc.change != nil && patched {
				t.Fatal("patched changed or unready COD")
			}
			if tc.patchError != nil && !errors.Is(err, tc.patchError) {
				t.Fatalf("lost patch error: %v", err)
			}
			if wantError {
				var preserved ocv1.ClusterObjectDeployment
				if err := m.Client.Get(t.Context(), client.ObjectKey{Name: created.Name}, &preserved); err != nil {
					t.Fatal(err)
				}
				if preserved.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionNone {
					t.Fatal("failed handoff changed the stored template")
				}
			}
		})
	}
}

// TestProtectedCODFailurePreservesStaging refuses CE creation and OLMv0 recovery
// after an initial rollout timeout or an uncertain protection-patch outcome.
func TestProtectedCODFailurePreservesStaging(t *testing.T) {
	for _, mode := range []string{"wait timeout", "patch rejected", "patch response lost", "protected rollout timeout"} {
		t.Run(mode, func(t *testing.T) {
			m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
			patchAttempted := false
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					cod, ok := obj.(*ocv1.ClusterObjectDeployment)
					if !ok {
						t.Fatalf("unexpected creation during failed handoff: %T", obj)
					}
					if cod.Labels[controllerManagedByLabel] != "" {
						t.Fatal("initial COD is adoptable")
					}
					ready := readyDeployment()
					cod.UID, cod.Generation = ready.UID, ready.Generation
					if mode != "wait timeout" {
						cod.Status = ready.Status
					}
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					patchAttempted = true
					if mode == "protected rollout timeout" {
						if err := c.Patch(ctx, obj, p, opts...); err != nil {
							return err
						}
						cod := obj.(*ocv1.ClusterObjectDeployment)
						cod.Generation++ // The initial rollout status is now stale.
						return c.Update(ctx, cod)
					}
					if mode == "patch response lost" {
						if err := c.Patch(ctx, obj, p, opts...); err != nil {
							return err
						}
					}
					return errors.New("handoff patch failed")
				},
			})
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			result, err := m.CreateMigrationResources(ctx, Options{SubscriptionName: "example", SubscriptionNamespace: "source"}, &MigrationInfo{}, &Backup{})
			if err == nil || !result.TargetMayBeActive {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			if mode == "protected rollout timeout" && (!patchAttempted || !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("did not wait for protected rollout: %v", err)
			}
			if mode == "wait timeout" && patchAttempted {
				t.Fatal("enabled adoption before readiness")
			}
			var cod ocv1.ClusterObjectDeployment
			if err := m.Client.Get(t.Context(), client.ObjectKey{Name: "example"}, &cod); err != nil {
				t.Fatal(err)
			}
			if cod.Labels[controllerManagedByLabel] != "" {
				t.Fatal("failed handoff enabled adoption")
			}
			if mode == "patch response lost" && (cod.Spec.Template.Spec.CollisionProtection != ocv1.CollisionProtectionPrevent || cod.Labels[controllerManagedByLabel] != "") {
				t.Fatal("accepted patch did not enable protection while keeping adoption disabled")
			}
		})
	}
}

// TestProtectedCODRetriesStatusConflict permits status-only races but rejects a
// concurrent template change when re-reading the deployment for the next attempt.
func TestProtectedCODRetriesStatusConflict(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint("templateChanged=", changed), func(t *testing.T) {
			created := readyDeployment()
			created.Annotations = map[string]string{migrationInvocationAnnotation: "invocation"}
			created.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionNone
			m := migrationTestClient(t, created.DeepCopy())
			attempts := 0
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				attempts++
				if attempts == 1 {
					var current ocv1.ClusterObjectDeployment
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
						return err
					}
					if changed {
						current.Generation++
					} else {
						current.Annotations["status-writer"] = "updated"
					}
					if err := c.Update(ctx, &current); err != nil {
						return err
					}
					return apierrors.NewConflict(schema.GroupResource{Resource: "clusterobjectdeployments"}, obj.GetName(), errors.New("concurrent update"))
				}
				return c.Patch(ctx, obj, p, opts...)
			}})
			err := m.protectDeploymentForAdoption(t.Context(), created)
			if changed {
				if err == nil || attempts != 1 {
					t.Fatalf("changed template accepted: attempts=%d err=%v", attempts, err)
				}
			} else if err != nil || attempts != 2 || created.Labels[controllerManagedByLabel] != "" {
				t.Fatalf("status conflict not retried: attempts=%d err=%v", attempts, err)
			}
		})
	}
}

// TestEnableDeploymentAdoption requires the current protected rollout and
// refuses stale identities, permissive overrides, and failed optimistic patches.
func TestEnableDeploymentAdoption(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*ocv1.ClusterObjectDeployment)
		patchError error
	}{
		{name: "ready"},
		{name: "replacement", change: func(c *ocv1.ClusterObjectDeployment) { c.UID = "replacement" }},
		{name: "changed generation", change: func(c *ocv1.ClusterObjectDeployment) { c.Generation++ }},
		{name: "changed invocation", change: func(c *ocv1.ClusterObjectDeployment) { c.Annotations[migrationInvocationAnnotation] = "other" }},
		{name: "unprotected", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionNone
		}},
		{name: "phase override", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Spec.Template.Spec.Phases[0].CollisionProtection = ocv1.CollisionProtectionNone
		}},
		{name: "object override", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Spec.Template.Spec.Phases[0].Objects[0].CollisionProtection = ocv1.CollisionProtectionNone
		}},
		{name: "stale rollout", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[0].ObservedGeneration-- }},
		{name: "unavailable", change: func(c *ocv1.ClusterObjectDeployment) { c.Status.Conditions[1].Status = metav1.ConditionFalse }},
		{name: "already adoptable", change: func(c *ocv1.ClusterObjectDeployment) {
			c.Labels = map[string]string{controllerManagedByLabel: "operator-controller"}
		}},
		{name: "controlled", change: func(c *ocv1.ClusterObjectDeployment) {
			c.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(&ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "foreign", UID: "foreign"}}, ocv1.GroupVersion.WithKind(ocv1.ClusterExtensionKind))}
		}},
		{name: "patch rejected", patchError: errors.New("adoption patch rejected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := readyDeployment()
			created.Annotations = map[string]string{migrationInvocationAnnotation: "invocation"}
			created.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionPrevent
			created.Spec.Template.Spec.Phases = []ocv1.ClusterObjectSetPhase{{Name: "deploy", Objects: []ocv1.ClusterObjectSetObject{{}}}}
			current := created.DeepCopy()
			if tc.change != nil {
				tc.change(current)
			}
			m := migrationTestClient(t, current)
			patched := false
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patched = true
				data, err := patch.Data(obj)
				if err != nil || !strings.Contains(string(data), "resourceVersion") {
					t.Fatalf("adoption patch lacks optimistic locking: %s %v", data, err)
				}
				if tc.patchError != nil {
					return tc.patchError
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			err := m.enableDeploymentAdoption(t.Context(), created)
			if wantError := tc.change != nil || tc.patchError != nil; (err != nil) != wantError {
				t.Fatalf("error=%v wantError=%v", err, wantError)
			}
			if tc.change != nil && patched {
				t.Fatal("patched changed or unready COD")
			}
			if tc.patchError != nil && !errors.Is(err, tc.patchError) {
				t.Fatalf("lost patch error: %v", err)
			}
			if err == nil && (!patched || created.Labels[controllerManagedByLabel] != "operator-controller") {
				t.Fatal("adoption was not enabled")
			}
		})
	}
}

// TestDeploymentAdoptionRetry revalidates protection after status conflicts.
func TestDeploymentAdoptionRetry(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint("generationChanged=", changed), func(t *testing.T) {
			created := readyDeployment()
			created.Annotations = map[string]string{migrationInvocationAnnotation: "invocation"}
			created.Spec.Template.Spec.CollisionProtection = ocv1.CollisionProtectionPrevent
			m := migrationTestClient(t, created.DeepCopy())
			attempts := 0
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				attempts++
				if attempts == 1 {
					var current ocv1.ClusterObjectDeployment
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
						return err
					}
					if changed {
						current.Generation++
					} else {
						current.Annotations["status-writer"] = "updated"
					}
					if err := c.Update(ctx, &current); err != nil {
						return err
					}
					return apierrors.NewConflict(schema.GroupResource{Resource: "clusterobjectdeployments"}, current.Name, errors.New("concurrent update"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			err := m.enableDeploymentAdoption(t.Context(), created)
			if changed {
				if err == nil || attempts != 1 {
					t.Fatalf("changed generation accepted: attempts=%d err=%v", attempts, err)
				}
			} else if err != nil || attempts != 2 || created.Labels[controllerManagedByLabel] != "operator-controller" {
				t.Fatalf("status conflict not retried: attempts=%d err=%v", attempts, err)
			}
		})
	}
}

func TestFallbackDeploymentName(t *testing.T) {
	if got := fallbackDeploymentName("redis-operator"); got != "redis-operator" {
		t.Fatalf("valid name changed to %q", got)
	}
	if got := fallbackDeploymentName("3scale-community-operator"); got != "ext-3scale-community-operator" {
		t.Fatalf("3scale community name = %q", got)
	}
	if got := fallbackDeploymentName("3scale-operator"); got != "ext-3scale-operator" {
		t.Fatalf("3scale name = %q", got)
	}
	if !matchesSanitizedDeploymentName("3scale-operator", "ext-3scale-operator") {
		t.Fatal("base sanitized name not accepted")
	}
	if !matchesSanitizedDeploymentName("3scale-operator", "ext-3scale-operator-2") || !matchesSanitizedDeploymentName("3scale-operator", "ext-3scale-operator-50") {
		t.Fatal("collision suffix not accepted")
	}
	if matchesSanitizedDeploymentName("3scale-operator", "redis-operator") || matchesSanitizedDeploymentName("3scale-operator", "ext-3scale-operator-51") {
		t.Fatal("unrelated name accepted")
	}
}

func TestUniqueDeploymentNameSuggestsExplicitNameWhenExhausted(t *testing.T) {
	const base = "foo"
	occupied := map[string]deploymentOccupant{}
	for n := 1; n <= 50; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		occupied[fitDeploymentName(base, suffix)] = deploymentOccupant{}
	}
	_, err := uniqueDeploymentName(base, "ns/foo", occupied, nil)
	if err == nil || !strings.Contains(err.Error(), "--ce-name") {
		t.Fatalf("exhausted names error = %v, want it to mention --ce-name", err)
	}
}

func TestRevisionObjectNameDoesNotOwnTrimmedName(t *testing.T) {
	subRef := "ns/digit-operator"
	m := migrationTestClient(t, &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{
		Name:        "ext-digit-operator-1",
		Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
	}, Spec: ocv1.ClusterObjectSetSpec{Group: "other-group"}})
	index, err := m.deploymentNameIndex(context.Background(), subRef)
	if err != nil {
		t.Fatal(err)
	}
	if !index["other-group"].owned {
		t.Fatal("annotation on the real group was ignored")
	}
	trimmed, ok := index["ext-digit-operator"]
	if !ok || trimmed.owned {
		t.Fatalf("trimmed revision name = %#v, present=%v; it should be occupied and not owned", trimmed, ok)
	}
	_, err = m.ensureValidClusterExtensionName(context.Background(), Options{
		SubscriptionName: "digit-operator", SubscriptionNamespace: "ns",
	})
	if err == nil || !strings.Contains(err.Error(), "other-group") || strings.Contains(err.Error(), "ext-digit-operator") {
		t.Fatalf("owned names error = %v", err)
	}
}

func TestFiftyTwoCharacterBaseKeepsFiftyDistinctNames(t *testing.T) {
	const end = "-2"
	base := strings.Repeat("b", 52-len(end)) + end
	candidates := deploymentNameCandidates(base)
	if len(candidates) != 50 {
		t.Fatalf("candidates = %d, want 50", len(candidates))
	}
	seen := map[string]struct{}{}
	for _, name := range candidates {
		if _, ok := seen[name]; ok {
			t.Fatalf("duplicate candidate %s", name)
		}
		seen[name] = struct{}{}
	}
	if matchesSanitizedDeploymentName("3scale-operator", "ext-3scale-operator-51") {
		t.Fatal("short name accepted suffix -51")
	}
	occupied := map[string]deploymentOccupant{}
	for _, name := range candidates[:49] {
		occupied[name] = deploymentOccupant{}
	}
	got, err := uniqueDeploymentName(base, "ns/op", occupied, nil)
	if err != nil || got != candidates[49] {
		t.Fatalf("last distinct name = %q, err = %v, want %q", got, err, candidates[49])
	}
}

func TestEnsureValidClusterExtensionName(t *testing.T) {
	subRef := "openshift-operators/3scale-community-operator"
	ownedOpts := Options{SubscriptionName: "3scale-community-operator", SubscriptionNamespace: "openshift-operators"}
	ctx := context.Background()

	t.Run("legal name", func(t *testing.T) {
		m := migrationTestClient(t)
		got, err := m.ensureValidClusterExtensionName(ctx, Options{SubscriptionName: "redis-operator"})
		if err != nil || got.ClusterExtensionName != "redis-operator" {
			t.Fatalf("valid name = %q, err = %v", got.ClusterExtensionName, err)
		}
		if m.ResolvedClusterExtensionName != "redis-operator" {
			t.Fatalf("resolved name = %q, want redis-operator", m.ResolvedClusterExtensionName)
		}
	})

	t.Run("illegal name", func(t *testing.T) {
		m := migrationTestClient(t)
		var note string
		m.Progress = func(event ProgressEvent) {
			if event.Status == ProgressNote {
				note = event.Message
			}
		}
		got, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName:     "3scale-community-operator",
			ClusterExtensionName: "3scale-community-operator",
		})
		if err != nil || got.ClusterExtensionName != "ext-3scale-community-operator" || got.SubscriptionName != "3scale-community-operator" {
			t.Fatalf("renamed target = %#v, err = %v", got, err)
		}
		if !strings.Contains(note, `Using "ext-3scale-community-operator"`) {
			t.Fatalf("message = %q", note)
		}
		if m.ResolvedClusterExtensionName != "ext-3scale-community-operator" {
			t.Fatalf("resolved name = %q, want ext-3scale-community-operator", m.ResolvedClusterExtensionName)
		}
	})

	t.Run("unrelated collision", func(t *testing.T) {
		taken := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator"}})
		got, err := taken.ensureValidClusterExtensionName(ctx, Options{SubscriptionName: "3scale-community-operator"})
		if err != nil || got.ClusterExtensionName != "ext-3scale-community-operator-2" {
			t.Fatalf("collision name = %q, err = %v", got.ClusterExtensionName, err)
		}
	})

	for _, occupant := range []client.Object{
		&ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef}}},
		&ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef}}},
		&ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator-1", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef}}, Spec: ocv1.ClusterObjectSetSpec{Group: "ext-3scale-community-operator"}},
	} {
		t.Run(fmt.Sprintf("owned %T", occupant), func(t *testing.T) {
			owned := migrationTestClient(t, occupant)
			if _, err := owned.ensureValidClusterExtensionName(ctx, ownedOpts); err == nil || !strings.Contains(err.Error(), "migration target ext-3scale-community-operator already exists for Subscription "+subRef) {
				t.Fatalf("owned %T error = %v", occupant, err)
			}
		})
	}

	t.Run("other subscription", func(t *testing.T) {
		other := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
			Name:        "ext-3scale-community-operator",
			Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "other-ns/3scale-community-operator"},
		}})
		got, err := other.ensureValidClusterExtensionName(ctx, ownedOpts)
		if err != nil || got.ClusterExtensionName != "ext-3scale-community-operator-2" {
			t.Fatalf("other subscription collision name = %q, err = %v", got.ClusterExtensionName, err)
		}
	})

	t.Run("owned suffix", func(t *testing.T) {
		suffixOwned := migrationTestClient(t,
			&ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator"}},
			&ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
				Name:        "ext-3scale-community-operator-2",
				Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
			}},
		)
		if _, err := suffixOwned.ensureValidClusterExtensionName(ctx, ownedOpts); err == nil || !strings.Contains(err.Error(), "migration target ext-3scale-community-operator-2 already exists") {
			t.Fatalf("owned suffix error = %v", err)
		}
	})

	t.Run("free base with owned suffix", func(t *testing.T) {
		freeBaseOwnedSuffix := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
			Name:        "ext-3scale-community-operator-2",
			Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
		}})
		if _, err := freeBaseOwnedSuffix.ensureValidClusterExtensionName(ctx, ownedOpts); err == nil || !strings.Contains(err.Error(), "migration target ext-3scale-community-operator-2 already exists for Subscription "+subRef) {
			t.Fatalf("free base with owned suffix error = %v", err)
		}
	})

	t.Run("free base with unrelated suffix", func(t *testing.T) {
		laterUnrelated := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator-2"}})
		got, err := laterUnrelated.ensureValidClusterExtensionName(ctx, ownedOpts)
		if err != nil || got.ClusterExtensionName != "ext-3scale-community-operator" {
			t.Fatalf("free base with unrelated suffix = %q, err = %v", got.ClusterExtensionName, err)
		}
	})

	t.Run("custom name", func(t *testing.T) {
		customName := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
			Name:        "three-scale",
			Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
		}})
		if _, err := customName.ensureValidClusterExtensionName(ctx, ownedOpts); err == nil || !strings.Contains(err.Error(), "migration target three-scale already exists for Subscription "+subRef) {
			t.Fatalf("custom target error = %v", err)
		}
		legalRetry := ownedOpts
		legalRetry.ClusterExtensionName = "another-operator"
		if _, err := customName.ensureValidClusterExtensionName(ctx, legalRetry); err == nil || !strings.Contains(err.Error(), "migration target three-scale already exists for Subscription "+subRef) {
			t.Fatalf("legal custom target error = %v", err)
		}
	})

	t.Run("reserved batch names", func(t *testing.T) {
		m := migrationTestClient(t)
		first, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "foo.bar", SubscriptionNamespace: "ns-a",
		})
		if err != nil || first.ClusterExtensionName != "foobar" {
			t.Fatalf("first normalized name = %q, err = %v", first.ClusterExtensionName, err)
		}
		second, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "fo.obar", SubscriptionNamespace: "ns-b",
			ReservedTargetNames: []string{first.ClusterExtensionName},
		})
		if err != nil || second.ClusterExtensionName != "foobar-2" {
			t.Fatalf("reserved batch name = %q, err = %v", second.ClusterExtensionName, err)
		}
		if _, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "foobar", SubscriptionNamespace: "ns-c",
			ReservedTargetNames: []string{first.ClusterExtensionName},
		}); err == nil || err.Error() != "ClusterExtension foobar is already planned by an earlier operator in this dry-run" {
			t.Fatalf("reserved legal name error = %v", err)
		}
		kept, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "redis-operator", SubscriptionNamespace: "ns-d",
			ReservedTargetNames: []string{first.ClusterExtensionName},
		})
		if err != nil || kept.ClusterExtensionName != "redis-operator" {
			t.Fatalf("unreserved legal name = %q, err = %v", kept.ClusterExtensionName, err)
		}
	})
}

func TestMigrationReusesNameInventory(t *testing.T) {
	ctx := context.Background()
	countLists := func(m *Migrator) (*int, *int, *int) {
		var ce, cod, cos int
		m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				switch list.(type) {
				case *ocv1.ClusterExtensionList:
					ce++
				case *ocv1.ClusterObjectDeploymentList:
					cod++
				case *ocv1.ClusterObjectSetList:
					cos++
				}
				return c.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				switch resource := obj.(type) {
				case *ocv1.ClusterObjectDeployment:
					ready := readyDeployment()
					resource.UID, resource.Generation, resource.Status = ready.UID, ready.Generation, ready.Status
				case *ocv1.ClusterExtension:
					resource.UID = "extension"
					resource.Status.Conditions = []metav1.Condition{{Type: ocv1.ClusterExtensionTypeInstalled, Status: metav1.ConditionTrue}}
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		return &ce, &cod, &cos
	}

	t.Run("occupied group", func(t *testing.T) {
		m := migrationTestClient(t, establishedClusterObjectDeploymentCRD(), &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "example-1"}})
		extensions, deployments, revisions := countLists(m)
		opts, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "example", SubscriptionNamespace: "ns", SystemNamespace: "controller",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.PrepareClusterObjectSet(ctx, opts); err == nil || !strings.Contains(err.Error(), "example-1") {
			t.Fatalf("PrepareClusterObjectSet() error = %v, want the occupied revision", err)
		}
		if *extensions != 1 || *deployments != 1 || *revisions != 1 {
			t.Fatalf("occupied group lists = extensions %d, deployments %d, revisions %d, want 1 each", *extensions, *deployments, *revisions)
		}
	})

	t.Run("create", func(t *testing.T) {
		m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
		extensions, deployments, revisions := countLists(m)
		opts, err := m.ensureValidClusterExtensionName(ctx, Options{
			SubscriptionName: "redis-operator", SubscriptionNamespace: "ns", SystemNamespace: "controller",
		})
		if err != nil {
			t.Fatal(err)
		}
		opts, err = m.PrepareClusterObjectSet(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.CreateMigrationResources(ctx, opts, &MigrationInfo{PackageName: "package", Channel: "stable"}, &Backup{}); err != nil {
			t.Fatal(err)
		}
		if *extensions != 1 || *deployments != 1 || *revisions != 4 {
			t.Fatalf("create lists = extensions %d, deployments %d, revisions %d, want one name inventory, preparation rechecks, and one staging recheck", *extensions, *deployments, *revisions)
		}
	})

	t.Run("full Migrate", func(t *testing.T) {
		// Migrate() must resolve the name before PrepareForMigration deletes the
		// Subscription. This subtest verifies the full call reads the inventory once
		// even when Migrate itself fails early due to an owned prior target.
		subRef := "ns/example"
		annotated := map[string]string{MigratedFromSubscriptionAnnotation: subRef}
		ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "example", Annotations: annotated}}
		m := migrationTestClient(t, establishedClusterObjectDeploymentCRD(), ce)
		extensions, deployments, revisions := countLists(m)
		_ = m.Migrate(ctx, Options{SubscriptionName: "example", SubscriptionNamespace: "ns"})
		if *extensions != 1 || *deployments != 1 || *revisions != 1 {
			t.Fatalf("Migrate lists = extensions %d, deployments %d, revisions %d, want 1 each", *extensions, *deployments, *revisions)
		}
	})
}

func TestPrepareRechecksRevisionGroupAfterInventory(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
	opts, err := m.ensureValidClusterExtensionName(ctx, Options{
		SubscriptionName: "redis-operator", SubscriptionNamespace: "ns", SystemNamespace: "controller",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Client.Create(ctx, &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "redis-operator-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PrepareClusterObjectSet(ctx, opts); err == nil || !strings.Contains(err.Error(), "redis-operator-1") {
		t.Fatalf("PrepareClusterObjectSet() error = %v, want the revision that appeared after name selection", err)
	}
}

func TestLongSubscriptionNameFitsDeploymentLimit(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t)
	long := strings.Repeat("a", 53)
	got, err := m.ensureValidClusterExtensionName(ctx, Options{SubscriptionName: long, SubscriptionNamespace: "ns"})
	if err != nil {
		t.Fatal(err)
	}
	if got.SubscriptionName != long || !deploymentNameValid(got.ClusterExtensionName) || len(got.ClusterExtensionName) != 52 {
		t.Fatalf("long name %q became %q", long, got.ClusterExtensionName)
	}

	digit := "3" + strings.Repeat("a", 60)
	got, err = m.ensureValidClusterExtensionName(ctx, Options{SubscriptionName: digit, SubscriptionNamespace: "ns"})
	if err != nil {
		t.Fatal(err)
	}
	if got.SubscriptionName != digit || !deploymentNameValid(got.ClusterExtensionName) || len(got.ClusterExtensionName) != 52 || !strings.HasPrefix(got.ClusterExtensionName, "ext-") {
		t.Fatalf("digit-leading long name %q became %q", digit, got.ClusterExtensionName)
	}
}

func TestOwnedDeploymentWithoutExtensionNamesRecovery(t *testing.T) {
	ctx := context.Background()
	subRef := "ns/sub"
	annotated := map[string]string{MigratedFromSubscriptionAnnotation: subRef}
	opts := Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "other"}

	cod := &ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{Name: "sub", Annotations: annotated}}
	_, err := migrationTestClient(t, cod).ensureValidClusterExtensionName(ctx, opts)
	want := "migration target sub already exists for Subscription ns/sub; no ClusterExtension exists. Preserve the backup and managed resources in ClusterObjectDeployment sub before releasing it, then retry"
	if err == nil || err.Error() != want {
		t.Fatalf("orphan deployment error = %v", err)
	}

	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub", Annotations: annotated}}
	_, err = migrationTestClient(t, ce, cod).ensureValidClusterExtensionName(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "rollback or cleanup ClusterExtension sub") || strings.Contains(err.Error(), "Preserve the backup") {
		t.Fatalf("extension recovery error = %v", err)
	}
}

func TestOwnedTargetAdviceStaysWithTheOwningObject(t *testing.T) {
	ctx := context.Background()
	shared := "shared"
	cod := &ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{
		Name:        shared,
		Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns-a/my-operator"},
	}}
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name:        shared,
		Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns-b/other"},
	}}
	_, err := migrationTestClient(t, cod, ce).ensureValidClusterExtensionName(ctx, Options{
		SubscriptionName: "my-operator", SubscriptionNamespace: "ns-a",
	})
	if err == nil || strings.Contains(err.Error(), "rollback or cleanup ClusterExtension") || !strings.Contains(err.Error(), "ClusterObjectDeployment shared") {
		t.Fatalf("mixed ownership error = %v", err)
	}
}

func TestDeploymentNameInventoryIsReadOnce(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"redis-operator", "3scale-community-operator"} {
		t.Run(name, func(t *testing.T) {
			m := migrationTestClient(t)
			var extensions, deployments, revisions int
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *ocv1.ClusterExtensionList:
						extensions++
					case *ocv1.ClusterObjectDeploymentList:
						deployments++
					case *ocv1.ClusterObjectSetList:
						revisions++
					}
					return c.List(ctx, list, opts...)
				},
			})
			if _, err := m.ensureValidClusterExtensionName(ctx, Options{
				SubscriptionName: name, SubscriptionNamespace: "ns",
			}); err != nil {
				t.Fatal(err)
			}
			if extensions != 1 || deployments != 1 || revisions != 1 {
				t.Fatalf("list calls for %s = extensions %d, deployments %d, revisions %d, want 1 each", name, extensions, deployments, revisions)
			}
		})
	}

	m := migrationTestClient(t)
	m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*ocv1.ClusterObjectDeploymentList); ok {
				return apierrors.NewForbidden(schema.GroupResource{Group: "olm.operatorframework.io", Resource: "clusterobjectdeployments"}, "", errors.New("list denied"))
			}
			return c.List(ctx, list, opts...)
		},
	})
	_, err := m.ensureValidClusterExtensionName(ctx, Options{SubscriptionName: "redis-operator", SubscriptionNamespace: "ns"})
	if err == nil || !strings.Contains(err.Error(), "check ClusterObjectDeployment names") {
		t.Fatalf("valid name with deployment list denied = %v", err)
	}
}

func TestMigrateRejectsOwnedSanitizedTarget(t *testing.T) {
	ctx := context.Background()
	subRef := "openshift-operators/3scale-community-operator"
	sub, csv := healthySubscriptionFixtures()
	sub.Name = "3scale-community-operator"
	sub.Namespace = "openshift-operators"
	csv.Namespace = sub.Namespace
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name:        "ext-3scale-community-operator",
		Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
	}}
	m := migrationTestClient(t, sub, csv, ce)
	err := m.Migrate(ctx, Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace})
	if err == nil || !strings.Contains(err.Error(), "migration target ext-3scale-community-operator already exists for Subscription "+subRef) {
		t.Fatalf("Migrate() error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "ext-3scale-community-operator-2"}, &ocv1.ClusterExtension{}); !apierrors.IsNotFound(err) {
		t.Fatalf("retry ClusterExtension lookup error = %v, want not found", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("rejected retry changed Subscription: %v", err)
	}
}
