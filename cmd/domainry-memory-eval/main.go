package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/domainry/domainry-agent/internal/memoryeval"
)

func main() {
	input := flag.String("input", "", "path to a MemoryBench JSON file")
	evidenceOutput := flag.String("evidence-output", "", "new path for immutable model-bound Memory evidence")
	flag.Parse()
	result, err := buildMemoryEvidence(*input, *evidenceOutput)
	if err != nil {
		fatal(err)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(result); err != nil {
		fatal(err)
	}
	if !result.Report.Passed {
		os.Exit(1)
	}
}

type memoryEvidenceResult struct {
	Evidence memoryeval.Evidence `json:"evidence"`
	Report   memoryeval.Report   `json:"report"`
}

func buildMemoryEvidence(input, output string) (memoryEvidenceResult, error) {
	if strings.TrimSpace(input) == "" || strings.TrimSpace(output) == "" {
		return memoryEvidenceResult{}, fmt.Errorf("-input and -evidence-output are required")
	}
	raw, err := os.ReadFile(input)
	if err != nil {
		return memoryEvidenceResult{}, fmt.Errorf("read Memory benchmark %s: %w", input, err)
	}
	var benchmark memoryeval.Benchmark
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&benchmark); err != nil {
		return memoryEvidenceResult{}, fmt.Errorf("decode Memory benchmark %s: %w", input, err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("Memory benchmark contains multiple JSON values")
		}
		return memoryEvidenceResult{}, fmt.Errorf("decode Memory benchmark %s: %w", input, err)
	}
	evidence, report, err := memoryeval.NewEvaluator().Build(benchmark)
	if err != nil {
		return memoryEvidenceResult{}, fmt.Errorf("build Memory evidence: %w", err)
	}
	if err = writeMemoryEvidenceFile(output, evidence); err != nil {
		return memoryEvidenceResult{}, err
	}
	return memoryEvidenceResult{Evidence: evidence, Report: report}, nil
}

func writeMemoryEvidenceFile(path string, evidence memoryeval.Evidence) (returnErr error) {
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Memory evidence: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create immutable Memory evidence %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Memory evidence %s: %w", path, closeErr))
		}
	}()
	if _, err = io.Copy(file, bytes.NewReader(append(raw, '\n'))); err != nil {
		return fmt.Errorf("write Memory evidence %s: %w", path, err)
	}
	return nil
}

func fatal(err error) {
	log.Print(err)
	os.Exit(2)
}
