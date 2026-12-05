package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/domainry/domainry-agent/internal/perfgate"
)

func main() {
	profilePath := flag.String("profile", "", "path to the immutable fixed-runner performance profile")
	baselinePath := flag.String("baseline", "", "path to repeated baseline go benchmark output")
	candidatePath := flag.String("candidate", "", "path to repeated candidate go benchmark output")
	baselineSource := flag.String("baseline-source", "", "40- or 64-character source identity that produced the baseline")
	candidateSource := flag.String("candidate-source", "", "40- or 64-character source identity that produced the candidate")
	outputPath := flag.String("output", "", "new path for the machine-readable gate report; stdout when omitted")
	flag.Parse()
	if flag.NArg() != 0 {
		fatal(fmt.Errorf("performance gate does not accept positional arguments"))
	}
	report, err := compare(*profilePath, *baselinePath, *candidatePath, *baselineSource, *candidateSource)
	if err != nil {
		fatal(err)
	}
	if err = writeReport(*outputPath, report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

func compare(profilePath, baselinePath, candidatePath, baselineSource, candidateSource string) (perfgate.Report, error) {
	for name, value := range map[string]string{"profile": profilePath, "baseline": baselinePath, "candidate": candidatePath} {
		if strings.TrimSpace(value) == "" {
			return perfgate.Report{}, fmt.Errorf("-%s is required", name)
		}
	}
	if !validSourceIdentity(baselineSource) || !validSourceIdentity(candidateSource) {
		return perfgate.Report{}, fmt.Errorf("baseline and candidate source identities must be 40- or 64-character lowercase hexadecimal digests")
	}
	if baselineSource == candidateSource {
		return perfgate.Report{}, fmt.Errorf("baseline and candidate source identities must be different")
	}
	var profile perfgate.Profile
	if err := decodeStrictJSON(profilePath, &profile); err != nil {
		return perfgate.Report{}, fmt.Errorf("decode performance profile: %w", err)
	}
	gate, err := perfgate.NewGate(profile)
	if err != nil {
		return perfgate.Report{}, err
	}
	baseline, baselineDigest, err := parseBenchmarkFile(baselinePath)
	if err != nil {
		return perfgate.Report{}, fmt.Errorf("parse baseline benchmarks: %w", err)
	}
	candidate, candidateDigest, err := parseBenchmarkFile(candidatePath)
	if err != nil {
		return perfgate.Report{}, fmt.Errorf("parse candidate benchmarks: %w", err)
	}
	report, err := gate.Compare(baseline, candidate)
	if err != nil {
		return perfgate.Report{}, err
	}
	report.BaselineSource = baselineSource
	report.CandidateSource = candidateSource
	report.BaselineInputSHA256 = baselineDigest
	report.CandidateInputSHA256 = candidateDigest
	return report, nil
}

func parseBenchmarkFile(path string) (_ perfgate.BenchmarkSet, digest string, returnErr error) {
	file, err := os.Open(path)
	if err != nil {
		return perfgate.BenchmarkSet{}, "", fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	hasher := sha256.New()
	result, err := (perfgate.Parser{}).Parse(io.TeeReader(file, hasher))
	if err != nil {
		return perfgate.BenchmarkSet{}, "", err
	}
	return result, hex.EncodeToString(hasher.Sum(nil)), nil
}

func validSourceIdentity(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' && character < 'a' || character > 'f' {
			return false
		}
	}
	return true
}

func decodeStrictJSON(path string, target any) (returnErr error) {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(target); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode %s: multiple JSON values", path)
		}
		return fmt.Errorf("finish decoding %s: %w", path, err)
	}
	return nil
}

func writeReport(path string, report perfgate.Report) (returnErr error) {
	destination := io.Writer(os.Stdout)
	var file *os.File
	if strings.TrimSpace(path) != "" {
		var err error
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("create performance gate report %s: %w", path, err)
		}
		destination = file
		defer func() {
			if closeErr := file.Close(); closeErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close performance gate report %s: %w", path, closeErr))
			}
		}()
	}
	encoder := json.NewEncoder(destination)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("encode performance gate report: %w", err)
	}
	return nil
}

func fatal(err error) {
	log.Print(err)
	os.Exit(2)
}
