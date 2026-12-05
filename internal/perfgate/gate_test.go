package perfgate

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestGateComparesRepeatedSamplesOnSameRunner(t *testing.T) {
	baseline := parseFixture(t, benchmarkFixture(100, 1000, 10, 6))
	candidate := parseFixture(t, benchmarkFixture(110, 1040, 10, 6))
	gate, err := NewGate(Profile{Version: ProfileVersion, Name: "fixed", Thresholds: []Threshold{{
		Pattern: `^BenchmarkCommit/effects_010$`, MinimumSamples: 3,
		MaxNSPerOpRatio: 1.2, MaxBytesPerOpRatio: 1.1, MaxAllocsPerOpRatio: 1.1, MaxStatementsPerOp: 6,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	report, err := gate.Compare(baseline, candidate)
	if err != nil || !report.Passed || len(report.Comparisons) != 1 || report.Comparisons[0].Metrics["ns/op"].Ratio != 1.1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestGateFailsClosedOnRegressionMissingSamplesAndStatementAmplification(t *testing.T) {
	profile := Profile{Version: ProfileVersion, Name: "fixed", Thresholds: []Threshold{{
		Pattern: `^BenchmarkCommit/effects_010$`, MinimumSamples: 3,
		MaxNSPerOpRatio: 1.1, MaxBytesPerOpRatio: 1.1, MaxAllocsPerOpRatio: 1.1, MaxStatementsPerOp: 6,
	}}}
	gate, err := NewGate(profile)
	if err != nil {
		t.Fatal(err)
	}
	for name, candidate := range map[string]string{
		"latency":    benchmarkFixture(120, 1000, 10, 6),
		"statements": benchmarkFixture(100, 1000, 10, 7),
		"samples":    singleBenchmarkFixture(100, 1000, 10, 6),
	} {
		t.Run(name, func(t *testing.T) {
			report, compareErr := gate.Compare(parseFixture(t, benchmarkFixture(100, 1000, 10, 6)), parseFixture(t, candidate))
			if compareErr != nil || report.Passed || len(report.Failures) == 0 {
				t.Fatalf("report=%+v err=%v", report, compareErr)
			}
		})
	}
	candidate := parseFixture(t, benchmarkFixture(100, 1000, 10, 6))
	candidate.Samples["BenchmarkCommit/effects_010"][0].Metrics["statements/op"] = 7
	report, compareErr := gate.Compare(parseFixture(t, benchmarkFixture(100, 1000, 10, 6)), candidate)
	if compareErr != nil || report.Passed || len(report.Failures) == 0 {
		t.Fatalf("single statement amplification report=%+v err=%v", report, compareErr)
	}
}

func TestGateZeroBaselineRegressionProducesFiniteFailureReport(t *testing.T) {
	baseline := parseFixture(t, benchmarkFixture(100, 0, 0, 6))
	candidate := parseFixture(t, benchmarkFixture(100, 1, 1, 6))
	gate, err := NewGate(Profile{Version: ProfileVersion, Name: "fixed", Thresholds: []Threshold{{
		Pattern: `^BenchmarkCommit/effects_010$`, MinimumSamples: 3,
		MaxNSPerOpRatio: 1.1, MaxBytesPerOpRatio: 1.1, MaxAllocsPerOpRatio: 1.1, MaxStatementsPerOp: 6,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	report, err := gate.Compare(baseline, candidate)
	if err != nil || report.Passed || math.IsInf(report.Comparisons[0].Metrics["B/op"].Ratio, 0) {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if _, err = json.Marshal(report); err != nil {
		t.Fatalf("encode zero-baseline failure report: %v", err)
	}
}

func TestGateRejectsMixedRunnerAndAmbiguousThresholds(t *testing.T) {
	baseline := parseFixture(t, benchmarkFixture(100, 1000, 10, 6))
	candidate := parseFixture(t, strings.ReplaceAll(benchmarkFixture(100, 1000, 10, 6), "cpu: fixed-cpu", "cpu: other-cpu"))
	gate, err := NewGate(Profile{Version: ProfileVersion, Name: "fixed", Thresholds: []Threshold{{
		Pattern: `^BenchmarkCommit`, MinimumSamples: 3, MaxNSPerOpRatio: 1, MaxBytesPerOpRatio: 1, MaxAllocsPerOpRatio: 1,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = gate.Compare(baseline, candidate); err == nil || !strings.Contains(err.Error(), "same runner") {
		t.Fatalf("mixed runner error=%v", err)
	}

	gate, err = NewGate(Profile{Version: ProfileVersion, Name: "fixed", Thresholds: []Threshold{
		{Pattern: `^BenchmarkCommit`, MinimumSamples: 3, MaxNSPerOpRatio: 1, MaxBytesPerOpRatio: 1, MaxAllocsPerOpRatio: 1},
		{Pattern: `effects_010$`, MinimumSamples: 3, MaxNSPerOpRatio: 1, MaxBytesPerOpRatio: 1, MaxAllocsPerOpRatio: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = gate.Compare(baseline, baseline); err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("ambiguous threshold error=%v", err)
	}
}

func TestParserRejectsMalformedOrConflictingInput(t *testing.T) {
	for name, input := range map[string]string{
		"empty":       "",
		"identity":    "goos: linux\ngoarch: arm64\nBenchmarkX-8 1 1 ns/op 1 B/op 1 allocs/op\n",
		"conflicting": "goos: linux\ngoarch: arm64\ncpu: one\ncpu: two\nBenchmarkX-8 1 1 ns/op 1 B/op 1 allocs/op\n",
		"metric":      "goos: linux\ngoarch: arm64\ncpu: one\nBenchmarkX-8 1 bad ns/op 1 B/op 1 allocs/op\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := (Parser{}).Parse(strings.NewReader(input)); err == nil {
				t.Fatal("expected parser error")
			}
		})
	}
}

func parseFixture(t *testing.T, input string) BenchmarkSet {
	t.Helper()
	result, err := (Parser{}).Parse(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func benchmarkFixture(ns, bytes, allocs, statements int) string {
	line := "BenchmarkCommit/effects_010-8 5 " + integer(ns) + " ns/op " + integer(bytes) + " B/op " + integer(allocs) + " allocs/op " + integer(statements) + " statements/op\n"
	return "goos: linux\ngoarch: arm64\ncpu: fixed-cpu\n" + line + line + line
}

func singleBenchmarkFixture(ns, bytes, allocs, statements int) string {
	return "goos: linux\ngoarch: arm64\ncpu: fixed-cpu\nBenchmarkCommit/effects_010-8 5 " + integer(ns) + " ns/op " + integer(bytes) + " B/op " + integer(allocs) + " allocs/op " + integer(statements) + " statements/op\n"
}

func integer(value int) string { return strconv.Itoa(value) }
