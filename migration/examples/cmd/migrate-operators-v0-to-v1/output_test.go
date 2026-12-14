package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/operator-framework/library-olm/migration/pkg/clioutput"
	"github.com/operator-framework/library-olm/migration/pkg/migration"
)

type recordingFormatter struct {
	records []outputRecord
}

func (*recordingFormatter) Structured() bool { return true }

func (f *recordingFormatter) WriteRecord(_ io.Writer, record outputRecord) error {
	f.records = append(f.records, record)
	return nil
}

type failingProgressFormatter struct {
	first, later error
	writes       int
	records      []outputRecord
}

func (*failingProgressFormatter) Structured() bool { return true }

func (f *failingProgressFormatter) WriteRecord(_ io.Writer, record outputRecord) error {
	if record.Type == "progress" {
		f.writes++
		if f.writes == 1 {
			return f.first
		}
		return f.later
	}
	f.records = append(f.records, record)
	return nil
}

func TestOperatorProgressRetainsFirstStructuredWriteFailure(t *testing.T) {
	first := errors.New("first progress write failed")
	formatter := &failingProgressFormatter{first: first, later: errors.New("later progress write failed")}
	oldMode, oldFormats := outputMode, outputFormats
	outputFormats = clioutput.NewRegistry()
	outputFormats.Register("failing", formatter)
	outputMode = "failing"
	t.Cleanup(func() {
		outputMode, outputFormats = oldMode, oldFormats
		startProgress()
		clearProgress()
	})

	startProgress()
	progress := progressFuncFor("convert", "operators/widget")
	progress(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressStarted})
	progress(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressCompleted})
	clearProgress()
	if err := progressError(); !errors.Is(err, first) {
		t.Fatalf("progress error = %v, want first write failure", err)
	}
}

func TestOperatorProgressReportsTextWriteFailure(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	oldStdout, oldMode := os.Stdout, outputMode
	os.Stdout, outputMode = writer, clioutput.Text
	t.Cleanup(func() {
		os.Stdout, outputMode = oldStdout, oldMode
		_ = writer.Close()
		startProgress()
		clearProgress()
	})

	startProgress()
	progressFuncFor("convert", "operators/widget")(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressStarted, Message: "starting"})
	clearProgress()
	if err := progressError(); err == nil || !strings.Contains(err.Error(), "write operator progress") {
		t.Fatalf("text progress write error = %v", err)
	}
}

func TestOutputFormatterRegistration(t *testing.T) {
	formatter := &recordingFormatter{}
	oldMode := outputMode
	oldFormats := outputFormats
	outputFormats = clioutput.NewRegistry()
	outputFormats.Register("test", formatter)
	outputMode = "test"
	t.Cleanup(func() {
		outputMode = oldMode
		outputFormats = oldFormats
	})

	if err := outputFormats.Validate(outputMode); err != nil || !structuredOutput() {
		t.Fatalf("registered format was not selected: %v", err)
	}
	progressFuncFor("convert", "operators/widget")(migration.ProgressEvent{
		Step: migration.ProgressStepProfile, Status: migration.ProgressStarted, Message: "Profiling operator",
	})
	if err := writeOutputRecord(outputRecord{Type: "result", Command: "convert", Target: "operators/widget"}); err != nil {
		t.Fatal(err)
	}
	if len(formatter.records) != 2 || formatter.records[0].Type != "progress" || formatter.records[1].Type != "result" {
		t.Fatalf("registered formatter received %#v", formatter.records)
	}

	outputMode = "unsupported"
	if err := outputFormats.Validate(outputMode); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("invalid format validation = %v", err)
	}
	if structuredOutput() {
		t.Fatal("invalid output mode should use plain-text error reporting")
	}
}

func TestCommandOutputUsesSelectedFormatter(t *testing.T) {
	formatter := &recordingFormatter{}
	oldMode := outputMode
	oldFormats := outputFormats
	outputFormats = clioutput.NewRegistry()
	outputFormats.Register("test", formatter)
	outputMode = "test"
	t.Cleanup(func() {
		outputMode = oldMode
		outputFormats = oldFormats
	})

	output := selectedCommandOutput()
	result := migration.OperatorScanResult{SubscriptionNamespace: "operators", SubscriptionName: "widget", Status: migration.OperatorStatusEligible}
	if err := output.scanResults("check", []migration.OperatorScanResult{result}); err != nil {
		t.Fatal(err)
	}
	if err := output.checkResult("check", "operators/widget", result); err != nil {
		t.Fatal(err)
	}
	if err := output.noTargets("convert", "No eligible operators to migrate"); err != nil {
		t.Fatal(err)
	}
	if err := output.batchResult("convert", "operators/widget", errors.New("migration failed")); err != nil {
		t.Fatal(err)
	}
	if err := output.singleResult("rollback", "widget", nil); err != nil {
		t.Fatal(err)
	}
	if err := output.dryRunDone("operators/widget"); err != nil {
		t.Fatal(err)
	}

	records := formatter.records
	if len(records) != 6 {
		t.Fatalf("got %d records, want 6: %#v", len(records), records)
	}
	if records[0].Type != "scan" || records[0].Command != "check" || records[1].Type != "check" || records[1].Target != "operators/widget" {
		t.Errorf("scan/check records = %#v", records[:2])
	}
	if records[2].Type != "result" || records[2].Message != "No eligible operators to migrate" {
		t.Errorf("no-targets record = %#v", records[2])
	}
	if records[3].Status != migration.ProgressFailed || records[3].Error != "migration failed" {
		t.Errorf("failed batch record = %#v", records[3])
	}
	if records[4].Command != "rollback" || records[4].Status != migration.ProgressCompleted || records[5].Command != "convert" || records[5].Status != migration.ProgressCompleted {
		t.Errorf("completion records = %#v", records[4:])
	}
}

func TestStructuredDryRunChecksPreservesWarnings(t *testing.T) {
	formatter := &recordingFormatter{}
	oldMode, oldFormats := outputMode, outputFormats
	outputFormats = clioutput.NewRegistry()
	outputFormats.Register("test", formatter)
	outputMode = "test"
	t.Cleanup(func() {
		outputMode, outputFormats = oldMode, oldFormats
	})

	result := migration.OperatorScanResult{
		SubscriptionNamespace: "operators", SubscriptionName: "widget",
		Status: migration.OperatorStatusEligible, Warnings: []string{"other depends on widget"},
	}
	if err := selectedCommandOutput().dryRunChecks("operators/widget", result); err != nil {
		t.Fatal(err)
	}
	if len(formatter.records) != 1 || formatter.records[0].Type != "check" || formatter.records[0].Command != "convert" {
		t.Fatalf("dry-run check records = %#v", formatter.records)
	}
	data, ok := formatter.records[0].Data.(scanResultRecord)
	if !ok || len(data.Warnings) != 1 || data.Warnings[0] != "other depends on widget" {
		t.Fatalf("dry-run check lost warnings: %#v", formatter.records[0].Data)
	}
}

func TestProgressFuncRendersStructuredEvents(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writer
	t.Cleanup(func() {
		os.Stdout = originalStdout
		_ = reader.Close()
		_ = writer.Close()
		progressRunning = false
		progressMsg = ""
	})

	startProgress()
	progressFunc(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressStarted, Message: "Profiling operator"})
	progressFunc(migration.ProgressEvent{Step: migration.ProgressStepCatalog, Status: migration.ProgressWaiting, Message: "Querying catalog"})
	progressFunc(migration.ProgressEvent{Step: migration.ProgressStepBackup, Status: migration.ProgressWarning, Message: "Backup failed", Err: errors.New("disk full")})
	progressFunc(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressCompleted})
	clearProgress()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Profiling operator", "Querying catalog", "Backup failed: disk full", "profile complete"} {
		if !strings.Contains(string(output), want) {
			t.Errorf("progress output missing %q: %q", want, output)
		}
	}
}

func TestProgressFuncJSONLines(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout, originalMode := os.Stdout, outputMode
	os.Stdout, outputMode = writer, "jsonl"
	t.Cleanup(func() {
		os.Stdout, outputMode = originalStdout, originalMode
		_ = reader.Close()
		_ = writer.Close()
		progressRunning = false
		progressMsg = ""
	})

	startProgress()
	progressFuncFor("convert", "operators/widget")(migration.ProgressEvent{Step: migration.ProgressStepProfile, Status: migration.ProgressStarted, Message: "Profiling operator"})
	progressFunc(migration.ProgressEvent{Step: migration.ProgressStepBackup, Status: migration.ProgressWarning, Message: "Backup failed", Err: errors.New("disk full")})
	clearProgress()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d JSON lines, want 2: %q", len(lines), output)
	}
	var started, warning outputRecord
	if err := json.Unmarshal([]byte(lines[0]), &started); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &warning); err != nil {
		t.Fatal(err)
	}
	if started.Type != "progress" || started.Command != "convert" || started.Target != "operators/widget" || started.Step != migration.ProgressStepProfile || started.Status != migration.ProgressStarted {
		t.Errorf("unexpected start record: %#v", started)
	}
	if warning.Status != migration.ProgressWarning || warning.Error != "disk full" || warning.Message != "Backup failed" {
		t.Errorf("unexpected warning record: %#v", warning)
	}
}

func TestScanResultDataKeepsStructuredDiagnostics(t *testing.T) {
	data := scanResultData(migration.OperatorScanResult{
		SubscriptionNamespace: "operators", SubscriptionName: "widget", Status: migration.OperatorStatusIneligible,
		Checks: []migration.CheckResult{{Name: "api", Passed: false, Message: "missing"}}, Error: errors.New("lookup failed"),
	})
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"namespace":"operators"`, `"checks":[{"name":"api","passed":false,"message":"missing"}]`, `"error":"lookup failed"`} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("scan JSON missing %s: %s", want, encoded)
		}
	}
}

func TestConvertDoneNamesCreatedClusterExtension(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout, oldMode := os.Stdout, outputMode
	os.Stdout, outputMode = writer, clioutput.Text
	t.Cleanup(func() {
		os.Stdout, outputMode = oldStdout, oldMode
		_ = reader.Close()
		_ = writer.Close()
	})

	if err := selectedCommandOutput().convertDone("openshift-operators/3scale-community-operator", "ext-3scale-community-operator"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	text := string(output)
	for _, want := range []string{
		"openshift-operators/3scale-community-operator is now managed by OLMv1 as ClusterExtension ext-3scale-community-operator",
		"migrate-operators-v0-to-v1 rollback ext-3scale-community-operator --acknowledge-installed",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("completion output %q missing %q", text, want)
		}
	}
}

func TestConvertDoneJSONNamesCreatedClusterExtension(t *testing.T) {
	formatter := &recordingFormatter{}
	oldMode, oldFormats := outputMode, outputFormats
	outputFormats = clioutput.NewRegistry()
	outputFormats.Register("test", formatter)
	outputMode = "test"
	t.Cleanup(func() {
		outputMode, outputFormats = oldMode, oldFormats
	})

	if err := selectedCommandOutput().convertDone("openshift-operators/3scale-community-operator", "ext-3scale-community-operator"); err != nil {
		t.Fatal(err)
	}
	if len(formatter.records) != 1 {
		t.Fatalf("records = %#v", formatter.records)
	}
	data, ok := formatter.records[0].Data.(convertResultData)
	if !ok || data.ClusterExtension != "ext-3scale-community-operator" || formatter.records[0].Target != "openshift-operators/3scale-community-operator" {
		t.Fatalf("convert result = %#v", formatter.records[0])
	}
}
