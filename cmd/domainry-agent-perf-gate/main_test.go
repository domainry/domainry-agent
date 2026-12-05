package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/perfgate"
)

func TestCompareRequiresStrictInputsAndSameRunner(t *testing.T) {
	directory := t.TempDir()
	profile := filepath.Join(directory, "profile.json")
	baseline := filepath.Join(directory, "baseline.txt")
	candidate := filepath.Join(directory, "candidate.txt")
	writeTestFile(t, profile, `{"version":1,"name":"fixed","thresholds":[{"pattern":"^BenchmarkX$","minimum_samples":2,"max_ns_per_op_ratio":1.1,"max_bytes_per_op_ratio":1.1,"max_allocs_per_op_ratio":1.1}]}`)
	writeTestFile(t, baseline, benchmarkText("fixed", 100))
	writeTestFile(t, candidate, benchmarkText("fixed", 105))
	report, err := compare(profile, baseline, candidate, strings.Repeat("a", 40), strings.Repeat("b", 40))
	if err != nil || !report.Passed {
		t.Fatalf("report=%+v err=%v", report, err)
	}

	writeTestFile(t, candidate, benchmarkText("other", 105))
	if _, err = compare(profile, baseline, candidate, strings.Repeat("a", 40), strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "same runner") {
		t.Fatalf("runner error=%v", err)
	}

	writeTestFile(t, profile, `{"version":1,"name":"fixed","unknown":true,"thresholds":[]}`)
	if _, err = compare(profile, baseline, candidate, strings.Repeat("a", 40), strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("strict JSON error=%v", err)
	}
	if _, err = compare(profile, baseline, candidate, "main", strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "source identities") {
		t.Fatalf("source identity error=%v", err)
	}
	if _, err = compare(profile, baseline, candidate, strings.Repeat("b", 40), strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "must be different") {
		t.Fatalf("same source error=%v", err)
	}
}

func TestWriteReportDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	if err := writeReport(path, perfgate.Report{Version: 1, Profile: "fixed", Passed: true}); err != nil {
		t.Fatal(err)
	}
	if err := writeReport(path, perfgate.Report{Version: 1, Profile: "fixed", Passed: true}); err == nil {
		t.Fatal("performance report overwrite was accepted")
	}
}

func writeTestFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func benchmarkText(cpu string, ns int) string {
	line := fmt.Sprintf("BenchmarkX-8 5 %d ns/op 100 B/op 10 allocs/op\n", ns)
	return "goos: linux\ngoarch: arm64\ncpu: " + cpu + "\n" + line + line
}
