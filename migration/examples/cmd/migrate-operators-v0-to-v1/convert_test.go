package main

import (
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/operator-framework/library-olm/migration/pkg/migration"
)

func TestPreviewBatchTargetRemembersPlannedNames(t *testing.T) {
	var reserved []string
	var seen [][]string
	preview := func(opts migration.Options) (string, error) {
		seen = append(seen, append([]string(nil), opts.ReservedTargetNames...))
		if len(seen) == 1 {
			return "foobar", nil
		}
		return "foobar-2", nil
	}
	if err := previewBatchTarget(&reserved, migration.Options{SubscriptionName: "foo.bar"}, preview); err != nil {
		t.Fatal(err)
	}
	if err := previewBatchTarget(&reserved, migration.Options{SubscriptionName: "fo.obar"}, preview); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || len(seen[0]) != 0 || !reflect.DeepEqual(seen[1], []string{"foobar"}) {
		t.Fatalf("reserved names seen by previews = %#v", seen)
	}
	if !reflect.DeepEqual(reserved, []string{"foobar", "foobar-2"}) {
		t.Fatalf("remembered names = %#v", reserved)
	}
	if err := previewBatchTarget(&reserved, migration.Options{}, func(migration.Options) (string, error) {
		return "ignored", errors.New("preview failed")
	}); err == nil || len(reserved) != 2 {
		t.Fatalf("failed preview err = %v, remembered = %#v", err, reserved)
	}
}

// TestDryRunPreviewSortsResourceKinds verifies stable kind ordering across repeated previews.
func TestDryRunPreviewSortsResourceKinds(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writer
	type readResult struct {
		output []byte
		err    error
	}
	readDone := make(chan readResult, 1)
	go func() {
		output, readErr := io.ReadAll(reader)
		readDone <- readResult{output: output, err: readErr}
	}()
	t.Cleanup(func() {
		os.Stdout = originalStdout
		_ = reader.Close()
		_ = writer.Close()
	})

	kinds := []string{"Secret", "ConfigMap", "Service", "Deployment", "Role"}
	objects := make([]unstructured.Unstructured, 0, len(kinds))
	for _, kind := range kinds {
		obj := unstructured.Unstructured{}
		obj.SetKind(kind)
		objects = append(objects, obj)
	}
	opts := migration.Options{SubscriptionName: "widget", SubscriptionNamespace: "operators", ClusterExtensionName: "widget"}
	info := &migration.MigrationInfo{PackageName: "widget", Version: "1.0.0", CollectedObjects: objects}
	for range 5 {
		if err := printDryRunPreview(opts, opts, info); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = originalStdout
	result := <-readDone
	if result.err != nil {
		t.Fatal(result.err)
	}
	for _, preview := range strings.Split(string(result.output), "Resources that would be created:")[1:] {
		protection := strings.Index(preview, "Template CollisionProtection:")
		extension := strings.Index(preview, "ClusterExtension that would be created:")
		if protection < 0 || extension <= protection || strings.Count(preview, "CollisionProtection:") != 1 {
			t.Fatalf("collision protection must appear only with the COD template: %s", preview)
		}
	}
	sections := strings.Split(string(result.output), "Resources that would be placed into its template and controller-created COS revisions:")
	if len(sections) != 6 {
		t.Fatalf("got %d preview sections, want 5", len(sections)-1)
	}
	for i, section := range sections[1:] {
		section = strings.SplitN(section, "ClusterExtension that would be created:", 2)[0]
		previous := -1
		for _, kind := range []string{"ConfigMap", "Deployment", "Role", "Secret", "Service"} {
			position := strings.Index(section, kind+":")
			if position < 0 || position <= previous {
				t.Fatalf("preview %d has unsorted resource kinds: %s", i+1, section)
			}
			previous = position
		}
	}
}

func TestDryRunPreviewUsesPreparedClusterExtensionName(t *testing.T) {
	opts := migration.Options{
		SubscriptionName:      "3scale-community-operator",
		SubscriptionNamespace: "openshift-operators",
		ClusterExtensionName:  "3scale-community-operator",
		InstallNamespace:      "openshift-operators",
	}
	info := &migration.MigrationInfo{
		PackageName:          "3scale-community-operator",
		Version:              "0.12.0",
		BundleName:           "3scale-community-operator.v0.12.0",
		ClusterExtensionName: "ext-3scale-community-operator",
		SystemNamespace:      "controller",
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writer
	type readResult struct {
		output []byte
		err    error
	}
	readDone := make(chan readResult, 1)
	go func() {
		output, readErr := io.ReadAll(reader)
		readDone <- readResult{output: output, err: readErr}
	}()
	t.Cleanup(func() {
		os.Stdout = originalStdout
		_ = reader.Close()
		_ = writer.Close()
	})
	if err := printDryRunPreview(opts, opts, info); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = originalStdout
	result := <-readDone
	if result.err != nil {
		t.Fatal(result.err)
	}
	preview := string(result.output)
	if !strings.Contains(preview, "ext-3scale-community-operator") {
		t.Fatalf("dry-run preview missing the sanitized ClusterObjectDeployment name:\n%s", preview)
	}
	ceSection := strings.SplitN(preview, "ClusterExtension that would be created:", 2)
	if len(ceSection) != 2 {
		t.Fatalf("dry-run preview missing ClusterExtension section:\n%s", preview)
	}
	var nameLine string
	for _, line := range strings.Split(ceSection[1], "\n") {
		if strings.Contains(line, "Name:") {
			nameLine = line
			break
		}
	}
	if fields := strings.Fields(nameLine); len(fields) == 0 || fields[len(fields)-1] != "ext-3scale-community-operator" {
		t.Fatalf("ClusterExtension name line = %q, want sanitized name", nameLine)
	}

	record := dryRunRecord(opts, opts, info)
	data, ok := record.Data.(dryRunData)
	if !ok || data.ClusterExtension != "ext-3scale-community-operator" || data.ClusterObjectDeployment != "ext-3scale-community-operator" {
		t.Fatalf("dry-run record = %#v", record.Data)
	}
}

func TestDryRunCleanupPlan(t *testing.T) {
	opts := migration.Options{
		SubscriptionName:      "widget-operator",
		SubscriptionNamespace: "operators",
		DeleteOperatorGroup:   true,
	}
	info := &migration.MigrationInfo{
		PackageName: "widgets",
		BundleName:  "widgets.v1.2.3",
	}

	plan := strings.Join(dryRunCleanupPlan(opts, opts, info), "\n")
	for _, expected := range []string{
		"Delete Subscription operators/widget-operator with orphan propagation",
		"Delete ClusterServiceVersion operators/widgets.v1.2.3 with orphan propagation",
		"Delete Operator CR widgets.operators",
		"Delete OperatorCondition operators/widgets.v1.2.3 if present",
		"Delete copied ClusterServiceVersions derived from widgets.v1.2.3 if present",
		"Retain InstallPlan resources",
		"Delete OperatorGroup(s) only when no Subscriptions remain",
	} {
		if !strings.Contains(plan, expected) {
			t.Errorf("dry-run cleanup plan does not include %q:\n%s", expected, plan)
		}
	}

	opts.DeleteOperatorGroup = false
	plan = strings.Join(dryRunCleanupPlan(opts, opts, info), "\n")
	if !strings.Contains(plan, "Retain OperatorGroup(s); --delete-operatorgroup was not specified.") {
		t.Fatalf("dry-run cleanup plan does not describe the default OperatorGroup behavior:\n%s", plan)
	}
}

func TestDryRunCleanupPlanNamespaceChange(t *testing.T) {
	opts := migration.Options{
		SubscriptionName:      "widget-operator",
		SubscriptionNamespace: "operators",
		InstallNamespace:      "widget-system",
	}
	info := &migration.MigrationInfo{PackageName: "widgets", BundleName: "widgets.v1.2.3"}
	plan := strings.Join(dryRunCleanupPlan(opts, opts, info), "\n")
	for _, expected := range []string{
		"Create or update install namespace widget-system with PSA/SCC labels copied from operators.",
		"Move collected namespaced operator resources from operators to widget-system and delete their source copies after ClusterExtension installation.",
		"Retain source namespace operators; --acknowledge-namespace-delete was not specified.",
	} {
		if !strings.Contains(plan, expected) {
			t.Fatalf("dry-run cleanup plan missing %q:\n%s", expected, plan)
		}
	}

	opts.AcknowledgeNamespaceDelete = true
	plan = strings.Join(dryRunCleanupPlan(opts, opts, info), "\n")
	if !strings.Contains(plan, "Delete source namespace operators after migration (--acknowledge-namespace-delete); this also removes any remaining InstallPlans and OperatorGroups.") {
		t.Fatalf("dry-run cleanup plan does not disclose source deletion:\n%s", plan)
	}
	if strings.Contains(plan, "Retain InstallPlan resources") || strings.Contains(plan, "Retain OperatorGroup(s)") {
		t.Fatalf("dry-run cleanup plan incorrectly retains resources removed with the source namespace:\n%s", plan)
	}
}

func TestDryRunCleanupPlanSystemManagedNamespace(t *testing.T) {
	opts := migration.Options{
		SubscriptionName:              "widget-operator",
		SubscriptionNamespace:         "operators",
		SystemManagedInstallNamespace: true,
	}
	resourceOpts := opts
	resourceOpts.InstallNamespace = "widgets-system"
	info := &migration.MigrationInfo{PackageName: "widgets", BundleName: "widgets.v1.2.3"}
	plan := strings.Join(dryRunCleanupPlan(opts, resourceOpts, info), "\n")
	for _, expected := range []string{
		"Prepare install namespace widgets-system from bundle metadata for the migration COS; ClusterExtension.spec.namespace is omitted and OLMv1 manages the namespace.",
		"Move collected namespaced operator resources from operators to widgets-system and delete their source copies after ClusterExtension installation.",
		"Retain source namespace operators; --acknowledge-namespace-delete was not specified.",
	} {
		if !strings.Contains(plan, expected) {
			t.Fatalf("dry-run system-managed cleanup plan missing %q:\n%s", expected, plan)
		}
	}
}
