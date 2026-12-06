package agenteval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestP95DurationGateRequiresRatioAndPracticalExcess(t *testing.T) {
	tests := []struct {
		name             string
		baselineMillis   int64
		domainryMillis   int64
		wantPassed       bool
		wantFailurePiece string
	}{
		{name: "large ratio below practical excess", baselineMillis: 100, domainryMillis: 150, wantPassed: true},
		{name: "practical excess below ratio", baselineMillis: 1000, domainryMillis: 1200, wantPassed: true},
		{name: "ratio and practical excess", baselineMillis: 100, domainryMillis: 201, wantFailurePiece: "excess 101 ms exceeds 100 ms"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			suite := passingSuite()
			for caseIndex := range suite.Cases {
				for runIndex := range suite.Cases[caseIndex].Runs {
					switch suite.Cases[caseIndex].Runs[runIndex].Arm {
					case ArmBaseline:
						suite.Cases[caseIndex].Runs[runIndex].DurationMillis = test.baselineMillis
					case ArmDomainry:
						suite.Cases[caseIndex].Runs[runIndex].DurationMillis = test.domainryMillis
					}
				}
			}
			report, err := Evaluate(suite)
			if err != nil {
				t.Fatal(err)
			}
			if report.Passed != test.wantPassed {
				t.Fatalf("passed=%t failures=%v", report.Passed, report.Failures)
			}
			if test.wantFailurePiece != "" {
				joined := strings.Join(report.Failures, "\n")
				if !strings.Contains(joined, "p95 duration") || strings.Contains(joined, "p99 duration") || !strings.Contains(joined, test.wantFailurePiece) {
					t.Fatalf("failures=%v", report.Failures)
				}
			}
		})
	}
}

func TestP99DurationGateRequiresEnoughSamplesAndUsesItsOwnThreshold(t *testing.T) {
	gates := DefaultGates()
	observation := modelPhysicalGateObservation{
		p95DurationRatio: 1, p99DurationRatio: 2,
		baselineP95DurationMillis: 100, domainryP95DurationMillis: 100,
		baselineP99DurationMillis: 100, domainryP99DurationMillis: 250,
		baselineDurationSamples: minimumP99DurationSamples - 1,
		domainryDurationSamples: minimumP99DurationSamples - 1,
	}
	if joined := strings.Join(observation.failures(gates), "\n"); strings.Contains(joined, "p99 duration") {
		t.Fatalf("P99 gate used an unestimable sample: %s", joined)
	}
	observation.baselineDurationSamples = minimumP99DurationSamples
	observation.domainryDurationSamples = minimumP99DurationSamples
	if joined := strings.Join(observation.failures(gates), "\n"); !strings.Contains(joined, "p99 duration ratio 2.0000 exceeds 1.2500") {
		t.Fatalf("P99 gate did not evaluate an eligible sample: %s", joined)
	}
	gates.MaxP99DurationRatio = 2.5
	if joined := strings.Join(observation.failures(gates), "\n"); strings.Contains(joined, "p99 duration") {
		t.Fatalf("P99 gate reused the P95 threshold: %s", joined)
	}
}

func TestRepeatedP95DurationGateFailsClosedUntilSampleFloor(t *testing.T) {
	gates := DefaultGates()
	observation := modelPhysicalGateObservation{
		p95DurationRatio: 1, p99DurationRatio: 1,
		baselineP95DurationMillis: 100, domainryP95DurationMillis: 100,
		baselineP99DurationMillis: 100, domainryP99DurationMillis: 100,
		baselineDurationSamples: minimumP95DurationSamples - 1,
		domainryDurationSamples: minimumP95DurationSamples - 1,
		requireP95Samples:       true,
	}
	joined := strings.Join(observation.failures(gates), "\n")
	if !strings.Contains(joined, "P95 duration gate has 99 baseline and 99 domainry samples; requires at least 100 per arm") {
		t.Fatalf("undersized repeated P95 sample passed: %s", joined)
	}
	observation.baselineDurationSamples = minimumP95DurationSamples
	observation.domainryDurationSamples = minimumP95DurationSamples
	if joined = strings.Join(observation.failures(gates), "\n"); strings.Contains(joined, "requires at least") {
		t.Fatalf("eligible repeated P95 sample was rejected: %s", joined)
	}
}

func TestP95DurationGateRejectsNegativePracticalExcess(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MaxP95DurationExcessMillis = -1
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "maxima") {
		t.Fatalf("err=%v", err)
	}
}

func TestP99DurationGateRejectsStatisticallyInsufficientMinimum(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MinP99DurationSamples = minimumP99DurationSamples - 1
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "P99 duration gate requires at least 100 samples per arm") {
		t.Fatalf("err=%v", err)
	}
}

func TestP95DurationGateRejectsStatisticallyInsufficientMinimum(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MinP95DurationSamples = minimumP95DurationSamples - 1
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "P95 duration gate requires at least 100 samples per arm") {
		t.Fatalf("err=%v", err)
	}
}

func TestP95DurationGatePreservesFrozenSuiteHashWhenPracticalExcessIsAbsent(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MaxP95DurationExcessMillis = 0
	raw, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("max_p95_duration_excess_millis")) {
		t.Fatalf("legacy suite unexpectedly encoded the new gate: %s", raw)
	}
	report, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	if report.SuiteSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("suite hash changed: got=%s want=%s", report.SuiteSHA256, hex.EncodeToString(digest[:]))
	}
}
