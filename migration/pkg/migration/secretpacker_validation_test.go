package migration

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	ocv1ac "github.com/operator-framework/operator-controller/applyconfigurations/api/v1"
)

// largeConfigMap builds an inline ConfigMap with configurable payload size.
func largeConfigMap(name, payload string) *ocv1ac.ClusterObjectSetObjectApplyConfiguration {
	object := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": name},
		"data":     map[string]interface{}{"payload": payload},
	}}
	return ocv1ac.ClusterObjectSetObject().WithType(ocv1.ObjectTypeInlineManifest).WithInlineManifest(object)
}

func TestSecretPackerSplitsLargeBundleAcrossSecrets(t *testing.T) {
	payload := strings.Repeat("x", 350*1024)
	phase := ocv1ac.ClusterObjectSetPhase().WithObjects(
		largeConfigMap("first", payload),
		largeConfigMap("second", payload),
		largeConfigMap("third", payload),
	)
	result, err := (&secretPacker{RevisionName: "revision", OwnerName: "extension", SystemNamespace: "operator-system"}).pack([]*ocv1ac.ClusterObjectSetPhaseApplyConfiguration{phase})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Secrets) != 2 || len(result.Refs) != 3 {
		t.Fatalf("packed %d Secrets and %d refs, want 2 and 3", len(result.Secrets), len(result.Refs))
	}
	if result.Refs[[2]int{0, 0}].Name != result.Refs[[2]int{0, 1}].Name || result.Refs[[2]int{0, 1}].Name == result.Refs[[2]int{0, 2}].Name {
		t.Fatalf("large bundle was not split at the size limit: %#v", result.Refs)
	}
	for _, secret := range result.Secrets {
		if secret.Namespace != "operator-system" || secret.Labels[LabelRevisionName] != "revision" || secret.Labels[LabelOwnerName] != "extension" || secret.Immutable == nil || !*secret.Immutable {
			t.Errorf("incorrect packed Secret metadata: %#v", secret.ObjectMeta)
		}
		size := 0
		for _, data := range secret.Data {
			size += len(data)
		}
		if size > maxSecretDataSize {
			t.Errorf("Secret %s has %d data bytes, over %d-byte limit", secret.Name, size, maxSecretDataSize)
		}
	}
}

func TestSecretNameFitsDNSLabel(t *testing.T) {
	short := (&secretPacker{RevisionName: "example"}).secretNameFromData(map[string][]byte{"k": []byte("v")})
	if len(short) != len("example")+1+16 || !strings.HasPrefix(short, "example-") {
		t.Fatalf("short secret name = %q", short)
	}
	revision := strings.Repeat("a", 52)
	long := (&secretPacker{RevisionName: revision}).secretNameFromData(map[string][]byte{"k": []byte("v")})
	if long != revision+short[len("example"):] {
		t.Fatalf("long secret name = %q", long)
	}
}

// TestSecretPackerCompressesOversizedObject checks compression preserves a manifest that exceeds the uncompressed size limit.
func TestSecretPackerCompressesOversizedObject(t *testing.T) {
	payload := strings.Repeat("x", gzipThreshold+1)
	phase := ocv1ac.ClusterObjectSetPhase().WithObjects(largeConfigMap("large", payload))
	result, err := (&secretPacker{RevisionName: "revision", OwnerName: "extension", SystemNamespace: "operator-system"}).pack([]*ocv1ac.ClusterObjectSetPhaseApplyConfiguration{phase})
	if err != nil || len(result.Secrets) != 1 {
		t.Fatalf("packing compressible object: %#v, %v", result, err)
	}
	ref := result.Refs[[2]int{0, 0}]
	packed := result.Secrets[0].Data[ref.Key]
	if !bytes.HasPrefix(packed, []byte{0x1f, 0x8b}) {
		t.Fatalf("large object was not gzip-compressed: %d bytes", len(packed))
	}
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	var restored unstructured.Unstructured
	if err := json.Unmarshal(decoded, &restored); err != nil {
		t.Fatal(err)
	}
	data, found, err := unstructured.NestedString(restored.Object, "data", "payload")
	if err != nil || !found || data != payload {
		t.Fatalf("restored payload length = %d, found = %t, error = %v", len(data), found, err)
	}
}

// TestSecretPackerUsesObjectType verifies discriminator dispatch preserves existing references and rejects malformed inline entries.
func TestSecretPackerUsesObjectType(t *testing.T) {
	for _, kind := range []string{"inline", "reference", "missing type", "missing manifest", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			object := largeConfigMap("config", "payload")
			switch kind {
			case "reference":
				object.WithType(ocv1.ObjectTypeSecretReference).WithSecretRef(ocv1ac.SecretSourceRef().WithName("stored").WithNamespace("controller").WithKey("manifest"))
				object.InlineManifest = nil
			case "missing type":
				object.Type = nil
			case "missing manifest":
				object.InlineManifest = nil
			case "unknown":
				object.WithType(ocv1.ObjectType("Unknown"))
			}
			phases := []*ocv1ac.ClusterObjectSetPhaseApplyConfiguration{ocv1ac.ClusterObjectSetPhase().WithObjects(object)}
			before, err := json.Marshal(phases)
			if err != nil {
				t.Fatal(err)
			}
			packed, err := (&secretPacker{RevisionName: "example", OwnerName: "example", SystemNamespace: "controller"}).pack(phases)
			if kind != "inline" && kind != "reference" {
				if err == nil {
					t.Fatal("accepted malformed union")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (len(packed.Refs) > 0) != (kind == "inline") {
				t.Fatalf("wrong union member packed: %+v", packed)
			}
			if kind == "reference" {
				after, marshalErr := json.Marshal(phases)
				if marshalErr != nil || string(before) != string(after) || len(packed.Secrets) != 0 {
					t.Fatalf("existing reference was changed or repacked: phases=%s secrets=%d error=%v", after, len(packed.Secrets), marshalErr)
				}
			}
		})
	}
}
