package migration

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	ocv1ac "github.com/operator-framework/operator-controller/applyconfigurations/api/v1"
)

type failingMigrationClient struct {
	client.Client
	failCODCreate     bool
	unknownCODCreate  bool
	failCECreate      bool
	failCEAfterCreate bool
	invalidCOD        bool
	succeedCOD        bool
}

// canceledScaleClient cancels the caller's context while failing one scale-down
// update. It verifies partial scale recovery uses an independent context.
type canceledScaleClient struct {
	client.Client
	cancel context.CancelFunc
}

func (c canceledScaleClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if deployment, ok := obj.(*appsv1.Deployment); ok && deployment.Name == "second" && deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0 {
		c.cancel()
		return errors.New("simulated scale failure")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Client.Update(ctx, obj, opts...)
}

// Create injects configured creation failures for migration recovery tests.
func (c failingMigrationClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.failCODCreate {
		if _, ok := obj.(*ocv1.ClusterObjectDeployment); ok {
			return apierrors.NewAlreadyExists(ocv1.GroupVersion.WithResource("clusterobjectdeployments").GroupResource(), obj.GetName())
		}
	}
	if c.unknownCODCreate {
		if _, ok := obj.(*ocv1.ClusterObjectDeployment); ok {
			return errors.New("simulated ClusterObjectDeployment create transport failure")
		}
	}
	if c.failCECreate {
		if _, ok := obj.(*ocv1.ClusterExtension); ok {
			return apierrors.NewAlreadyExists(ocv1.GroupVersion.WithResource("clusterextensions").GroupResource(), obj.GetName())
		}
	}
	if c.failCEAfterCreate {
		if _, ok := obj.(*ocv1.ClusterExtension); ok {
			if err := c.Client.Create(ctx, obj, opts...); err != nil {
				return err
			}
			return errors.New("simulated ClusterExtension create transport failure")
		}
	}
	if c.succeedCOD {
		if cos, ok := obj.(*ocv1.ClusterObjectDeployment); ok {
			cos.Status.Conditions = []metav1.Condition{
				{Type: ocv1.ClusterObjectDeploymentTypeProgressing, Status: metav1.ConditionFalse, Reason: ocv1.ClusterObjectDeploymentReasonNewClusterObjectSetProgressed},
				{Type: ocv1.ClusterObjectDeploymentTypeAvailable, Status: metav1.ConditionTrue},
			}
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

// Get injects configured read failures for migration recovery tests.
func (c failingMigrationClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.invalidCOD {
		if cos, ok := obj.(*ocv1.ClusterObjectDeployment); ok {
			if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			cos.Status.Conditions = []metav1.Condition{{Type: ocv1.ClusterObjectDeploymentTypeProgressing, Status: metav1.ConditionFalse, Reason: ocv1.ClusterObjectDeploymentReasonInvalidSpecification}}
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func migrationTestClient(t *testing.T, objects ...runtime.Object) *Migrator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := operatorsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := operatorsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := ocv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return NewMigrator(fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build(), nil)
}

func healthySubscriptionFixtures() (*operatorsv1alpha1.Subscription, *operatorsv1alpha1.ClusterServiceVersion) {
	sub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "sub", Namespace: "ns"}, Spec: &operatorsv1alpha1.SubscriptionSpec{Package: "widgets"}, Status: operatorsv1alpha1.SubscriptionStatus{InstalledCSV: "widgets.v1", State: operatorsv1alpha1.SubscriptionStateAtLatest}}
	csv := &operatorsv1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.v1", Namespace: "ns"},
		Spec: operatorsv1alpha1.ClusterServiceVersionSpec{
			InstallModes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeAllNamespaces, Supported: true}},
		},
		Status: operatorsv1alpha1.ClusterServiceVersionStatus{Phase: operatorsv1alpha1.CSVPhaseSucceeded, Reason: operatorsv1alpha1.CSVReasonInstallSuccessful},
	}
	return sub, csv
}

// establishedClusterObjectSetCRD returns an established COS API for fake-client lifecycle tests.
func establishedClusterObjectSetCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: clusterObjectSetCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}},
	}
}

func establishedClusterExtensionCRD(namespaceRequired bool) *apiextensionsv1.CustomResourceDefinition {
	spec := apiextensionsv1.JSONSchemaProps{Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"namespace": {Type: "string"},
	}}
	if namespaceRequired {
		spec.Required = []string{"namespace"}
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: clusterExtensionCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
			Name:    "v1",
			Served:  true,
			Storage: true,
			Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": spec},
			}},
		}}},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}},
	}
}

// TestCheckReadiness covers controller and revision-API readiness prerequisites.
func TestCheckReadiness(t *testing.T) {
	sub, csv := healthySubscriptionFixtures()
	m := migrationTestClient(t, sub, csv, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	report, err := m.CheckReadiness(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err != nil || !report.Passed() {
		t.Fatalf("healthy report=%#v err=%v", report, err)
	}

	busySub, busyCSV := healthySubscriptionFixtures()
	busySub.Status.State = operatorsv1alpha1.SubscriptionStateUpgradeAvailable
	busyCSV.Status.Phase = operatorsv1alpha1.CSVPhaseFailed
	m = migrationTestClient(t, busySub, busyCSV, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	report, err = m.CheckReadiness(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err != nil || report.Passed() || len(report.FailedChecks()) != 2 {
		t.Fatalf("unacknowledged report=%#v err=%v", report, err)
	}
	report, err = m.CheckReadiness(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", AcknowledgeNotSteadyState: true})
	if err != nil || !report.Passed() {
		t.Fatalf("acknowledged report=%#v err=%v", report, err)
	}

	depSub, depCSV := healthySubscriptionFixtures()
	depSub.Annotations = map[string]string{"olm.generated-by": "parent"}
	m = migrationTestClient(t, depSub, depCSV, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD(), &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other"}, Spec: &operatorsv1alpha1.SubscriptionSpec{Package: "widgets"}})
	report, err = m.CheckReadiness(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err != nil || report.Passed() || len(report.FailedChecks()) != 2 {
		t.Fatalf("dependency/duplicate report=%#v err=%v", report, err)
	}
}

func TestCheckReadinessRequiresClusterObjectSetCRD(t *testing.T) {
	sub, csv := healthySubscriptionFixtures()
	m := migrationTestClient(t, sub, csv)
	report, err := m.CheckReadiness(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err != nil {
		t.Fatalf("CheckReadiness() error = %v", err)
	}
	for _, check := range report.Checks {
		if check.Name == "ClusterObjectSet API" {
			if check.Passed || !strings.Contains(check.Message, clusterObjectSetCRDName) {
				t.Fatalf("ClusterObjectSet API check = %#v, want failed missing-CRD check", check)
			}
			return
		}
	}
	t.Fatal("CheckReadiness() did not report the ClusterObjectSet API check")
}

func TestCompatibilityOperatorGroupAndConditionOverrides(t *testing.T) {
	og := &operatorsv1.OperatorGroup{ObjectMeta: metav1.ObjectMeta{Name: "og", Namespace: "ns"}, Spec: operatorsv1.OperatorGroupSpec{TargetNamespaces: []string{"target"}, ServiceAccountName: "restricted"}}
	csv := &operatorsv1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.v1", Namespace: "ns"},
		Spec: operatorsv1alpha1.ClusterServiceVersionSpec{
			InstallModes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeAllNamespaces, Supported: true}},
		},
	}
	oc := &operatorsv1.OperatorCondition{ObjectMeta: metav1.ObjectMeta{Name: "widgets.v1", Namespace: "ns"}, Status: operatorsv1.OperatorConditionStatus{Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}}}
	m := migrationTestClient(t, og, oc)
	report, err := m.CheckCompatibility(context.Background(), Options{SubscriptionNamespace: "ns"}, csv, "")
	if err != nil || report.Passed() || len(report.FailedChecks()) != 3 {
		t.Fatalf("unacknowledged=%#v err=%v", report, err)
	}
	report, err = m.CheckCompatibility(context.Background(), Options{SubscriptionNamespace: "ns", AcknowledgeWatchScopeChange: true, AcknowledgeScopedServiceAccount: true, AcknowledgeOperatorCondition: true}, csv, "")
	if err != nil || !report.Passed() {
		t.Fatalf("acknowledged=%#v err=%v", report, err)
	}
}

func TestCompatibilityRequiresAllNamespacesInstallMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		modes []operatorsv1alpha1.InstallMode
		want  bool
	}{
		{name: "supported", modes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeOwnNamespace, Supported: true}, {Type: operatorsv1alpha1.InstallModeTypeAllNamespaces, Supported: true}}, want: true},
		{name: "explicitly unsupported", modes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeAllNamespaces, Supported: false}}},
		{name: "own namespace only", modes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeOwnNamespace, Supported: true}}},
		{name: "single namespace only", modes: []operatorsv1alpha1.InstallMode{{Type: operatorsv1alpha1.InstallModeTypeSingleNamespace, Supported: true}}},
		{name: "missing declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			og := &operatorsv1.OperatorGroup{ObjectMeta: metav1.ObjectMeta{Name: "og", Namespace: "ns"}, Spec: operatorsv1.OperatorGroupSpec{TargetNamespaces: []string{"ns"}}}
			csv := &operatorsv1alpha1.ClusterServiceVersion{ObjectMeta: metav1.ObjectMeta{Name: "widgets.v1", Namespace: "ns"}, Spec: operatorsv1alpha1.ClusterServiceVersionSpec{InstallModes: tc.modes}}
			m := migrationTestClient(t, og)
			report, err := m.CheckCompatibility(t.Context(), Options{SubscriptionNamespace: "ns", AcknowledgeWatchScopeChange: true}, csv, "")
			if err != nil {
				t.Fatal(err)
			}
			if report.Passed() != tc.want {
				t.Fatalf("CheckCompatibility() passed = %t, want %t: %+v", report.Passed(), tc.want, report.Checks)
			}
			for _, check := range report.Checks {
				if check.Name == "AllNamespaces install mode supported" {
					if check.Passed != tc.want {
						t.Fatalf("install mode check = %+v, want passed %t", check, tc.want)
					}
					return
				}
			}
			t.Fatal("missing AllNamespaces install mode check")
		})
	}
}

func TestCatalogParsingAndVersion(t *testing.T) {
	body := strings.NewReader(`
{"schema":"olm.package","name":"widgets","defaultChannel":"stable"}
{"schema":"olm.bundle","package":"widgets","properties":[{"type":"olm.package","value":{"packageName":"widgets","version":"1.2.3"}}]}
{"schema":"olm.channel","package":"widgets","name":"stable"}
not-json
`)
	info, err := parseCatalogResponse(body, "widgets", "1.2.3", "stable")
	if err != nil || !info.Found || !info.VersionFound || !info.ChannelFound || info.DefaultChannel != "stable" {
		t.Fatalf("unexpected catalog info %#v, err=%v", info, err)
	}
	if got := extractBundleVersion(json.RawMessage(`[{"type":"olm.package","value":{"version":"2.0.0"}}]`)); got != "2.0.0" {
		t.Fatalf("version = %q", got)
	}
	csv := &operatorsv1alpha1.ClusterServiceVersion{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"operatorframework.io/properties": `[{"type":"olm.package","value":{"version":"3.1.4"}}]`}}}
	if got := parseCSVVersion(csv); got != "3.1.4" {
		t.Fatalf("CSV version = %q", got)
	}
}

func TestCatalogdTLSConfigUsesServingCertificateWithoutAPIServerTransportSettings(t *testing.T) {
	ca := []byte("catalogd-ca")
	config := &rest.Config{
		TLSClientConfig: rest.TLSClientConfig{CAData: []byte("api-server-ca"), Insecure: true},
		Proxy: func(*http.Request) (*url.URL, error) {
			return &url.URL{Scheme: "https", Host: "proxy.example"}, nil
		},
	}
	clientset := k8sfake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "catalogd", Namespace: "catalogd-ns"},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name:         "catalogserver-certs",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "catalogserver-cert"}},
		}}},
	}, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "catalogserver-cert", Namespace: "catalogd-ns"},
		Data:       map[string][]byte{"ca.crt": ca},
	})

	got, err := catalogdTLSConfig(context.Background(), clientset, config, "catalogd-ns", "catalogd")
	if err != nil {
		t.Fatalf("catalogdTLSConfig() error = %v", err)
	}
	if got == config || got.Insecure || got.Proxy != nil || got.CAFile != "" || !bytes.Equal(got.CAData, ca) {
		t.Fatalf("catalog transport config = %#v, want copied config with catalog CA, TLS verification, and no proxy", got)
	}
}

func TestCatalogdServiceLocation(t *testing.T) {
	catalog := &ocv1.ClusterCatalog{ObjectMeta: metav1.ObjectMeta{Name: "catalog"}}
	catalog.Status.URLs = &ocv1.ClusterCatalogURLs{Base: "https://catalogd-service.openshift-catalogd.svc/catalogs/catalog"}
	namespace, serverName, err := catalogdServiceLocation(catalog)
	if err != nil {
		t.Fatalf("catalogdServiceLocation() error = %v", err)
	}
	if namespace != "openshift-catalogd" || serverName != "catalogd-service.openshift-catalogd.svc" {
		t.Fatalf("catalogdServiceLocation() = %q, %q, want openshift-catalogd and service DNS name", namespace, serverName)
	}

	catalog.Status.URLs.Base = "https://catalog.example.test/catalogs/catalog"
	if _, _, err := catalogdServiceLocation(catalog); err == nil {
		t.Fatal("catalogdServiceLocation() accepted a non-service hostname")
	}
}

func TestCompatibilityPureChecks(t *testing.T) {
	for _, properties := range []string{
		`[{"type":"olm.package.required","value":{"packageName":"dep"}}]`,
		`{"properties":[{"type":"olm.gvk.required","value":{"group":"x"}}]}`,
		`not json`,
	} {
		if got := checkNoDependencies(properties); len(got) == 0 || got[0].Passed {
			t.Fatalf("dependencies %q unexpectedly passed: %#v", properties, got)
		}
	}
	if got := checkNoDependencies(`[{"type":"olm.package","value":{}}]`); !got[0].Passed {
		t.Fatalf("non-dependency failed: %#v", got)
	}
	csv := &operatorsv1alpha1.ClusterServiceVersion{}
	if !checkNoAPIServices(csv).Passed {
		t.Fatal("empty APIService definitions failed")
	}
	csv.Spec.APIServiceDefinitions.Owned = []operatorsv1alpha1.APIServiceDescription{{Name: "v1.widgets"}}
	if checkNoAPIServices(csv).Passed {
		t.Fatal("owned APIService passed")
	}
	csv.Spec.InstallStrategy.StrategySpec = operatorsv1alpha1.StrategyDetailsDeployment{ClusterPermissions: []operatorsv1alpha1.StrategyDeploymentPermissions{{Rules: []rbacv1.PolicyRule{{APIGroups: []string{"operators.coreos.com"}, Resources: []string{"subscriptions"}}}}}}
	if checkOLMv0APIAccess(Options{}, csv).Passed {
		t.Fatal("OLMv0-only RBAC passed")
	}
	if !checkOLMv0APIAccess(Options{AcknowledgeOLMv0APIAccess: true}, csv).Passed {
		t.Fatal("acknowledged RBAC failed")
	}
	csv.Spec.InstallStrategy.StrategySpec.ClusterPermissions[0].Rules = append(csv.Spec.InstallStrategy.StrategySpec.ClusterPermissions[0].Rules, rbacv1.PolicyRule{APIGroups: []string{"olm.operatorframework.io"}})
	if !checkOLMv0APIAccess(Options{}, csv).Passed {
		t.Fatal("dual RBAC failed")
	}
}

// TestPhaseSortAndResourceKeys checks deterministic resource ordering and identity keys.
func TestPhaseSortAndResourceKeys(t *testing.T) {
	object := func(group, kind, namespace, name string) ocv1ac.ClusterObjectSetObjectApplyConfiguration {
		u := unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: "v1", Kind: kind})
		u.SetNamespace(namespace)
		u.SetName(name)
		return *ocv1ac.ClusterObjectSetObject().WithType(ocv1.ObjectTypeInlineManifest).WithInlineManifest(u)
	}
	phases := PhaseSort([]ocv1ac.ClusterObjectSetObjectApplyConfiguration{object("apps", "Deployment", "z", "b"), object("", "Secret", "z", "a"), object("apiextensions.k8s.io", "CustomResourceDefinition", "", "widgets.example.io"), object("apps", "Deployment", "a", "a")})
	if len(phases) != 3 || *phases[0].Name != string(PhaseConfiguration) || *phases[1].Name != string(PhaseCRDs) || *phases[2].Name != string(PhaseDeploy) {
		t.Fatalf("unexpected phases %#v", phases)
	}
	if *phases[2].CollisionProtection != ocv1.CollisionProtectionNone || phases[2].Objects[0].InlineManifest.GetNamespace() != "a" {
		t.Fatalf("deployment phase not sorted with migration collision protection: %#v", phases[2])
	}
	a := unstructured.Unstructured{}
	a.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	a.SetNamespace("ns")
	a.SetName("x")
	b := a.DeepCopy()
	b.SetAPIVersion("core/v1")
	if resourceKey(a) != resourceKey(*b) {
		t.Fatal("resource key should ignore API version")
	}
}

// TestSecretPacker verifies packed manifests can be recovered through their generated Secret references.
func TestSecretPacker(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "one"}, "data": map[string]interface{}{"x": "y"}}}
	phases := []*ocv1ac.ClusterObjectSetPhaseApplyConfiguration{ocv1ac.ClusterObjectSetPhase().WithObjects(ocv1ac.ClusterObjectSetObject().WithType(ocv1.ObjectTypeInlineManifest).WithInlineManifest(obj), ocv1ac.ClusterObjectSetObject().WithType(ocv1.ObjectTypeInlineManifest).WithInlineManifest(obj))}
	result, err := (&secretPacker{RevisionName: "rev", OwnerName: "ce", SystemNamespace: "system"}).pack(phases)
	if err != nil || len(result.Secrets) != 1 || len(result.Secrets[0].Data) != 1 || len(result.Refs) != 2 {
		t.Fatalf("pack result=%#v err=%v", result, err)
	}
	if result.Secrets[0].Type != corev1.SecretType(SecretTypeObjectData) || result.Secrets[0].Immutable == nil || !*result.Secrets[0].Immutable {
		t.Fatal("secret is not immutable object-data")
	}
	compressed, err := gzipData(bytes.Repeat([]byte("a"), gzipThreshold+1))
	if err != nil {
		t.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	var decoded bytes.Buffer
	_, _ = decoded.ReadFrom(r)
	_ = r.Close()
	sameHash := contentHash([]byte("same"))
	if decoded.Len() != gzipThreshold+1 || sameHash == "" || sameHash == contentHash([]byte("different")) {
		t.Fatal("gzip/hash not deterministic")
	}
}

func TestOptionsReportsAndAnnotationFiltering(t *testing.T) {
	opts := Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"}
	opts.ApplyDefaults()
	if opts.ClusterExtensionName != "sub" || opts.InstallNamespace != "ns" || opts.SystemNamespace != "" {
		t.Fatalf("defaults: %#v", opts)
	}
	report := &PreMigrationReport{Checks: []CheckResult{{Passed: true}, {Name: "bad", Passed: false}}}
	if report.Passed() || len(report.FailedChecks()) != 1 {
		t.Fatal("report predicates incorrect")
	}
	filtered := filterAnnotations(map[string]string{"keep": "x", "olm.operatorframework.io/managed": "yes", "kubectl.kubernetes.io/last-applied-configuration": "x"})
	if len(filtered) != 2 || filtered["keep"] != "x" || filtered["olm.operatorframework.io/managed"] != "yes" {
		t.Fatalf("annotations not stripped: %#v", filtered)
	}
}

func TestPrepareInstallNamespace(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "source",
		Labels: map[string]string{
			"pod-security.kubernetes.io/enforce":             "restricted",
			"pod-security.kubernetes.io/enforce-version":     "latest",
			"security.openshift.io/scc.podSecurityLabelSync": "true",
			"unrelated.example.test/do-not-copy":             "value",
		},
	}}
	m := migrationTestClient(t, source)
	opts := Options{SubscriptionNamespace: "source", InstallNamespace: "target"}
	if err := m.PrepareInstallNamespace(ctx, opts); err != nil {
		t.Fatalf("PrepareInstallNamespace() error = %v", err)
	}
	var target corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "target"}, &target); err != nil {
		t.Fatalf("get target namespace: %v", err)
	}
	if got := target.Labels["pod-security.kubernetes.io/enforce"]; got != "restricted" {
		t.Fatalf("PSA label = %q, want restricted", got)
	}
	if got := target.Labels[sccPodSecurityLabelSync]; got != "true" {
		t.Fatalf("SCC label = %q, want true", got)
	}
	if _, found := target.Labels["unrelated.example.test/do-not-copy"]; found {
		t.Fatalf("target labels unexpectedly include unrelated source label: %#v", target.Labels)
	}

	target.Labels["pod-security.kubernetes.io/enforce"] = "baseline"
	if err := m.Client.Update(ctx, &target); err != nil {
		t.Fatalf("update target namespace: %v", err)
	}
	if err := m.PrepareInstallNamespace(ctx, opts); err != nil {
		t.Fatalf("PrepareInstallNamespace(existing) error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "target"}, &target); err != nil {
		t.Fatalf("get updated target namespace: %v", err)
	}
	if got := target.Labels["pod-security.kubernetes.io/enforce"]; got != "restricted" {
		t.Fatalf("updated PSA label = %q, want restricted", got)
	}
}

func TestInstallNamespaceRewriteAndDeletionAcknowledgement(t *testing.T) {
	ctx := context.Background()
	objects := []unstructured.Unstructured{
		{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "in-source", "namespace": "source"}}},
		{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "elsewhere", "namespace": "elsewhere"}}},
		{Object: map[string]interface{}{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole", "metadata": map[string]interface{}{"name": "cluster-role"}}},
	}
	RewriteInstallNamespace(objects, "source", "target")
	if got := objects[0].GetNamespace(); got != "target" {
		t.Fatalf("source object namespace = %q, want target", got)
	}
	if got := objects[1].GetNamespace(); got != "elsewhere" {
		t.Fatalf("other object namespace = %q, want unchanged", got)
	}
	if got := objects[2].GetNamespace(); got != "" {
		t.Fatalf("cluster-scoped object namespace = %q, want empty", got)
	}
	service := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "operator-metrics", "namespace": "source"},
		"spec": map[string]interface{}{
			"clusterIP":           "10.96.0.42",
			"clusterIPs":          []interface{}{"10.96.0.42"},
			"healthCheckNodePort": int64(30001),
			"ports":               []interface{}{map[string]interface{}{"port": int64(8443), "nodePort": int64(30002)}},
		},
	}}
	services := []unstructured.Unstructured{service}
	RewriteInstallNamespace(services, "source", "target")
	if _, found, _ := unstructured.NestedFieldNoCopy(services[0].Object, "spec", "clusterIP"); found {
		t.Fatal("rewritten Service retained source clusterIP")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(services[0].Object, "spec", "clusterIPs"); found {
		t.Fatal("rewritten Service retained source clusterIPs")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(services[0].Object, "spec", "healthCheckNodePort"); found {
		t.Fatal("rewritten Service retained source healthCheckNodePort")
	}
	ports, found, err := unstructured.NestedSlice(services[0].Object, "spec", "ports")
	if err != nil || !found {
		t.Fatalf("rewritten Service ports = %#v, found=%t, err=%v", ports, found, err)
	}
	if _, found := ports[0].(map[string]interface{})["nodePort"]; found {
		t.Fatal("rewritten Service retained source nodePort")
	}
	references := []unstructured.Unstructured{
		{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Service", "metadata": map[string]interface{}{"name": "operator-webhook", "namespace": "source"}}},
		{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": map[string]interface{}{"name": "operator", "namespace": "source"}}},
		{Object: map[string]interface{}{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
			"subjects": []interface{}{
				map[string]interface{}{"kind": "ServiceAccount", "name": "operator", "namespace": "source"},
				map[string]interface{}{"kind": "User", "name": "unchanged", "namespace": "source"},
			},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingWebhookConfiguration",
			"webhooks": []interface{}{map[string]interface{}{"clientConfig": map[string]interface{}{"service": map[string]interface{}{"name": "operator-webhook", "namespace": "source"}}}},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"spec": map[string]interface{}{"conversion": map[string]interface{}{"webhook": map[string]interface{}{"clientConfig": map[string]interface{}{"service": map[string]interface{}{"name": "operator-webhook", "namespace": "source"}}}}},
		}},
	}
	RewriteInstallNamespace(references, "source", "target")
	subjects, _, _ := unstructured.NestedSlice(references[2].Object, "subjects")
	if got := subjects[0].(map[string]interface{})["namespace"]; got != "target" {
		t.Fatalf("ServiceAccount subject namespace = %q, want target", got)
	}
	if got := subjects[1].(map[string]interface{})["namespace"]; got != "source" {
		t.Fatalf("non-ServiceAccount subject namespace = %q, want source", got)
	}
	webhooks, _, _ := unstructured.NestedSlice(references[3].Object, "webhooks")
	webhookService := webhooks[0].(map[string]interface{})["clientConfig"].(map[string]interface{})["service"].(map[string]interface{})
	if got := webhookService["namespace"]; got != "target" {
		t.Fatalf("webhook Service namespace = %q, want target", got)
	}
	conversionService, found, err := unstructured.NestedMap(references[4].Object, "spec", "conversion", "webhook", "clientConfig", "service")
	if err != nil || !found {
		t.Fatalf("CRD conversion Service = %#v, found=%t, err=%v", conversionService, found, err)
	}
	if got := conversionService["namespace"]; got != "target" {
		t.Fatalf("CRD conversion Service namespace = %q, want target", got)
	}

	sourceConfigMap := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "source", "uid": "source-config-uid"},
	}}
	otherConfigMap := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "unrelated", "namespace": "source"},
	}}
	resourceMigrator := migrationTestClient(t, sourceConfigMap, otherConfigMap)
	if err := resourceMigrator.DeleteSourceNamespaceResources(ctx, []unstructured.Unstructured{*sourceConfigMap.DeepCopy()}, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err != nil {
		t.Fatalf("DeleteSourceNamespaceResources() error = %v", err)
	}
	gotSource := &unstructured.Unstructured{}
	gotSource.SetAPIVersion("v1")
	gotSource.SetKind("ConfigMap")
	if err := resourceMigrator.Client.Get(ctx, client.ObjectKeyFromObject(sourceConfigMap), gotSource); !apierrors.IsNotFound(err) {
		t.Fatalf("source operator ConfigMap error = %v, want not found", err)
	}
	gotOther := &unstructured.Unstructured{}
	gotOther.SetAPIVersion("v1")
	gotOther.SetKind("ConfigMap")
	if err := resourceMigrator.Client.Get(ctx, client.ObjectKeyFromObject(otherConfigMap), gotOther); err != nil {
		t.Fatalf("unrelated ConfigMap was deleted: %v", err)
	}
	if err := resourceMigrator.DeleteSourceNamespaceResources(ctx, []unstructured.Unstructured{{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "no-uid", "namespace": "source"},
	}}}, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err == nil {
		t.Fatal("DeleteSourceNamespaceResources() unexpectedly deleted an object without a UID")
	}

	m := migrationTestClient(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source"}})
	opts := Options{SubscriptionNamespace: "source", InstallNamespace: "target"}
	if err := m.DeleteSourceNamespace(ctx, opts); err != nil {
		t.Fatalf("DeleteSourceNamespace(unacknowledged) error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "source"}, &corev1.Namespace{}); err != nil {
		t.Fatalf("unacknowledged deletion removed source namespace: %v", err)
	}
	opts.AcknowledgeNamespaceDelete = true
	if err := m.DeleteSourceNamespace(ctx, opts); err != nil {
		t.Fatalf("DeleteSourceNamespace(acknowledged) error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "source"}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("acknowledged deletion source namespace error = %v, want not found", err)
	}
}

func TestPrepareInstallNamespaceRejectsWeakerPSA(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}}}
	target := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "target", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}}}
	m := migrationTestClient(t, source, target)
	err := m.PrepareInstallNamespace(ctx, Options{SubscriptionNamespace: "source", InstallNamespace: "target"})
	if err == nil {
		t.Fatal("PrepareInstallNamespace() unexpectedly weakened target PSA enforcement")
	}
	var unchanged corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "target"}, &unchanged); err != nil {
		t.Fatalf("get target namespace: %v", err)
	}
	if got := unchanged.Labels["pod-security.kubernetes.io/enforce"]; got != "restricted" {
		t.Fatalf("target PSA enforcement = %q, want restricted", got)
	}
}

func TestPrepareInstallNamespaceRejectsExistingSystemManagedTarget(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "source",
		Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
	}}
	target := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "target",
		Labels: map[string]string{"existing.example.test/owner": "user"},
	}}
	m := migrationTestClient(t, source, target)
	err := m.PrepareInstallNamespace(ctx, Options{
		SubscriptionNamespace:         source.Name,
		InstallNamespace:              target.Name,
		SystemManagedInstallNamespace: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not owned by this migration") {
		t.Fatalf("PrepareInstallNamespace() error = %v, want existing system-managed target rejection", err)
	}

	var unchanged corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &unchanged); err != nil {
		t.Fatalf("get target namespace: %v", err)
	}
	if !reflect.DeepEqual(unchanged.Labels, target.Labels) {
		t.Fatalf("target labels changed: got %#v, want %#v", unchanged.Labels, target.Labels)
	}
}

func TestPrepareInstallNamespaceAllowsSystemManagedRetry(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "source",
		Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
	}}
	opts := Options{
		SubscriptionName:              "operator",
		SubscriptionNamespace:         source.Name,
		InstallNamespace:              "target",
		SystemManagedInstallNamespace: true,
	}
	m := migrationTestClient(t, source)
	if err := m.PrepareInstallNamespace(ctx, opts); err != nil {
		t.Fatalf("PrepareInstallNamespace(create) error = %v", err)
	}

	var created corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: opts.InstallNamespace}, &created); err != nil {
		t.Fatalf("get created target namespace: %v", err)
	}
	if got, want := created.Annotations[systemManagedNamespaceOwnerAnnotation], systemManagedNamespaceOwner(opts); got != want {
		t.Fatalf("system-managed owner annotation = %q, want %q", got, want)
	}

	if err := m.PrepareInstallNamespace(ctx, opts); err != nil {
		t.Fatalf("PrepareInstallNamespace(retry) error = %v", err)
	}
}

func TestPrepareInstallNamespaceRejectsSystemManagedTargetOwnedByAnotherMigration(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source"}}
	target := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "target",
		Annotations: map[string]string{systemManagedNamespaceOwnerAnnotation: "other/source"},
	}}
	m := migrationTestClient(t, source, target)
	err := m.PrepareInstallNamespace(ctx, Options{
		SubscriptionName:              "operator",
		SubscriptionNamespace:         source.Name,
		InstallNamespace:              target.Name,
		SystemManagedInstallNamespace: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not owned by this migration") {
		t.Fatalf("PrepareInstallNamespace() error = %v, want ownership rejection", err)
	}
}

func TestPrepareInstallNamespaceRejectsUnknownPSADefault(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "baseline"}}}
	target := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "target"}}
	m := migrationTestClient(t, source, target)
	err := m.PrepareInstallNamespace(ctx, Options{SubscriptionNamespace: "source", InstallNamespace: "target"})
	if err == nil {
		t.Fatal("PrepareInstallNamespace() unexpectedly changed an existing target with unknown PSA enforcement")
	}
	var unchanged corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "target"}, &unchanged); err != nil {
		t.Fatalf("get target namespace: %v", err)
	}
	if _, found := unchanged.Labels["pod-security.kubernetes.io/enforce"]; found {
		t.Fatalf("target PSA enforcement was changed: %#v", unchanged.Labels)
	}
}

func TestPrepareInstallNamespaceRejectsDifferentPSAEnforceVersion(t *testing.T) {
	ctx := context.Background()
	source := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "source", Labels: map[string]string{
		"pod-security.kubernetes.io/enforce":         "baseline",
		"pod-security.kubernetes.io/enforce-version": "v1.33",
	}}}
	target := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "target", Labels: map[string]string{
		"pod-security.kubernetes.io/enforce":         "baseline",
		"pod-security.kubernetes.io/enforce-version": "v1.34",
	}}}
	m := migrationTestClient(t, source, target)
	if err := m.PrepareInstallNamespace(ctx, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err == nil {
		t.Fatal("PrepareInstallNamespace() unexpectedly replaced target PSA policy version")
	}
	var unchanged corev1.Namespace
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "target"}, &unchanged); err != nil {
		t.Fatalf("get target namespace: %v", err)
	}
	if got := unchanged.Labels["pod-security.kubernetes.io/enforce-version"]; got != "v1.34" {
		t.Fatalf("target PSA policy version = %q, want v1.34", got)
	}
}

func TestEnsureTargetNamespaceResourcesAbsent(t *testing.T) {
	ctx := context.Background()
	source := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "source"},
	}}
	target := *source.DeepCopy()
	target.SetNamespace("target")
	existing := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "operator-config", Namespace: "target"}}
	m := migrationTestClient(t, existing)
	err := m.EnsureTargetNamespaceResourcesAbsent(ctx, []unstructured.Unstructured{source}, []unstructured.Unstructured{target}, Options{SubscriptionNamespace: "source", InstallNamespace: "target"})
	if err == nil || !strings.Contains(err.Error(), "target namespace resource collision") {
		t.Fatalf("EnsureTargetNamespaceResourcesAbsent() error = %v, want collision", err)
	}

	m = migrationTestClient(t)
	if err := m.EnsureTargetNamespaceResourcesAbsent(ctx, []unstructured.Unstructured{source}, []unstructured.Unstructured{target}, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err != nil {
		t.Fatalf("EnsureTargetNamespaceResourcesAbsent() error = %v, want no collision", err)
	}
}

func TestScaleSourceDeployments(t *testing.T) {
	ctx := context.Background()
	replicas := int32(2)
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "source"}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}}
	m := migrationTestClient(t, deployment)
	objects := []unstructured.Unstructured{{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]interface{}{"name": "operator", "namespace": "source"},
	}}}
	restore, err := m.ScaleSourceDeployments(ctx, objects, Options{SubscriptionNamespace: "source", InstallNamespace: "target"})
	if err != nil {
		t.Fatalf("ScaleSourceDeployments() error = %v", err)
	}
	var scaled appsv1.Deployment
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: "source", Name: "operator"}, &scaled); err != nil {
		t.Fatalf("get scaled Deployment: %v", err)
	}
	if scaled.Spec.Replicas == nil || *scaled.Spec.Replicas != 0 {
		t.Fatalf("scaled Deployment replicas = %v, want 0", scaled.Spec.Replicas)
	}
	if err := restore(ctx); err != nil {
		t.Fatalf("restore source Deployments: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: "source", Name: "operator"}, &scaled); err != nil {
		t.Fatalf("get restored Deployment: %v", err)
	}
	if scaled.Spec.Replicas == nil || *scaled.Spec.Replicas != 2 {
		t.Fatalf("restored Deployment replicas = %v, want 2", scaled.Spec.Replicas)
	}
}

func TestScaleSourceDeploymentsWaitsForSourcePodsAndRestoresOnFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	replicas := int32(1)
	controller := true
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "source", UID: types.UID("deployment-uid")}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "operator-abc", Namespace: "source", UID: types.UID("replicaset-uid"), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deployment.Name, UID: deployment.UID, Controller: &controller}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "operator-pod", Namespace: "source", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: &controller}}}}
	m := migrationTestClient(t, deployment, replicaSet, pod)
	objects := []unstructured.Unstructured{{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]interface{}{"name": "operator", "namespace": "source"},
	}}}
	if _, err := m.ScaleSourceDeployments(ctx, objects, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err == nil || !strings.Contains(err.Error(), "terminate Pods") {
		t.Fatalf("ScaleSourceDeployments() error = %v, want source Pod termination failure", err)
	}
	var restored appsv1.Deployment
	if err := m.Client.Get(context.Background(), client.ObjectKey{Namespace: "source", Name: "operator"}, &restored); err != nil {
		t.Fatalf("get restored Deployment: %v", err)
	}
	if restored.Spec.Replicas == nil || *restored.Spec.Replicas != replicas {
		t.Fatalf("restored Deployment replicas = %v, want %d", restored.Spec.Replicas, replicas)
	}
}

func TestScaleSourceDeploymentsIgnoresUnrelatedMatchingPods(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	controller := true
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "source", UID: types.UID("deployment-uid")}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "operator"}}}}
	ownedReplicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "operator-abc", Namespace: "source", UID: types.UID("owned-replicaset-uid"), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deployment.Name, UID: deployment.UID, Controller: &controller}}}}
	unrelatedReplicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-abc", Namespace: "source", UID: types.UID("unrelated-replicaset-uid")}}
	unrelatedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-pod", Namespace: "source", Labels: map[string]string{"app": "operator"}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: unrelatedReplicaSet.Name, UID: unrelatedReplicaSet.UID, Controller: &controller}}}}
	m := migrationTestClient(t, deployment, ownedReplicaSet, unrelatedReplicaSet, unrelatedPod)
	objects := []unstructured.Unstructured{{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]interface{}{"name": "operator", "namespace": "source"},
	}}}

	if _, err := m.ScaleSourceDeployments(ctx, objects, Options{SubscriptionNamespace: "source", InstallNamespace: "target"}); err != nil {
		t.Fatalf("ScaleSourceDeployments() error = %v, want unrelated Pod to be ignored", err)
	}
}

func TestScaleSourceDeploymentsRestoresAfterCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstReplicas, secondReplicas := int32(2), int32(1)
	first := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "source"}, Spec: appsv1.DeploymentSpec{Replicas: &firstReplicas}}
	second := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "source"}, Spec: appsv1.DeploymentSpec{Replicas: &secondReplicas}}
	m := migrationTestClient(t, first, second)
	m.Client = canceledScaleClient{Client: m.Client, cancel: cancel}
	objects := []unstructured.Unstructured{
		{Object: map[string]interface{}{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]interface{}{"name": "first", "namespace": "source"}}},
		{Object: map[string]interface{}{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]interface{}{"name": "second", "namespace": "source"}}},
	}

	_, err := m.ScaleSourceDeployments(ctx, objects, Options{SubscriptionNamespace: "source", InstallNamespace: "target"})
	if err == nil || !strings.Contains(err.Error(), "simulated scale failure") {
		t.Fatalf("ScaleSourceDeployments() error = %v, want scale failure", err)
	}

	var restored appsv1.Deployment
	if err := m.Client.Get(context.Background(), client.ObjectKey{Namespace: "source", Name: "first"}, &restored); err != nil {
		t.Fatalf("get restored Deployment: %v", err)
	}
	if restored.Spec.Replicas == nil || *restored.Spec.Replicas != firstReplicas {
		t.Fatalf("restored Deployment replicas = %v, want %d", restored.Spec.Replicas, firstReplicas)
	}
}

func TestCleanupResultErr(t *testing.T) {
	err := (&CleanupResult{Actions: []CleanupAction{{Description: "Delete OperatorCondition", Error: errors.New("forbidden")}}}).Err()
	if err == nil || !strings.Contains(err.Error(), "Delete OperatorCondition: forbidden") {
		t.Fatalf("CleanupResult.Err() = %v, want action error", err)
	}
}

// TestPrepareClusterObjectSet covers migration defaults and prerequisite validation.
func TestPrepareClusterObjectSet(t *testing.T) {
	establishedCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: clusterObjectSetCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}},
	}
	controller := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorControllerDeployName,
			Namespace: "openshift-operator-controller",
			Labels:    map[string]string{"app.kubernetes.io/name": "operator-controller"},
		},
	}
	m := migrationTestClient(t, establishedCRD, establishedClusterObjectDeploymentCRD(), controller)

	got, err := m.PrepareClusterObjectSet(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "operators"})
	if err != nil {
		t.Fatalf("PrepareClusterObjectSet() error = %v", err)
	}
	if got.SystemNamespace != "openshift-operator-controller" {
		t.Fatalf("SystemNamespace = %q, want discovered operator-controller namespace", got.SystemNamespace)
	}

	got, err = m.PrepareClusterObjectSet(context.Background(), Options{SubscriptionName: "sub", SystemNamespace: "chosen"})
	if err != nil {
		t.Fatalf("PrepareClusterObjectSet() with override error = %v", err)
	}
	if got.SystemNamespace != "chosen" {
		t.Fatalf("SystemNamespace override = %q, want chosen", got.SystemNamespace)
	}
}

func TestPrepareClusterObjectSetRejectsExistingClusterExtension(t *testing.T) {
	m := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub"}})
	_, err := m.PrepareClusterObjectSet(context.Background(), Options{SubscriptionName: "sub", SubscriptionNamespace: "operators"})
	if err == nil || !strings.Contains(err.Error(), "ClusterExtension sub already exists") {
		t.Fatalf("PrepareClusterObjectSet() error = %v, want existing ClusterExtension error", err)
	}
}

// TestPrepareClusterObjectSetRejectsDeletingOperatorControllerNamespace ensures a terminating controller namespace prevents staging.
func TestPrepareClusterObjectSetRejectsDeletingOperatorControllerNamespace(t *testing.T) {
	establishedCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: clusterObjectSetCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}},
	}
	controller := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      operatorControllerDeployName,
		Namespace: "operator-controller",
		Labels:    map[string]string{"app.kubernetes.io/name": "operator-controller"},
	}}
	for name, opts := range map[string]Options{
		"configured namespace": {
			SubscriptionName: "sub", SubscriptionNamespace: "operator-controller", InstallNamespace: "target",
			SystemNamespace: "operator-controller", AcknowledgeNamespaceDelete: true,
		},
		"discovered namespace": {
			SubscriptionName: "sub", SubscriptionNamespace: "operator-controller", InstallNamespace: "target",
			AcknowledgeNamespaceDelete: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := migrationTestClient(t, establishedCRD, establishedClusterObjectDeploymentCRD(), controller)
			_, err := m.PrepareClusterObjectSet(context.Background(), opts)
			if err == nil || !strings.Contains(err.Error(), "cannot delete source namespace \"operator-controller\"") {
				t.Fatalf("PrepareClusterObjectSet() error = %v, want source operator-controller namespace deletion rejection", err)
			}
		})
	}
}

// TestReadinessRequiresEstablishedCRD retains the lightweight API diagnostic.
func TestReadinessRequiresEstablishedCRD(t *testing.T) {
	m := migrationTestClient(t)
	if err := m.ensureClusterObjectSetCRD(context.Background()); err == nil || !strings.Contains(err.Error(), clusterObjectSetCRDName) {
		t.Fatalf("ensureClusterObjectSetCRD() error = %v, want missing CRD error", err)
	}

	m = migrationTestClient(t, &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: clusterObjectSetCRDName},
	})
	if err := m.ensureClusterObjectSetCRD(context.Background()); err == nil || !strings.Contains(err.Error(), "not established") {
		t.Fatalf("ensureClusterObjectSetCRD() error = %v, want unestablished CRD error", err)
	}
}

func TestEmptyLabelSelector(t *testing.T) {
	for name, selector := range map[string]*metav1.LabelSelector{
		"nil":         nil,
		"empty":       {},
		"labels":      {MatchLabels: map[string]string{"app": "operator"}},
		"expressions": {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpExists}}},
	} {
		got := isEmptyLabelSelector(selector)
		want := name == "nil" || name == "empty"
		if got != want {
			t.Errorf("%s: isEmptyLabelSelector() = %t, want %t", name, got, want)
		}
	}
}

func TestCatalogCreationAndErrors(t *testing.T) {
	if got := (&PackageNotFoundError{PackageName: "widgets", Version: "1.2.3", Channel: "stable", QueriedCatalogs: []string{"one"}}).Error(); !strings.Contains(got, "widgets") || !strings.Contains(got, "stable") || !strings.Contains(got, "one") {
		t.Fatalf("unexpected package-not-found error: %q", got)
	}

	serving := &ocv1.ClusterCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "existing"},
		Status:     ocv1.ClusterCatalogStatus{Conditions: []metav1.Condition{{Type: "Serving", Status: metav1.ConditionTrue}}},
	}
	m := migrationTestClient(t, serving)
	if err := m.CreateClusterCatalog(context.Background(), "existing", "example.invalid/catalog:v1"); err == nil {
		t.Fatal("creating an existing ClusterCatalog unexpectedly succeeded")
	}
}

func TestBackupSaveToDisk(t *testing.T) {
	b := &Backup{
		Subscription:          &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "sub", Namespace: "ns"}},
		ClusterServiceVersion: &operatorsv1alpha1.ClusterServiceVersion{ObjectMeta: metav1.ObjectMeta{Name: "sub.v1", Namespace: "ns"}},
		OperatorGroup:         &operatorsv1.OperatorGroup{ObjectMeta: metav1.ObjectMeta{Name: "og", Namespace: "ns"}},
		InstallPlan:           &operatorsv1alpha1.InstallPlan{ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: "ns"}},
	}
	dir := t.TempDir()
	if err := b.SaveToDisk(dir); err != nil {
		t.Fatalf("SaveToDisk: %v", err)
	}
	for file, name := range map[string]string{
		"subscription.yaml":          "sub",
		"clusterserviceversion.yaml": "sub.v1",
		"operatorgroup.yaml":         "og",
		"installplans/plan.yaml":     "plan",
	} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || !strings.Contains(string(data), name) {
			t.Errorf("backup %s = %q, err=%v", file, data, err)
		}
		if !strings.Contains(string(data), "apiVersion: operators.coreos.com/") || !strings.Contains(string(data), "kind:") {
			t.Errorf("backup %s is not an applyable Kubernetes manifest: %q", file, data)
		}
	}
}

func TestClusterRoleCleanup(t *testing.T) {
	role := func(name string, labels map[string]string) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	m := migrationTestClient(t,
		role("widgets-admin", map[string]string{"olm.owner": "widgets.v1"}),
		role("widgets-unrelated", map[string]string{"olm.owner": "widgets.v1"}),
		role("olm.og.operators.admin-abc", map[string]string{"olm.owner": "widgets.v1", "olm.managed": "true", "keep": "yes"}),
	)
	if roles := m.FindCRDClusterRoles(context.Background(), "widgets.v1"); len(roles) != 1 || roles[0] != "widgets-admin" {
		t.Fatalf("FindCRDClusterRoles() = %v", roles)
	}
	if stripped := m.stripOGAggregationClusterRoles(context.Background(), "operators"); len(stripped) != 1 || stripped[0] != "olm.og.operators.admin-abc" {
		t.Fatalf("stripOGAggregationClusterRoles() = %v", stripped)
	}
	var updated rbacv1.ClusterRole
	if err := m.Client.Get(context.Background(), client.ObjectKey{Name: "olm.og.operators.admin-abc"}, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Labels["keep"] != "yes" || updated.Labels["olm.owner"] != "" || updated.Labels["olm.managed"] != "" {
		t.Fatalf("unexpected labels after stripping: %#v", updated.Labels)
	}
}

func TestCleanupOperatorGroup(t *testing.T) {
	ctx := context.Background()
	og := &operatorsv1.OperatorGroup{ObjectMeta: metav1.ObjectMeta{Name: "og", Namespace: "ns"}}
	m := migrationTestClient(t, og)
	actions := m.cleanupOperatorGroup(ctx, Options{SubscriptionNamespace: "ns", DeleteOperatorGroup: true})
	if len(actions) != 1 || !actions[0].Succeeded {
		t.Fatalf("cleanup actions = %#v", actions)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(og), &operatorsv1.OperatorGroup{}); err == nil {
		t.Fatal("OperatorGroup was not deleted")
	}

	og = &operatorsv1.OperatorGroup{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns"}}
	sub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns"}}
	m = migrationTestClient(t, og, sub)
	actions = m.cleanupOperatorGroup(ctx, Options{SubscriptionNamespace: "ns", DeleteOperatorGroup: true})
	if len(actions) != 1 || !actions[0].Skipped {
		t.Fatalf("shared cleanup actions = %#v", actions)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(og), &operatorsv1.OperatorGroup{}); err != nil {
		t.Fatalf("shared OperatorGroup was deleted: %v", err)
	}
}

func TestScanStatesAndPublicHelpers(t *testing.T) {
	ctx := context.Background()
	conflictingSub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "conflict", Namespace: "ns"}, Spec: &operatorsv1alpha1.SubscriptionSpec{Package: "widgets"}}
	conflictingCE := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "conflict-ce", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns/conflict"}}}
	alreadyMigratedCE := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "done-ce", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "old/gone"}}}
	m := migrationTestClient(t, conflictingSub, conflictingCE, alreadyMigratedCE)

	results, err := m.ScanAll(ctx)
	if err != nil || len(results) != 2 {
		t.Fatalf("ScanAll() = %#v, %v", results, err)
	}
	if results[0].Status != OperatorStatusConflict || results[1].Status != OperatorStatusAlreadyMigrated {
		t.Fatalf("unexpected scan states: %#v", results)
	}
	result, err := m.Check(ctx, Options{SubscriptionName: "conflict", SubscriptionNamespace: "ns"})
	if err != nil || result.Status != OperatorStatusConflict {
		t.Fatalf("Check() = %#v, %v", result, err)
	}

	eligible := EligibleFromScan([]OperatorScanResult{{Status: OperatorStatusEligible}, {Status: OperatorStatusConflict}})
	if len(eligible) != 1 {
		t.Fatalf("EligibleFromScan() = %#v", eligible)
	}
	var summary strings.Builder
	PrintScanSummary([]OperatorScanResult{
		{Status: OperatorStatusConflict, SubscriptionNamespace: "ns", SubscriptionName: "conflict", Error: fmt.Errorf("overlap")},
		{Status: OperatorStatusIneligible, SubscriptionNamespace: "ns", SubscriptionName: "bad", FailedChecks: []CheckResult{{Name: "readiness", Message: "not ready"}}},
		{Status: OperatorStatusAlreadyMigrated, State: "ClusterExtension done-ce"},
		{Status: OperatorStatusEligible, SubscriptionNamespace: "ns", SubscriptionName: "good", PackageName: "widgets", Warnings: []string{"ns/dependent may depend on widgets"}},
	}, func(format string, args ...interface{}) { fmt.Fprintf(&summary, format, args...) })
	for _, status := range []string{"Conflict", "Ineligible", "AlreadyMigrated", "Eligible"} {
		if !strings.Contains(summary.String(), status) {
			t.Errorf("summary missing %q: %s", status, summary.String())
		}
	}
	if !strings.Contains(summary.String(), "ns/dependent may depend on widgets") {
		t.Errorf("summary omitted dependent warning: %s", summary.String())
	}
}

// TestCheckReturnsPassingAndFailingChecks verifies checks report both satisfied and failed prerequisites.
func TestCheckReturnsPassingAndFailingChecks(t *testing.T) {
	sub, csv := healthySubscriptionFixtures()
	sub.Status.State = operatorsv1alpha1.SubscriptionStateUpgradeAvailable
	m := migrationTestClient(t, sub, csv, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())

	result, err := m.Check(context.Background(), Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != OperatorStatusIneligible {
		t.Fatalf("status = %s, want Ineligible", result.Status)
	}
	var passed, failed bool
	for _, check := range result.Checks {
		passed = passed || check.Passed
		failed = failed || !check.Passed
	}
	if !passed || !failed {
		t.Fatalf("Check() should return both passing and failing diagnostics: %#v", result.Checks)
	}
	if len(result.FailedChecks) == 0 {
		t.Fatal("Check() omitted failed checks")
	}
	for _, check := range result.FailedChecks {
		if check.Passed {
			t.Fatalf("passing check in FailedChecks: %#v", check)
		}
	}
}

func TestScanAllKeepsMixedUnsafeOperatorsOutOfEligibleResults(t *testing.T) {
	ctx := context.Background()
	busySub, busyCSV := healthySubscriptionFixtures()
	busySub.Name, busyCSV.Name = "busy", "busy.v1"
	busySub.Status.InstalledCSV = busyCSV.Name
	busySub.Status.State = operatorsv1alpha1.SubscriptionStateUpgradeAvailable
	conflictSub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "conflict", Namespace: "ns"}, Spec: &operatorsv1alpha1.SubscriptionSpec{Package: "conflict"}}
	conflictCE := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "conflict", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns/conflict"}}}
	already := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "already", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "ns/gone"}}}
	m := migrationTestClient(t, busySub, busyCSV, conflictSub, conflictCE, already)

	results, err := m.ScanAll(ctx)
	if err != nil || len(results) != 3 {
		t.Fatalf("ScanAll() = %#v, %v", results, err)
	}
	if eligible := EligibleFromScan(results); len(eligible) != 0 {
		t.Fatalf("unsafe mixed scan returned eligible operators: %#v", eligible)
	}
	got := map[OperatorStatus]int{}
	for _, result := range results {
		got[result.Status]++
	}
	for _, status := range []OperatorStatus{OperatorStatusIneligible, OperatorStatusConflict, OperatorStatusAlreadyMigrated} {
		if got[status] != 1 {
			t.Fatalf("mixed scan status counts = %#v, want one %s", got, status)
		}
	}
}

// TestScanAllSubscriptionsWithOptionsAppliesAcknowledgments checks scan eligibility honors the supplied acknowledgments.
func TestScanAllSubscriptionsWithOptionsAppliesAcknowledgments(t *testing.T) {
	ctx := context.Background()
	sub, csv := healthySubscriptionFixtures()
	sub.Status.State = operatorsv1alpha1.SubscriptionStateUpgradeAvailable
	og := &operatorsv1.OperatorGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "scoped", Namespace: sub.Namespace},
		Spec:       operatorsv1.OperatorGroupSpec{TargetNamespaces: []string{sub.Namespace}},
	}
	m := migrationTestClient(t, sub, csv, og, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())

	without, err := m.ScanAllSubscriptions(ctx)
	if err != nil || len(without) != 1 {
		t.Fatalf("ScanAllSubscriptions() = %#v, %v", without, err)
	}
	with, err := m.ScanAllSubscriptionsWithOptions(ctx, Options{
		AcknowledgeNotSteadyState:   true,
		AcknowledgeWatchScopeChange: true,
	})
	if err != nil || len(with) != 1 {
		t.Fatalf("ScanAllSubscriptionsWithOptions() = %#v, %v", with, err)
	}
	failed := func(result OperatorScanResult, name string) bool {
		for _, check := range result.FailedChecks {
			if check.Name == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"Subscription state", "AllNamespaces mode"} {
		if !failed(without[0], name) {
			t.Fatalf("default scan did not fail %q: %#v", name, without[0])
		}
		if failed(with[0], name) {
			t.Fatalf("acknowledged scan still failed %q: %#v", name, with[0])
		}
	}
}

func TestMigrateEmitsStructuredProgressOnFailure(t *testing.T) {
	m := migrationTestClient(t)
	var events []ProgressEvent
	m.Progress = func(event ProgressEvent) { events = append(events, event) }
	err := m.Migrate(context.Background(), Options{SubscriptionName: "missing", SubscriptionNamespace: "ns"})
	if err == nil {
		t.Fatal("Migrate() unexpectedly succeeded")
	}
	if len(events) != 2 {
		t.Fatalf("got %d progress events, want 2: %#v", len(events), events)
	}
	if events[0].Step != ProgressStepProfile || events[0].Status != ProgressStarted || events[0].Message == "" {
		t.Fatalf("unexpected start event: %#v", events[0])
	}
	if events[1].Step != ProgressStepProfile || events[1].Status != ProgressFailed || events[1].Err == nil || events[1].Message != err.Error() {
		t.Fatalf("unexpected failure event: %#v", events[1])
	}
}

// TestPrerequisitesAndRecoveryErrors covers errors reported by prerequisite and recovery APIs.
func TestPrerequisitesAndRecoveryErrors(t *testing.T) {
	ctx := context.Background()
	sub, csv := healthySubscriptionFixtures()
	m := migrationTestClient(t, sub, csv, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	gotCSV, ip, readiness, compatibility, err := m.EnsurePrerequisites(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err != nil || gotCSV.Name != csv.Name || ip != nil || !readiness.Passed() || compatibility == nil {
		t.Fatalf("EnsurePrerequisites() = csv=%#v ip=%#v readiness=%#v compatibility=%#v err=%v", gotCSV, ip, readiness, compatibility, err)
	}
	if err := m.Migrate(ctx, Options{SubscriptionName: "missing", SubscriptionNamespace: "ns"}); err == nil {
		t.Fatal("Migrate() unexpectedly succeeded for a missing Subscription")
	}
	if err := m.RecoverFromBackup(ctx, Options{}, nil); err == nil {
		t.Fatal("RecoverFromBackup(nil) unexpectedly succeeded")
	}
	if err := m.RecoverBeforeCE(ctx, Options{ClusterExtensionName: "missing"}, nil); err == nil {
		t.Fatal("RecoverBeforeCE(nil) unexpectedly succeeded")
	}
	if _, err := m.Gather(ctx, Options{SubscriptionName: "missing", SubscriptionNamespace: "ns"}); err == nil {
		t.Fatal("Gather() unexpectedly succeeded for a missing Subscription")
	}
	if err := m.Rollback(ctx, Options{ClusterExtensionName: "missing"}); err == nil {
		t.Fatal("Rollback() unexpectedly succeeded for a missing ClusterExtension")
	}
	if err := m.Cleanup(ctx, Options{ClusterExtensionName: "missing"}); err == nil {
		t.Fatal("Cleanup() unexpectedly succeeded for a missing ClusterExtension")
	}
}

func TestGatherReportsPreparedClusterExtensionName(t *testing.T) {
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
	for _, tc := range []struct {
		name, subName, want string
	}{
		{name: "legal name", subName: "redis-operator", want: "redis-operator"},
		{name: "digit prefix", subName: "3scale-community-operator", want: "ext-3scale-community-operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := sub.DeepCopy()
			csv := csv.DeepCopy()
			sub.Name = tc.subName
			sub.Namespace = "openshift-operators"
			csv.Namespace = sub.Namespace
			m := migrationTestClient(t, sub, csv, catalog, establishedClusterObjectDeploymentCRD())
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*unstructured.UnstructuredList); ok {
						return nil
					}
					return c.List(ctx, list, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					options := &client.CreateOptions{}
					options.ApplyOptions(opts)
					if len(options.DryRun) > 0 {
						return nil
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			info, err := m.Gather(t.Context(), Options{
				SubscriptionName:      sub.Name,
				SubscriptionNamespace: sub.Namespace,
				SystemNamespace:       "controller",
			})
			if err != nil {
				t.Fatalf("Gather() error = %v", err)
			}
			if info.ClusterExtensionName != tc.want || info.SystemNamespace != "controller" {
				t.Fatalf("Gather() name = %q, namespace = %q", info.ClusterExtensionName, info.SystemNamespace)
			}
			var extensions ocv1.ClusterExtensionList
			if err := m.Client.List(t.Context(), &extensions); err != nil || len(extensions.Items) != 0 {
				t.Fatalf("Gather() persisted ClusterExtensions: %v, %+v", err, extensions.Items)
			}
		})
	}
}

func TestGatherRequiresControllerNamespace(t *testing.T) {
	sub, csv := healthySubscriptionFixtures()
	m := migrationTestClient(t, sub, csv, establishedClusterObjectDeploymentCRD())
	_, err := m.Gather(context.Background(), Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace})
	if err == nil || !strings.Contains(err.Error(), "operator-controller Deployment") {
		t.Fatalf("Gather() without the controller namespace = %v, want a prerequisite error", err)
	}
	if err := m.Client.Get(context.Background(), client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("Gather() changed source Subscription: %v", err)
	}
}

// TestMigrateRejectsUnsafeOperatorsWithoutMutation verifies the safety boundary
// of conversion: failures before preparation must leave OLMv0 resources intact.
func TestMigrateRejectsUnsafeOperatorsWithoutMutation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(*operatorsv1alpha1.Subscription, *operatorsv1alpha1.ClusterServiceVersion)
	}{
		{
			name: "not steady",
			mutate: func(sub *operatorsv1alpha1.Subscription, _ *operatorsv1alpha1.ClusterServiceVersion) {
				sub.Status.State = operatorsv1alpha1.SubscriptionStateUpgradeAvailable
			},
		},
		{
			name: "incompatible API service",
			mutate: func(_ *operatorsv1alpha1.Subscription, csv *operatorsv1alpha1.ClusterServiceVersion) {
				csv.Spec.APIServiceDefinitions.Owned = []operatorsv1alpha1.APIServiceDescription{{Name: "v1.widgets"}}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub, csv := healthySubscriptionFixtures()
			tt.mutate(sub, csv)
			m := migrationTestClient(t, sub, csv)

			if err := m.Migrate(ctx, Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace}); err == nil {
				t.Fatal("Migrate() unexpectedly accepted an unsafe operator")
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
				t.Fatalf("unsafe migration deleted Subscription: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(csv), &operatorsv1alpha1.ClusterServiceVersion{}); err != nil {
				t.Fatalf("unsafe migration deleted CSV: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKey{Name: sub.Name}, &ocv1.ClusterExtension{}); err == nil {
				t.Fatal("unsafe migration created a ClusterExtension")
			}
		})
	}
}

// TestNonImageCatalogSourceRejectsOperatorMigration rejects catalog sources that cannot be represented in OLMv1.
func TestNonImageCatalogSourceRejectsOperatorMigration(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name       string
		sourceType operatorsv1alpha1.SourceType
		image      string
		missing    bool
		wantReason string
	}{
		{name: "configmap", sourceType: operatorsv1alpha1.SourceTypeConfigmap, wantReason: "non-image CatalogSource catalogs/source"},
		{name: "internal", sourceType: operatorsv1alpha1.SourceTypeInternal, wantReason: "non-image CatalogSource catalogs/source"},
		{name: "address-only grpc", sourceType: operatorsv1alpha1.SourceTypeGrpc, wantReason: "non-image CatalogSource catalogs/source"},
		{name: "non-grpc with image", sourceType: operatorsv1alpha1.SourceTypeConfigmap, image: "registry.example/catalog:latest", wantReason: "non-image CatalogSource catalogs/source"},
		{name: "missing source", missing: true, wantReason: "references CatalogSource catalogs/source"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sub, csv := healthySubscriptionFixtures()
			sub.Spec.CatalogSource = "source"
			sub.Spec.CatalogSourceNamespace = "catalogs"
			cs := &operatorsv1alpha1.CatalogSource{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "catalogs"},
				Spec:       operatorsv1alpha1.CatalogSourceSpec{SourceType: tt.sourceType, Image: tt.image},
			}
			objects := []runtime.Object{sub, csv, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD()}
			if !tt.missing {
				objects = append(objects, cs)
			}
			m := migrationTestClient(t, objects...)
			opts := Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace, SystemNamespace: "olmv1-system"}

			for name, scan := range map[string]func() (*OperatorScanResult, error){
				"check": func() (*OperatorScanResult, error) { return m.Check(ctx, opts) },
				"scan all": func() (*OperatorScanResult, error) {
					results, err := m.ScanAll(ctx)
					if err != nil || len(results) != 1 {
						return nil, fmt.Errorf("ScanAll() returned %d results: %w", len(results), err)
					}
					return &results[0], nil
				},
			} {
				result, err := scan()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if result.Status != OperatorStatusIneligible || result.Eligible {
					t.Fatalf("%s accepted non-image CatalogSource: %#v", name, result)
				}
				found := false
				for _, check := range result.FailedChecks {
					if check.Name == "CatalogSource type" && strings.Contains(check.Message, tt.wantReason) {
						found = true
					}
				}
				if !found {
					t.Fatalf("%s omitted the CatalogSource reason: %#v", name, result.FailedChecks)
				}
				found = false
				for _, check := range result.Checks {
					if check.Name == "CatalogSource type" && !check.Passed && strings.Contains(check.Message, tt.wantReason) {
						found = true
					}
				}
				if !found {
					t.Fatalf("%s omitted the CatalogSource reason from CLI-visible checks: %#v", name, result.Checks)
				}
			}

			if _, err := m.Gather(ctx, opts); err == nil || !strings.Contains(err.Error(), tt.wantReason) {
				t.Fatalf("Gather() error = %v, want %q", err, tt.wantReason)
			}
			if err := m.Migrate(ctx, opts); err == nil || !strings.Contains(err.Error(), tt.wantReason) {
				t.Fatalf("Migrate() error = %v, want %q", err, tt.wantReason)
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
				t.Fatalf("rejected migration deleted Subscription: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(csv), &operatorsv1alpha1.ClusterServiceVersion{}); err != nil {
				t.Fatalf("rejected migration deleted CSV: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKey{Name: sub.Name}, &ocv1.ClusterExtension{}); err == nil {
				t.Fatal("rejected migration created a ClusterExtension")
			}
		})
	}
}

func TestSubscriptionCatalogSourceMustExistAndBeImageBacked(t *testing.T) {
	ctx := context.Background()
	sub, _ := healthySubscriptionFixtures()
	sub.Spec.CatalogSource = "source"
	sub.Spec.CatalogSourceNamespace = "catalogs"
	m := migrationTestClient(t, sub)
	if err := m.validateSubscriptionCatalogSource(ctx, sub); err == nil || !strings.Contains(err.Error(), "CatalogSource catalogs/source") {
		t.Fatalf("missing source error = %v", err)
	}
	cs := &operatorsv1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "catalogs"},
		Spec: operatorsv1alpha1.CatalogSourceSpec{
			SourceType: operatorsv1alpha1.SourceTypeGrpc,
			Image:      "registry.example/catalog:latest",
		},
	}
	m = migrationTestClient(t, sub, cs)
	if err := m.validateSubscriptionCatalogSource(ctx, sub); err != nil {
		t.Fatalf("image-backed grpc source rejected: %v", err)
	}
}

// TestMigrationOperationsRejectInvalidInstallPlanCatalogSource checks unsupported catalog sources are rejected across migration entry points.
func TestMigrationOperationsRejectInvalidInstallPlanCatalogSource(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name             string
		effectiveCatalog runtime.Object
	}{
		{name: "missing"},
		{
			name: "non-image",
			effectiveCatalog: &operatorsv1alpha1.CatalogSource{
				ObjectMeta: metav1.ObjectMeta{Name: "effective", Namespace: "catalogs"},
				Spec:       operatorsv1alpha1.CatalogSourceSpec{SourceType: operatorsv1alpha1.SourceTypeConfigmap},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sub, csv := healthySubscriptionFixtures()
			sub.Spec.CatalogSource = "subscription"
			sub.Spec.CatalogSourceNamespace = "catalogs"
			sub.Status.InstallPlanRef = &corev1.ObjectReference{Name: "plan", Namespace: sub.Namespace}
			ip := &operatorsv1alpha1.InstallPlan{
				ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: sub.Namespace},
				Status: operatorsv1alpha1.InstallPlanStatus{BundleLookups: []operatorsv1alpha1.BundleLookup{{
					Identifier: csv.Name,
					CatalogSourceRef: &corev1.ObjectReference{
						Name:      "effective",
						Namespace: "catalogs",
					},
				}}},
			}
			subscriptionCatalog := &operatorsv1alpha1.CatalogSource{
				ObjectMeta: metav1.ObjectMeta{Name: "subscription", Namespace: "catalogs"},
				Spec: operatorsv1alpha1.CatalogSourceSpec{
					SourceType: operatorsv1alpha1.SourceTypeGrpc,
					Image:      "registry.example/subscription:latest",
				},
			}
			objects := []runtime.Object{sub, csv, ip, subscriptionCatalog, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD()}
			if tt.effectiveCatalog != nil {
				objects = append(objects, tt.effectiveCatalog)
			}
			m := migrationTestClient(t, objects...)

			opts := Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace, SystemNamespace: "olmv1-system"}
			_, err := m.Gather(ctx, opts)
			if err == nil || !strings.Contains(err.Error(), "effective CatalogSource catalogs/effective") {
				t.Fatalf("Gather() error = %v, want invalid effective CatalogSource", err)
			}
			if err := m.Migrate(ctx, opts); err == nil || !strings.Contains(err.Error(), "effective CatalogSource catalogs/effective") {
				t.Fatalf("Migrate() error = %v, want invalid effective CatalogSource", err)
			}
			var unchangedSub operatorsv1alpha1.Subscription
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &unchangedSub); err != nil || !reflect.DeepEqual(unchangedSub.Spec, sub.Spec) || !reflect.DeepEqual(unchangedSub.Status, sub.Status) {
				t.Fatalf("Migrate() changed the source Subscription: %v", err)
			}

			for name, scan := range map[string]func() (*OperatorScanResult, error){
				"check": func() (*OperatorScanResult, error) { return m.Check(ctx, opts) },
				"scan all": func() (*OperatorScanResult, error) {
					results, err := m.ScanAll(ctx)
					if err != nil || len(results) != 1 {
						return nil, fmt.Errorf("ScanAll() returned %d results: %w", len(results), err)
					}
					return &results[0], nil
				},
			} {
				result, err := scan()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if result.Status != OperatorStatusIneligible || result.Eligible {
					t.Fatalf("%s accepted invalid effective CatalogSource: %#v", name, result)
				}
				found := false
				for _, check := range result.FailedChecks {
					if check.Name == "CatalogSource type" && strings.Contains(check.Message, "effective CatalogSource catalogs/effective") {
						found = true
					}
				}
				if !found {
					t.Fatalf("%s omitted effective CatalogSource failure: %#v", name, result.FailedChecks)
				}
				found = false
				for _, check := range result.Checks {
					if check.Name == "CatalogSource type" && !check.Passed && strings.Contains(check.Message, "effective CatalogSource catalogs/effective") {
						found = true
					}
				}
				if !found {
					t.Fatalf("%s omitted effective CatalogSource failure from CLI-visible checks: %#v", name, result.Checks)
				}
			}
		})
	}
}

func TestRollbackAndCleanupRejectInvalidInputWithoutMutation(t *testing.T) {
	ctx := context.Background()
	installed := &ocv1.ClusterExtension{
		ObjectMeta: metav1.ObjectMeta{
			Name: "installed",
			Annotations: map[string]string{
				MigratedFromSubscriptionAnnotation:    "ns/sub",
				MigrationSubscriptionBackupAnnotation: `{}`,
			},
		},
		Status: ocv1.ClusterExtensionStatus{Conditions: []metav1.Condition{{Type: "Installed", Status: metav1.ConditionTrue}}},
	}
	cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "installed-1"}}
	m := migrationTestClient(t, installed, cos)
	if err := m.Rollback(ctx, Options{ClusterExtensionName: "installed"}); err == nil {
		t.Fatal("rollback of Installed=True ClusterExtension unexpectedly succeeded without acknowledgement")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(installed), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("unacknowledged rollback deleted ClusterExtension: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cos), &ocv1.ClusterObjectSet{}); err != nil {
		t.Fatalf("unacknowledged rollback deleted ClusterObjectSet: %v", err)
	}

	invalid := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "invalid", Annotations: map[string]string{MigratedFromSubscriptionAnnotation: "not-a-reference"}}}
	sub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "sub", Namespace: "ns"}}
	m = migrationTestClient(t, invalid, sub)
	if err := m.CleanupConflict(ctx, "invalid"); err == nil {
		t.Fatal("cleanup accepted an invalid migrated-from-subscription annotation")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("invalid conflict cleanup deleted Subscription: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(invalid), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("invalid conflict cleanup deleted ClusterExtension: %v", err)
	}
}

// TestCreateClusterObjectSetPreservesTemporarySecretsOnCollision protects Secret artifacts when an existing target prevents staging.
func TestCreateClusterObjectSetPreservesTemporarySecretsOnCollision(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	m.Client = failingMigrationClient{Client: m.Client, failCODCreate: true}
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "ns"},
	}}
	err := m.CreateClusterObjectSet(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", SystemNamespace: "olmv1-system"}, &MigrationInfo{
		PackageName: "widgets", BundleName: "widgets.v1", Version: "1.0.0", CollectedObjects: []unstructured.Unstructured{object},
	})
	if err == nil || !apierrors.IsAlreadyExists(err) {
		t.Fatalf("CreateClusterObjectSet() error = %v, want collision", err)
	}
	var secrets corev1.SecretList
	if err := m.Client.List(ctx, &secrets, client.InNamespace("olmv1-system")); err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) == 0 {
		t.Fatal("COD collision removed temporary Secret(s) despite unknown ownership")
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "sub"}, &ocv1.ClusterObjectDeployment{}); err == nil {
		t.Fatal("COD collision created a ClusterObjectSet")
	}
}

// TestCreateMigrationResourcesTreatsCODCollisionAsPotentiallyActive ensures a colliding deployment cannot trigger unsafe automatic recovery.
func TestCreateMigrationResourcesTreatsCODCollisionAsPotentiallyActive(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	m.Client = failingMigrationClient{Client: m.Client, failCODCreate: true}
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "ns"},
	}}
	result, err := m.CreateMigrationResources(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "sub", SystemNamespace: "olmv1-system"}, &MigrationInfo{
		PackageName: "widgets", BundleName: "widgets.v1", Version: "1.0.0", CollectedObjects: []unstructured.Unstructured{object},
	}, nil)
	if err == nil || !apierrors.IsAlreadyExists(err) {
		t.Fatalf("CreateMigrationResources() error = %v, want COD collision", err)
	}
	if !result.TargetMayBeActive {
		t.Fatal("CreateMigrationResources() TargetMayBeActive = false, want true after COD collision")
	}
}

// TestCreateClusterObjectSetPreservesSecretsAfterUnknownCreateOutcome preserves artifacts when deployment creation may have succeeded.
func TestCreateClusterObjectSetPreservesSecretsAfterUnknownCreateOutcome(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	m.Client = failingMigrationClient{Client: m.Client, unknownCODCreate: true}
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "ns"},
	}}
	err := m.CreateClusterObjectSet(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", SystemNamespace: "olmv1-system"}, &MigrationInfo{
		PackageName: "widgets", BundleName: "widgets.v1", Version: "1.0.0", CollectedObjects: []unstructured.Unstructured{object},
	})
	if err == nil || !strings.Contains(err.Error(), "refusing automatic cleanup") {
		t.Fatalf("CreateClusterObjectSet() error = %v, want unknown ownership cleanup refusal", err)
	}
	var secrets corev1.SecretList
	if err := m.Client.List(ctx, &secrets, client.InNamespace("olmv1-system")); err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) == 0 {
		t.Fatal("unknown COD creation outcome removed Secret references")
	}
}

func TestCreateClusterExtensionAlreadyExistsIsKnownOutcome(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t)
	m.Client = failingMigrationClient{Client: m.Client, failCECreate: true}
	ce, ownershipUnknown, err := m.createClusterExtension(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "sub"}, &MigrationInfo{PackageName: "widgets"})
	if err == nil || !apierrors.IsAlreadyExists(err) {
		t.Fatalf("createClusterExtension() error = %v, want already exists", err)
	}
	if ce != nil || ownershipUnknown {
		t.Fatalf("createClusterExtension() = ce=%#v, ownershipUnknown=%t, want known non-created outcome", ce, ownershipUnknown)
	}
}

func TestCreateClusterExtensionRecordsNamespaceDeletionAcknowledgement(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t)
	m.Client = failingMigrationClient{Client: m.Client, failCEAfterCreate: true}
	_, _, err := m.createClusterExtension(ctx, Options{
		SubscriptionName:           "sub",
		SubscriptionNamespace:      "source",
		ClusterExtensionName:       "sub",
		AcknowledgeNamespaceDelete: true,
	}, &MigrationInfo{PackageName: "widgets"})
	if err == nil {
		t.Fatal("createClusterExtension() unexpectedly succeeded")
	}
	var ce ocv1.ClusterExtension
	if getErr := m.Client.Get(ctx, client.ObjectKey{Name: "sub"}, &ce); getErr != nil {
		t.Fatalf("get created ClusterExtension: %v", getErr)
	}
	if got := ce.Annotations[AnnotationAcknowledgedPrefix+"namespace-delete"]; got != "true" {
		t.Fatalf("namespace deletion acknowledgement = %q, want true", got)
	}
}

// TestCreateMigrationResourcesPreservesTrackedCODAfterClusterExtensionFailure retains an active deployment when extension creation fails.
func TestCreateMigrationResourcesPreservesTrackedCODAfterClusterExtensionFailure(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
	baseClient := m.Client
	m.Client = failingMigrationClient{Client: baseClient, succeedCOD: true, failCECreate: true}
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "ns"},
	}}
	result, err := m.CreateMigrationResources(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "sub", SystemNamespace: "olmv1-system"}, &MigrationInfo{
		PackageName: "widgets", BundleName: "widgets.v1", Version: "1.0.0", CollectedObjects: []unstructured.Unstructured{object},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "ClusterExtension creation failed") {
		t.Fatalf("CreateMigrationResources() error = %v, want ClusterExtension creation failure", err)
	}
	if !result.TargetMayBeActive {
		t.Fatal("CreateMigrationResources() TargetMayBeActive = false, want true after COD success")
	}
	m.Client = baseClient
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "sub"}, &ocv1.ClusterObjectDeployment{}); err != nil {
		t.Fatalf("ClusterExtension failure deleted the ClusterObjectSet needed for explicit recovery: %v", err)
	}
}

// TestCreateClusterObjectSetPreservesSecretsAfterReadinessFailure keeps artifacts needed by a deployment that may already be reconciling.
func TestCreateClusterObjectSetPreservesSecretsAfterReadinessFailure(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, establishedClusterObjectSetCRD(), establishedClusterObjectDeploymentCRD())
	baseClient := m.Client
	m.Client = failingMigrationClient{Client: baseClient, invalidCOD: true}
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "operator-config", "namespace": "ns"},
	}}
	err := m.CreateClusterObjectSet(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns", SystemNamespace: "olmv1-system"}, &MigrationInfo{
		PackageName: "widgets", BundleName: "widgets.v1", Version: "1.0.0", CollectedObjects: []unstructured.Unstructured{object},
	})
	if err == nil {
		t.Fatal("CreateClusterObjectSet() unexpectedly completed without COD status")
	}
	m.Client = baseClient
	var secrets corev1.SecretList
	if err := m.Client.List(ctx, &secrets, client.InNamespace("olmv1-system")); err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) == 0 {
		t.Fatalf("COD readiness failure removed Secret references: %#v", secrets.Items)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "sub"}, &ocv1.ClusterObjectDeployment{}); err != nil {
		t.Fatal("COD readiness failure removed ClusterObjectDeployment")
	}
}

func TestRecoverBeforeCEPreservesResourcesItDidNotCreate(t *testing.T) {
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "sub-1-ref", Namespace: "olmv1-system",
		Labels: map[string]string{LabelRevisionName: "sub-1", LabelOwnerName: "sub"},
	}}
	cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "sub-1"}}
	m := migrationTestClient(t, secret, cos)
	if err := m.RecoverBeforeCE(ctx, Options{ClusterExtensionName: "sub"}, nil); err == nil {
		t.Fatal("RecoverBeforeCE() unexpectedly succeeded without a backup")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}); err != nil {
		t.Fatalf("RecoverBeforeCE() deleted a pre-existing COS reference Secret: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cos), &ocv1.ClusterObjectSet{}); err != nil {
		t.Fatalf("RecoverBeforeCE() deleted a pre-existing ClusterObjectSet: %v", err)
	}
}

// TestRecoverCreatedMigrationResourcesPreservesActiveTargetResources refuses recovery that could destroy an active migration target.
func TestRecoverCreatedMigrationResourcesPreservesActiveTargetResources(t *testing.T) {
	ctx := context.Background()
	createdSecret := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "created-ref", Namespace: "olmv1-system"}}
	otherSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-ref", Namespace: "olmv1-system"}}
	createdCOD := &ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{Name: "created-1"}}
	otherCOD := &ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{Name: "other-1"}}
	createdCE := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "created"}}
	m := migrationTestClient(t, &createdSecret, otherSecret, createdCOD, otherCOD, createdCE)
	sub, _ := healthySubscriptionFixtures()

	err := m.recoverCreatedMigrationResources(ctx, Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace}, &Backup{Subscription: sub}, &createdMigrationResources{
		cod:     createdCOD,
		secrets: []corev1.Secret{createdSecret},
		ce:      createdCE,
	})
	if err == nil || !strings.Contains(err.Error(), "preserving migration resources") {
		t.Fatalf("recovery error = %v, want preserved target resources", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); !apierrors.IsNotFound(err) {
		t.Fatalf("recovery restored OLMv0 despite a potentially active COD: %v", err)
	}
	for _, object := range []client.Object{&createdSecret, createdCOD, createdCE} {
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatalf("recovery deleted created %T %q: %v", object, object.GetName(), err)
		}
	}
	for _, object := range []client.Object{otherSecret, otherCOD} {
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatalf("recovery deleted untracked %T %q: %v", object, object.GetName(), err)
		}
	}
}

// TestWaitForClusterObjectSetAvailable requires the current Ready condition for workload availability.
func TestWaitForClusterObjectSetAvailable(t *testing.T) {
	ctx := context.Background()
	cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "sub-1"}, Status: ocv1.ClusterObjectSetStatus{Conditions: []metav1.Condition{{
		Type: ocv1.ClusterObjectSetTypeReady, Status: metav1.ConditionTrue,
	}}}}
	m := migrationTestClient(t, cos)
	if err := m.WaitForClusterObjectSetAvailable(ctx, cos.Name); err != nil {
		t.Fatalf("WaitForClusterObjectSetAvailable() error = %v", err)
	}
}

// TestRecoverCreatedMigrationResourcesRefusesUnknownOwnership fails closed when target ownership cannot be established.
func TestRecoverCreatedMigrationResourcesRefusesUnknownOwnership(t *testing.T) {
	ctx := context.Background()
	cos := &ocv1.ClusterObjectDeployment{ObjectMeta: metav1.ObjectMeta{Name: "possibly-foreign-1"}}
	m := migrationTestClient(t, cos)
	err := m.recoverCreatedMigrationResources(ctx, Options{}, nil, &createdMigrationResources{
		cod:              cos,
		ownershipUnknown: true,
	})
	if err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("recovery error = %v, want unknown ownership", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cos), &ocv1.ClusterObjectDeployment{}); err != nil {
		t.Fatalf("recovery deleted a resource with unknown ownership: %v", err)
	}
}

func TestSplitSubRefRejectsMalformedReferences(t *testing.T) {
	for _, ref := range []string{"", "ns", "ns/", "/sub", "ns/sub/extra", "invalid_namespace/sub", "ns/invalid_name"} {
		if _, _, err := splitSubRef(ref); err == nil {
			t.Fatalf("splitSubRef(%q) unexpectedly succeeded", ref)
		}
	}
	if namespace, name, err := splitSubRef("valid-ns/valid.subscription"); err != nil || namespace != "valid-ns" || name != "valid.subscription" {
		t.Fatalf("splitSubRef(valid) = %q, %q, %v", namespace, name, err)
	}
}

func TestCreateClusterExtensionRejectsNameCollisionWithoutReplacement(t *testing.T) {
	ctx := context.Background()
	existing := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub", Annotations: map[string]string{"keep": "existing"}}}
	m := migrationTestClient(t, existing)
	err := m.CreateClusterExtension(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"}, &MigrationInfo{PackageName: "widgets"})
	if err == nil {
		t.Fatal("CreateClusterExtension() unexpectedly replaced an existing ClusterExtension")
	}
	var got ocv1.ClusterExtension
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "sub"}, &got); err != nil || got.Annotations["keep"] != "existing" {
		t.Fatalf("existing ClusterExtension changed after collision: %#v, err=%v", got, err)
	}
}

func TestEnsureClusterExtensionAbsent(t *testing.T) {
	ctx := context.Background()
	m := migrationTestClient(t, &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub"}})
	if err := m.ensureClusterExtensionAbsent(ctx, "sub"); err == nil {
		t.Fatal("existing ClusterExtension passed pre-migration check")
	}
	if err := m.ensureClusterExtensionAbsent(ctx, "available"); err != nil {
		t.Fatalf("absent ClusterExtension failed pre-migration check: %v", err)
	}
}

func TestMigrateRejectsExistingClusterExtensionWithoutMutation(t *testing.T) {
	ctx := context.Background()
	sub, csv := healthySubscriptionFixtures()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub"}}
	m := migrationTestClient(t, sub, csv, ce)
	if err := m.Migrate(ctx, Options{SubscriptionName: sub.Name, SubscriptionNamespace: sub.Namespace}); err == nil {
		t.Fatal("Migrate() unexpectedly accepted an existing ClusterExtension")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("existing ClusterExtension migration deleted Subscription: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(csv), &operatorsv1alpha1.ClusterServiceVersion{}); err != nil {
		t.Fatalf("existing ClusterExtension migration deleted CSV: %v", err)
	}
}

func TestRollbackRejectsMissingAndMalformedBackupsWithoutMutation(t *testing.T) {
	ctx := context.Background()
	for name, annotations := range map[string]map[string]string{
		"missing backup":     {MigratedFromSubscriptionAnnotation: "ns/sub"},
		"malformed backup":   {MigratedFromSubscriptionAnnotation: "ns/sub", MigrationSubscriptionBackupAnnotation: "{"},
		"empty backup":       {MigratedFromSubscriptionAnnotation: "ns/sub", MigrationSubscriptionBackupAnnotation: `{}`},
		"missing source ref": {MigrationSubscriptionBackupAnnotation: `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "sub", Annotations: annotations}}
			cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "sub-1"}}
			m := migrationTestClient(t, ce, cos)
			if err := m.Rollback(ctx, Options{ClusterExtensionName: "sub", AcknowledgeInstalled: true}); err == nil {
				t.Fatal("Rollback() unexpectedly accepted invalid backup metadata")
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
				t.Fatalf("invalid rollback deleted ClusterExtension: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cos), &ocv1.ClusterObjectSet{}); err != nil {
				t.Fatalf("invalid rollback deleted ClusterObjectSet: %v", err)
			}
		})
	}
}

func TestRollbackAfterApplyDefaultsKeepsCallerNameProvenance(t *testing.T) {
	ctx := context.Background()
	annotated := map[string]string{
		MigratedFromSubscriptionAnnotation:    "openshift-operators/redis-operator",
		MigrationSubscriptionBackupAnnotation: `{"name":"redis","source":"community-operators","sourceNamespace":"openshift-marketplace"}`,
	}
	renamed := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-operator", Annotations: annotated}}
	m := migrationTestClient(t, renamed)
	opts := Options{SubscriptionName: "redis-operator", SubscriptionNamespace: "openshift-operators", AcknowledgeInstalled: true}
	opts.ApplyDefaults()
	err := m.Rollback(ctx, opts)
	if err == nil || strings.Contains(err.Error(), "failed to get ClusterExtension redis-operator") || !strings.Contains(err.Error(), `source namespace "openshift-operators" must exist`) {
		t.Fatalf("defaulted rollback error = %v", err)
	}

	sameName := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{Name: "redis-operator", Annotations: annotated}}
	other := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-redis-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation: "openshift-operators/redis-operator",
		},
	}}
	explicit := migrationTestClient(t, sameName, other)
	chosen := Options{
		SubscriptionName: "redis-operator", SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName: "redis-operator", AcknowledgeInstalled: true,
	}
	chosen.ApplyDefaults()
	err = explicit.Rollback(ctx, chosen)
	if err == nil || strings.Contains(err.Error(), "multiple ClusterExtensions") || !strings.Contains(err.Error(), `source namespace "openshift-operators" must exist`) {
		t.Fatalf("explicit same-name rollback error = %v", err)
	}
}

func TestRollbackAndCleanupRejectReplacedClusterExtension(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-sub",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns/sub",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	sub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "sub", Namespace: "ns"}}
	m := migrationTestClient(t, ce, sub)
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), ce); err != nil {
		t.Fatal(err)
	}
	replaced := resolvedClusterExtension{name: ce.Name, uid: "replaced", subRef: "ns/sub"}
	if err := m.rollbackClusterExtension(ctx, ce.Name, true, replaced); err == nil || !strings.Contains(err.Error(), "was replaced after resolution") {
		t.Fatalf("Rollback() error = %v", err)
	}
	if err := m.cleanupConflict(ctx, ce.Name, replaced); err == nil || !strings.Contains(err.Error(), "was replaced after resolution") {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(sub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("rejected cleanup deleted Subscription: %v", err)
	}
}

func TestRollbackResolvesRenamedCE(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-3scale-community-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "openshift-operators/3scale-community-operator",
			MigrationSubscriptionBackupAnnotation: `{"name":"3scale","source":"community-operators","sourceNamespace":"openshift-marketplace"}`,
		},
	}}
	cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "ext-3scale-community-operator-1"}}
	m := migrationTestClient(t, ce, cos)

	opts := Options{
		SubscriptionName:      "3scale-community-operator",
		SubscriptionNamespace: "openshift-operators",
		AcknowledgeInstalled:  true,
	}
	prepared := opts
	prepared.clusterExtensionNameSet = prepared.ClusterExtensionName != ""
	prepared.ApplyDefaults()
	if got, err := m.resolveEffectiveCEName(ctx, prepared); err != nil || got.name != ce.Name {
		t.Fatalf("resolved ClusterExtension = %q, err = %v", got.name, err)
	}
	if err := m.Rollback(ctx, opts); err == nil {
		t.Fatal("rollback continued without a source namespace")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("Rollback deleted ClusterExtension: %v", err)
	}
}

func TestCleanupResolvesRenamedCE(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-3scale-community-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation: "openshift-operators/3scale-community-operator",
		},
	}}
	m := migrationTestClient(t, ce)

	opts := Options{
		SubscriptionName:      "3scale-community-operator",
		SubscriptionNamespace: "openshift-operators",
	}
	prepared := opts
	prepared.clusterExtensionNameSet = prepared.ClusterExtensionName != ""
	prepared.ApplyDefaults()
	if got, err := m.resolveEffectiveCEName(ctx, prepared); err != nil || got.name != ce.Name {
		t.Fatalf("resolved ClusterExtension = %q, err = %v", got.name, err)
	}
	if err := m.Cleanup(ctx, opts); err == nil {
		t.Fatal("cleanup continued without a catalog package")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("Cleanup deleted ClusterExtension: %v", err)
	}
}

func TestRollbackAndCleanupRejectAmbiguousAnnotatedTargets(t *testing.T) {
	ctx := context.Background()
	subRef := "openshift-operators/3scale-community-operator"
	annotated := func(name string) *ocv1.ClusterExtension {
		return &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
		}}
	}
	m := migrationTestClient(t, annotated("three-scale"), annotated("ext-3scale-community-operator"))
	opts := Options{SubscriptionName: "3scale-community-operator", SubscriptionNamespace: "openshift-operators"}

	err := m.Rollback(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "multiple ClusterExtensions ext-3scale-community-operator, three-scale are annotated for Subscription "+subRef) {
		t.Fatalf("Rollback() error = %v", err)
	}
	err = m.Cleanup(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "pass the exact ClusterExtension name") {
		t.Fatalf("Cleanup() error = %v", err)
	}
	for _, name := range []string{"three-scale", "ext-3scale-community-operator"} {
		if err := m.Client.Get(ctx, client.ObjectKey{Name: name}, &ocv1.ClusterExtension{}); err != nil {
			t.Fatalf("ambiguous ClusterExtension %s changed: %v", name, err)
		}
	}

	err = m.Rollback(ctx, Options{
		SubscriptionName:      "3scale-community-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "three-scale",
		AcknowledgeInstalled:  true,
	})
	if err == nil || strings.Contains(err.Error(), "multiple ClusterExtensions") || !strings.Contains(err.Error(), "ClusterExtension three-scale") {
		t.Fatalf("explicit Rollback() error = %v, want the named target", err)
	}
}

func TestRollbackAndCleanupSelectExplicitNameEqualToSubscription(t *testing.T) {
	ctx := context.Background()
	subRef := "ns/sub"
	annotated := func(name string) *ocv1.ClusterExtension {
		return &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{MigratedFromSubscriptionAnnotation: subRef},
		}}
	}
	m := migrationTestClient(t, annotated("sub"), annotated("ext-sub-2"))
	err := m.Rollback(ctx, Options{SubscriptionName: "sub", SubscriptionNamespace: "ns"})
	if err == nil || !strings.Contains(err.Error(), "multiple ClusterExtensions ext-sub-2, sub are annotated for Subscription "+subRef) {
		t.Fatalf("Rollback() error = %v, want an ambiguous Subscription lookup", err)
	}

	err = m.Rollback(ctx, Options{
		SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "sub", AcknowledgeInstalled: true,
	})
	if err == nil || strings.Contains(err.Error(), "multiple ClusterExtensions") || !strings.Contains(err.Error(), "ClusterExtension sub") {
		t.Fatalf("Rollback() error = %v, want the ClusterExtension named sub", err)
	}
	err = m.Cleanup(ctx, Options{
		SubscriptionName: "sub", SubscriptionNamespace: "ns", ClusterExtensionName: "sub",
	})
	if err == nil || strings.Contains(err.Error(), "multiple ClusterExtensions") || !strings.Contains(err.Error(), "ClusterExtension sub") {
		t.Fatalf("Cleanup() error = %v, want the ClusterExtension named sub", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: "ext-sub-2"}, &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("selecting sub changed ext-sub-2: %v", err)
	}
}

func TestRollbackAndCleanupRejectSubscriptionWithoutAnnotatedTarget(t *testing.T) {
	ctx := context.Background()
	foreign := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "my-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns-b/my-operator",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	foreignSub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "my-operator", Namespace: "ns-b"}}
	m := migrationTestClient(t, foreign, foreignSub)
	opts := Options{SubscriptionName: "my-operator", SubscriptionNamespace: "ns-a"}
	want := "no ClusterExtension is annotated for Subscription ns-a/my-operator"

	err := m.Rollback(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "ns-b") {
		t.Fatalf("Rollback() error = %v, want unmatched Subscription %s", err, "ns-a/my-operator")
	}
	err = m.Cleanup(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "ns-b") {
		t.Fatalf("Cleanup() error = %v, want unmatched Subscription %s", err, "ns-a/my-operator")
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(foreign), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("unmatched Subscription changed ClusterExtension my-operator: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(foreignSub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("unmatched Subscription changed ns-b/my-operator: %v", err)
	}

	empty := migrationTestClient(t)
	err = empty.Rollback(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "failed to get ClusterExtension") {
		t.Fatalf("Rollback() error = %v, want no target instead of the Subscription name", err)
	}
}

func TestRollbackKeepsRequestedClusterExtensionName(t *testing.T) {
	ctx := context.Background()
	foreign := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "my-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns-b/my-operator",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	m := migrationTestClient(t, foreign)
	err := m.Rollback(ctx, Options{ClusterExtensionName: "my-operator", AcknowledgeInstalled: true})
	if err == nil || strings.Contains(err.Error(), "no ClusterExtension is annotated") || !strings.Contains(err.Error(), `source namespace "ns-b" must exist`) {
		t.Fatalf("Rollback() error = %v, want the named ClusterExtension", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(foreign), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("exact ClusterExtension name changed my-operator: %v", err)
	}
}

func TestRollbackAndCleanupRejectExplicitNameFromAnotherNamespace(t *testing.T) {
	ctx := context.Background()
	foreign := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "unrelated-ce",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns-b/other",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	foreignSub := &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns-b"}}
	m := migrationTestClient(t, foreign, foreignSub)
	opts := Options{
		SubscriptionName: "my-operator", SubscriptionNamespace: "ns-a", ClusterExtensionName: "unrelated-ce",
	}
	want := "ClusterExtension unrelated-ce is not annotated for Subscription ns-a/my-operator"

	err := m.Rollback(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "ns-b") {
		t.Fatalf("Rollback() error = %v, want annotation mismatch", err)
	}
	err = m.Cleanup(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "ns-b") {
		t.Fatalf("Cleanup() error = %v, want annotation mismatch", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(foreign), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("foreign ClusterExtension changed: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(foreignSub), &operatorsv1alpha1.Subscription{}); err != nil {
		t.Fatalf("foreign Subscription changed: %v", err)
	}

	owned := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "unrelated-ce",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns-a/my-operator",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	ownedClient := migrationTestClient(t, owned)
	err = ownedClient.Rollback(ctx, Options{
		SubscriptionName: "my-operator", SubscriptionNamespace: "ns-a",
		ClusterExtensionName: "unrelated-ce", AcknowledgeInstalled: true,
	})
	if err == nil || strings.Contains(err.Error(), "not annotated") || !strings.Contains(err.Error(), `source namespace "ns-a" must exist`) {
		t.Fatalf("Rollback() error = %v, want the named ClusterExtension for this Subscription", err)
	}
}

func TestRollbackRejectsExplicitNameOwnedByAnotherSubscription(t *testing.T) {
	ctx := context.Background()
	other := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "3scale-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "ns-b/other",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	m := migrationTestClient(t, other)
	err := m.Rollback(ctx, Options{
		SubscriptionName:      "redis-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "3scale-operator",
		AcknowledgeInstalled:  true,
	})
	if err == nil || strings.Contains(err.Error(), "ns-b") || !strings.Contains(err.Error(), "no ClusterExtension annotated for Subscription openshift-operators/redis-operator matches 3scale-operator") {
		t.Fatalf("Rollback() error = %v, want no match for the requested name", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(other), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("unmatched explicit name changed the other ClusterExtension: %v", err)
	}
}

func TestRollbackResolvesExplicitInvalidTarget(t *testing.T) {
	ctx := context.Background()
	for _, ceName := range []string{"ext-3scale-operator", "ext-3scale-operator-2"} {
		t.Run(ceName, func(t *testing.T) {
			ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
				Name: ceName,
				Annotations: map[string]string{
					MigratedFromSubscriptionAnnotation:    "openshift-operators/redis-operator",
					MigrationSubscriptionBackupAnnotation: `{"name":"redis","source":"community-operators","sourceNamespace":"openshift-marketplace"}`,
				},
			}}
			cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: ceName + "-1"}}
			m := migrationTestClient(t, ce, cos)

			err := m.Rollback(ctx, Options{
				SubscriptionName:      "redis-operator",
				SubscriptionNamespace: "openshift-operators",
				ClusterExtensionName:  "3scale-operator",
				AcknowledgeInstalled:  true,
			})
			if err == nil {
				t.Fatal("expected rollback to fail on missing source namespace, got nil")
			}
			if strings.Contains(err.Error(), "failed to get ClusterExtension 3scale-operator") {
				t.Fatalf("Rollback used the invalid requested name: %v", err)
			}
			if !strings.Contains(err.Error(), `source namespace "openshift-operators" must exist`) {
				t.Fatalf("expected source namespace error, got: %v", err)
			}
			if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
				t.Fatalf("Rollback deleted ClusterExtension before source namespace preflight: %v", err)
			}
		})
	}
}

func TestRollbackIgnoresUnrelatedAnnotatedCE(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "redis-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "openshift-operators/redis-operator",
			MigrationSubscriptionBackupAnnotation: `{"name":"redis","source":"community-operators","sourceNamespace":"openshift-marketplace"}`,
		},
	}}
	m := migrationTestClient(t, ce)

	err := m.Rollback(ctx, Options{
		SubscriptionName:      "redis-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "3scale-operator",
		AcknowledgeInstalled:  true,
	})
	if err == nil || !strings.Contains(err.Error(), "no ClusterExtension annotated for Subscription openshift-operators/redis-operator matches 3scale-operator") {
		t.Fatalf("Rollback() error = %v, want no annotated match for the requested name", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("Rollback deleted the unrelated ClusterExtension: %v", err)
	}
}

func TestRollbackKeepsExplicitValidTarget(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-3scale-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation: "openshift-operators/redis-operator",
		},
	}}
	m := migrationTestClient(t, ce)

	err := m.Rollback(ctx, Options{
		SubscriptionName:      "redis-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "my-redis",
		AcknowledgeInstalled:  true,
	})
	if err == nil || !strings.Contains(err.Error(), "failed to get ClusterExtension my-redis") {
		t.Fatalf("Rollback() error = %v, want the explicit valid name", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("Rollback deleted the annotated ClusterExtension: %v", err)
	}
}

func TestCleanupResolvesExplicitInvalidTarget(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "ext-3scale-operator",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation: "openshift-operators/redis-operator",
		},
	}}
	m := migrationTestClient(t, ce)

	err := m.Cleanup(ctx, Options{
		SubscriptionName:      "redis-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "3scale-operator",
	})
	if err == nil {
		t.Fatal("expected cleanup to fail on missing catalog package, got nil")
	}
	if strings.Contains(err.Error(), "failed to get ClusterExtension 3scale-operator") {
		t.Fatalf("Cleanup used the invalid requested name: %v", err)
	}
	if !strings.Contains(err.Error(), "ext-3scale-operator") {
		t.Fatalf("expected error referencing ext-3scale-operator, got: %v", err)
	}
}

func TestRollbackRejectsMissingSourceNamespaceWithoutMutation(t *testing.T) {
	ctx := context.Background()
	ce := &ocv1.ClusterExtension{ObjectMeta: metav1.ObjectMeta{
		Name: "sub",
		Annotations: map[string]string{
			MigratedFromSubscriptionAnnotation:    "deleted-source/sub",
			MigrationSubscriptionBackupAnnotation: `{"name":"widgets","source":"catalog","sourceNamespace":"olm"}`,
		},
	}}
	cos := &ocv1.ClusterObjectSet{ObjectMeta: metav1.ObjectMeta{Name: "sub-1"}}
	m := migrationTestClient(t, ce, cos)
	if err := m.Rollback(ctx, Options{ClusterExtensionName: "sub", AcknowledgeInstalled: true}); err == nil || !strings.Contains(err.Error(), "source namespace \"deleted-source\" must exist") {
		t.Fatalf("Rollback() error = %v, want missing source namespace error", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(ce), &ocv1.ClusterExtension{}); err != nil {
		t.Fatalf("rollback deleted ClusterExtension before source namespace preflight: %v", err)
	}
	if err := m.Client.Get(ctx, client.ObjectKeyFromObject(cos), &ocv1.ClusterObjectSet{}); err != nil {
		t.Fatalf("rollback deleted ClusterObjectSet before source namespace preflight: %v", err)
	}
}

// TestPrepareDefersCOSAPIValidation leaves schema and create validation to dry-run.
func TestPrepareDefersCOSAPIValidation(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprintf("unestablished CRD present=%t", present), func(t *testing.T) {
			m := migrationTestClient(t, establishedClusterObjectDeploymentCRD())
			if present {
				if err := m.Client.Create(t.Context(), &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: clusterObjectSetCRDName}}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := m.PrepareClusterObjectSet(t.Context(), Options{ClusterExtensionName: "example", SystemNamespace: "controller"})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
