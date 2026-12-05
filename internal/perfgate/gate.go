package perfgate

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const ProfileVersion = 1

var benchmarkCPUSuffix = regexp.MustCompile(`-\d+$`)

// Profile owns the fixed-runner comparison policy. Timing and allocation
// limits are ratios because the baseline and candidate must run on the same
// machine; statement budgets remain absolute because they are deterministic.
type Profile struct {
	Version    int         `json:"version"`
	Name       string      `json:"name"`
	Thresholds []Threshold `json:"thresholds"`
}

type Threshold struct {
	Pattern             string  `json:"pattern"`
	MinimumSamples      int     `json:"minimum_samples"`
	MaxNSPerOpRatio     float64 `json:"max_ns_per_op_ratio"`
	MaxBytesPerOpRatio  float64 `json:"max_bytes_per_op_ratio"`
	MaxAllocsPerOpRatio float64 `json:"max_allocs_per_op_ratio"`
	MaxStatementsPerOp  float64 `json:"max_statements_per_op,omitempty"`
}

func (profile Profile) Validate() error {
	if profile.Version != ProfileVersion || strings.TrimSpace(profile.Name) == "" || len(profile.Thresholds) == 0 {
		return fmt.Errorf("performance gate profile identity is invalid")
	}
	for index, threshold := range profile.Thresholds {
		if strings.TrimSpace(threshold.Pattern) == "" || threshold.MinimumSamples < 2 ||
			threshold.MaxNSPerOpRatio < 1 || threshold.MaxBytesPerOpRatio < 1 || threshold.MaxAllocsPerOpRatio < 1 || threshold.MaxStatementsPerOp < 0 {
			return fmt.Errorf("performance gate threshold %d is invalid", index)
		}
		if _, err := regexp.Compile(threshold.Pattern); err != nil {
			return fmt.Errorf("compile performance gate threshold %d: %w", index, err)
		}
	}
	return nil
}

type RunnerIdentity struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
	CPU    string `json:"cpu"`
}

func (identity RunnerIdentity) Valid() bool {
	return strings.TrimSpace(identity.GOOS) != "" && strings.TrimSpace(identity.GOARCH) != "" && strings.TrimSpace(identity.CPU) != ""
}

type Sample struct {
	Iterations int64              `json:"iterations"`
	Metrics    map[string]float64 `json:"metrics"`
}

type BenchmarkSet struct {
	Runner  RunnerIdentity      `json:"runner"`
	Samples map[string][]Sample `json:"samples"`
}

// Parser reads the stable text protocol emitted by go test -bench. Multiple
// package outputs may be concatenated; every header must describe the same
// physical runner.
type Parser struct{}

func (Parser) Parse(reader io.Reader) (BenchmarkSet, error) {
	if reader == nil {
		return BenchmarkSet{}, fmt.Errorf("performance benchmark input is nil")
	}
	result := BenchmarkSet{Samples: map[string][]Sample{}}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, ":"); ok {
			switch strings.TrimSpace(key) {
			case "goos":
				if err := setIdentityField(&result.Runner.GOOS, value); err != nil {
					return BenchmarkSet{}, fmt.Errorf("benchmark line %d: %w", lineNumber, err)
				}
			case "goarch":
				if err := setIdentityField(&result.Runner.GOARCH, value); err != nil {
					return BenchmarkSet{}, fmt.Errorf("benchmark line %d: %w", lineNumber, err)
				}
			case "cpu":
				if err := setIdentityField(&result.Runner.CPU, value); err != nil {
					return BenchmarkSet{}, fmt.Errorf("benchmark line %d: %w", lineNumber, err)
				}
			}
		}
		if !strings.HasPrefix(line, "Benchmark") {
			continue
		}
		name, sample, err := parseBenchmarkLine(line)
		if err != nil {
			return BenchmarkSet{}, fmt.Errorf("benchmark line %d: %w", lineNumber, err)
		}
		result.Samples[name] = append(result.Samples[name], sample)
	}
	if err := scanner.Err(); err != nil {
		return BenchmarkSet{}, fmt.Errorf("read performance benchmark input: %w", err)
	}
	if !result.Runner.Valid() {
		return BenchmarkSet{}, fmt.Errorf("performance benchmark runner identity is incomplete")
	}
	if len(result.Samples) == 0 {
		return BenchmarkSet{}, fmt.Errorf("performance benchmark input contains no samples")
	}
	return result, nil
}

func setIdentityField(target *string, raw string) error {
	value := strings.TrimSpace(raw)
	if value == "" {
		return fmt.Errorf("performance benchmark runner identity contains an empty field")
	}
	if *target != "" && *target != value {
		return fmt.Errorf("performance benchmark inputs mix runner identities %q and %q", *target, value)
	}
	*target = value
	return nil
}

func parseBenchmarkLine(line string) (string, Sample, error) {
	fields := strings.Fields(line)
	if len(fields) < 4 || len(fields)%2 != 0 {
		return "", Sample{}, fmt.Errorf("performance benchmark sample is malformed")
	}
	name := benchmarkCPUSuffix.ReplaceAllString(fields[0], "")
	iterations, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || iterations < 1 {
		return "", Sample{}, fmt.Errorf("performance benchmark iteration count is invalid")
	}
	sample := Sample{Iterations: iterations, Metrics: make(map[string]float64, (len(fields)-2)/2)}
	for index := 2; index < len(fields); index += 2 {
		value, parseErr := strconv.ParseFloat(fields[index], 64)
		if parseErr != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return "", Sample{}, fmt.Errorf("performance benchmark metric %q is invalid", fields[index+1])
		}
		unit := fields[index+1]
		if _, exists := sample.Metrics[unit]; exists {
			return "", Sample{}, fmt.Errorf("performance benchmark metric %q is duplicated", unit)
		}
		sample.Metrics[unit] = value
	}
	return name, sample, nil
}

type MetricComparison struct {
	Baseline  float64 `json:"baseline"`
	Candidate float64 `json:"candidate"`
	Ratio     float64 `json:"ratio"`
	Limit     float64 `json:"limit"`
	Passed    bool    `json:"passed"`
}

type BenchmarkComparison struct {
	Name             string                      `json:"name"`
	BaselineSamples  int                         `json:"baseline_samples"`
	CandidateSamples int                         `json:"candidate_samples"`
	Metrics          map[string]MetricComparison `json:"metrics"`
	Failures         []string                    `json:"failures,omitempty"`
}

type Report struct {
	Version              int                   `json:"version"`
	Profile              string                `json:"profile"`
	ProfileSHA256        string                `json:"profile_sha256"`
	BaselineSource       string                `json:"baseline_source,omitempty"`
	CandidateSource      string                `json:"candidate_source,omitempty"`
	BaselineInputSHA256  string                `json:"baseline_input_sha256,omitempty"`
	CandidateInputSHA256 string                `json:"candidate_input_sha256,omitempty"`
	Runner               RunnerIdentity        `json:"runner"`
	Passed               bool                  `json:"passed"`
	Comparisons          []BenchmarkComparison `json:"comparisons"`
	Failures             []string              `json:"failures,omitempty"`
}

// Gate compares medians from repeated baseline and candidate samples. It
// rejects different runner identities rather than normalizing unrelated
// machines into a misleading performance result.
type compiledThreshold struct {
	value   Threshold
	pattern *regexp.Regexp
}

type Gate struct {
	profile       Profile
	profileDigest string
	thresholds    []compiledThreshold
}

func NewGate(profile Profile) (*Gate, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	thresholds := make([]compiledThreshold, len(profile.Thresholds))
	for index, threshold := range profile.Thresholds {
		pattern, err := regexp.Compile(threshold.Pattern)
		if err != nil {
			return nil, fmt.Errorf("compile performance gate threshold %d: %w", index, err)
		}
		thresholds[index] = compiledThreshold{value: threshold, pattern: pattern}
	}
	encoded, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("encode performance gate profile: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return &Gate{profile: profile, profileDigest: hex.EncodeToString(digest[:]), thresholds: thresholds}, nil
}

func (gate *Gate) Compare(baseline, candidate BenchmarkSet) (Report, error) {
	if gate == nil {
		return Report{}, fmt.Errorf("performance gate is unavailable")
	}
	if !baseline.Runner.Valid() || !candidate.Runner.Valid() || baseline.Runner != candidate.Runner {
		return Report{}, fmt.Errorf("baseline and candidate benchmarks were not produced by the same runner: baseline=%+v candidate=%+v", baseline.Runner, candidate.Runner)
	}
	report := Report{Version: ProfileVersion, Profile: gate.profile.Name, ProfileSHA256: gate.profileDigest, Runner: baseline.Runner, Passed: true}
	matched := make([]bool, len(gate.thresholds))
	for _, name := range sortedBenchmarkNames(baseline.Samples, candidate.Samples) {
		thresholdIndex, threshold, found, err := matchingThreshold(gate.thresholds, name)
		if err != nil {
			return Report{}, err
		}
		if !found {
			continue
		}
		matched[thresholdIndex] = true
		comparison := compareBenchmark(name, baseline.Samples[name], candidate.Samples[name], threshold)
		if len(comparison.Failures) != 0 {
			report.Passed = false
			report.Failures = append(report.Failures, comparison.Failures...)
		}
		report.Comparisons = append(report.Comparisons, comparison)
	}
	for index, threshold := range gate.thresholds {
		if matched[index] {
			continue
		}
		report.Passed = false
		report.Failures = append(report.Failures, fmt.Sprintf("threshold %q matched no benchmark", threshold.value.Pattern))
	}
	if len(report.Comparisons) == 0 {
		return Report{}, fmt.Errorf("performance gate profile matched no benchmark")
	}
	return report, nil
}

func sortedBenchmarkNames(left, right map[string][]Sample) []string {
	names := make(map[string]struct{}, len(left)+len(right))
	for name := range left {
		names[name] = struct{}{}
	}
	for name := range right {
		names[name] = struct{}{}
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

func matchingThreshold(thresholds []compiledThreshold, name string) (int, Threshold, bool, error) {
	matchIndex := -1
	var matched Threshold
	for index, threshold := range thresholds {
		if !threshold.pattern.MatchString(name) {
			continue
		}
		if matchIndex >= 0 {
			return 0, Threshold{}, false, fmt.Errorf("benchmark %s matches multiple performance thresholds", name)
		}
		matchIndex, matched = index, threshold.value
	}
	return matchIndex, matched, matchIndex >= 0, nil
}

func compareBenchmark(name string, baseline, candidate []Sample, threshold Threshold) BenchmarkComparison {
	comparison := BenchmarkComparison{
		Name: name, BaselineSamples: len(baseline), CandidateSamples: len(candidate), Metrics: map[string]MetricComparison{},
	}
	if len(baseline) < threshold.MinimumSamples || len(candidate) < threshold.MinimumSamples {
		comparison.Failures = append(comparison.Failures, fmt.Sprintf("%s has baseline/candidate samples %d/%d, want at least %d each", name, len(baseline), len(candidate), threshold.MinimumSamples))
		return comparison
	}
	for _, item := range []struct {
		unit  string
		limit float64
	}{
		{unit: "ns/op", limit: threshold.MaxNSPerOpRatio},
		{unit: "B/op", limit: threshold.MaxBytesPerOpRatio},
		{unit: "allocs/op", limit: threshold.MaxAllocsPerOpRatio},
	} {
		metric, err := compareRatioMetric(baseline, candidate, item.unit, item.limit)
		if err != nil {
			comparison.Failures = append(comparison.Failures, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		comparison.Metrics[item.unit] = metric
		if !metric.Passed {
			comparison.Failures = append(comparison.Failures, fmt.Sprintf("%s %s ratio %.4f exceeds %.4f", name, item.unit, metric.Ratio, metric.Limit))
		}
	}
	if threshold.MaxStatementsPerOp > 0 {
		metric, err := compareAbsoluteMetric(baseline, candidate, "statements/op", threshold.MaxStatementsPerOp)
		if err != nil {
			comparison.Failures = append(comparison.Failures, fmt.Sprintf("%s: %v", name, err))
		} else {
			comparison.Metrics["statements/op"] = metric
			if !metric.Passed {
				comparison.Failures = append(comparison.Failures, fmt.Sprintf("%s baseline/candidate statements/op %.4f/%.4f exceeds %.4f", name, metric.Baseline, metric.Candidate, metric.Limit))
			}
		}
	}
	return comparison
}

func compareRatioMetric(baseline, candidate []Sample, unit string, limit float64) (MetricComparison, error) {
	left, err := metricMedian(baseline, unit)
	if err != nil {
		return MetricComparison{}, err
	}
	right, err := metricMedian(candidate, unit)
	if err != nil {
		return MetricComparison{}, err
	}
	ratio := math.MaxFloat64
	if left > 0 {
		ratio = right / left
	} else if right == 0 {
		ratio = 1
	}
	return MetricComparison{Baseline: left, Candidate: right, Ratio: ratio, Limit: limit, Passed: ratio <= limit}, nil
}

func compareAbsoluteMetric(baseline, candidate []Sample, unit string, limit float64) (MetricComparison, error) {
	left, err := metricMaximum(baseline, unit)
	if err != nil {
		return MetricComparison{}, err
	}
	right, err := metricMaximum(candidate, unit)
	if err != nil {
		return MetricComparison{}, err
	}
	ratio := 1.0
	if left > 0 {
		ratio = right / left
	} else if right > 0 {
		ratio = math.MaxFloat64
	}
	return MetricComparison{Baseline: left, Candidate: right, Ratio: ratio, Limit: limit, Passed: left <= limit && right <= limit}, nil
}

func metricMaximum(samples []Sample, unit string) (float64, error) {
	maximum := 0.0
	for index, sample := range samples {
		value, ok := sample.Metrics[unit]
		if !ok {
			return 0, fmt.Errorf("benchmark sample %d has no %s metric", index, unit)
		}
		maximum = max(maximum, value)
	}
	return maximum, nil
}

func metricMedian(samples []Sample, unit string) (float64, error) {
	values := make([]float64, len(samples))
	for index, sample := range samples {
		value, ok := sample.Metrics[unit]
		if !ok {
			return 0, fmt.Errorf("benchmark sample %d has no %s metric", index, unit)
		}
		values[index] = value
	}
	sort.Float64s(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle], nil
	}
	return (values[middle-1] + values[middle]) / 2, nil
}
