package migration

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
)

// TestCreateMigrationResourcesUsesPreparedNameAfterOLMv0Removal proves a name
// chosen before Subscription deletion is not looked up again. A failed lookup
// at that point used to return without restoring the Subscription.
func TestCreateMigrationResourcesUsesPreparedNameAfterOLMv0Removal(t *testing.T) {
	ctx := context.Background()
	sub, _ := healthySubscriptionFixtures()
	m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
	m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*ocv1.ClusterObjectDeploymentList); ok {
				return apierrors.NewServiceUnavailable("apiserver is overloaded")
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
	_, err := m.CreateMigrationResources(ctx, Options{
		SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace,
		ClusterExtensionName: "example", SystemNamespace: "controller",
	}, &MigrationInfo{PackageName: "package", Channel: "stable"}, &Backup{Subscription: sub})
	if err != nil {
		t.Fatalf("CreateMigrationResources() error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "example"}, &ocv1.ClusterObjectDeployment{}); err != nil {
		t.Fatalf("prepared ClusterExtension name was not created: %v", err)
	}
}

// TestMigrationCreateRejectionRecovery distinguishes definitive create rejection from ambiguous outcomes before restoring OLMv0.
func TestMigrationCreateRejectionRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		ambiguous bool
	}{
		{name: "forbidden", err: apierrors.NewForbidden(schema.GroupResource{Group: ocv1.GroupVersion.Group, Resource: "revisions"}, "example", errors.New("create denied"))},
		{name: "invalid", err: apierrors.NewInvalid(schema.GroupKind{Group: ocv1.GroupVersion.Group, Kind: ocv1.ClusterObjectDeploymentKind}, "example", nil)},
		{name: "bad request", err: apierrors.NewBadRequest("rejected")},
		{name: "unauthorized", err: apierrors.NewUnauthorized("rejected")},
		{name: "timeout", err: apierrors.NewTimeoutError("unknown result", 1), ambiguous: true},
		{name: "transport failure", err: errors.New("connection reset"), ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
			attempted := false
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					switch obj.(type) {
					case *ocv1.ClusterObjectDeployment:
						attempted = true
						return tc.err
					default:
						return c.Create(ctx, obj, opts...)
					}
				},
			})
			m.Client = reconcilingSubscriptionClient{Client: m.Client}
			sub, _ := healthySubscriptionFixtures()
			result, err := m.CreateMigrationResources(ctx, Options{ClusterExtensionName: "example", SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace}, &MigrationInfo{}, &Backup{Subscription: sub})
			if !attempted || !errors.Is(err, tc.err) {
				t.Fatalf("expected create rejection %v, got %v (attempted: %v)", tc.err, err, attempted)
			}
			if result.TargetMayBeActive != tc.ambiguous {
				t.Fatalf("TargetMayBeActive = %v, want %v", result.TargetMayBeActive, tc.ambiguous)
			}
			var restored operatorsv1alpha1.Subscription
			getErr := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &restored)
			if tc.ambiguous {
				if !apierrors.IsNotFound(getErr) {
					t.Fatalf("ambiguous create restored OLMv0: %v", getErr)
				}
			} else if getErr != nil || restored.Status.State != operatorsv1alpha1.SubscriptionStateAtLatest {
				t.Fatalf("definitive rejection did not restore OLMv0: %v, state %s", getErr, restored.Status.State)
			}
		})
	}
}
