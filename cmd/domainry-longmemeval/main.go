package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/domainry/domainry-agent/internal/memoryeval"
)

func main() {
	input := flag.String("input", "", "path to the official longmemeval_s_cleaned.json dataset")
	output := flag.String("output", "", "optional path for the JSON report; stdout when omitted")
	datasetSHA256 := flag.String("dataset-sha256", memoryeval.LongMemEvalOfficialSHA256, "required SHA-256 for the benchmark dataset; empty disables pinning")
	semanticCache := flag.String("semantic-cache", "", "optional cache produced by cmd/domainry-longmemeval/scripts/longmemeval_semantic_cache.py")
	split := flag.String("split", "all", "evaluation split: all, development, or holdout")
	modes := flag.String("modes", "", "optional comma-separated mode allowlist")
	semanticWeight := flag.Float64("semantic-weight", 0.5, "semantic contribution for the hybrid semantic mode")
	limit := flag.Int("limit", 0, "optional number of non-abstention cases; zero runs the full dataset")
	topK := flag.Int("top-k", 10, "maximum memory items selected by the production memory budget")
	includeCases := flag.Bool("include-cases", false, "include per-case retrieval evidence in the JSON report")
	evidenceOutput := flag.String("evidence-output", "", "optional path for content-addressed immutable evidence")
	formalRelease := flag.Bool("formal-release", false, "enforce full Development/Holdout release-evidence requirements")
	flag.Parse()
	options := longMemEvalCLIOptions{
		Input: *input, Output: *output, EvidenceOutput: *evidenceOutput, DatasetSHA256: *datasetSHA256,
		SemanticCache: *semanticCache, Split: *split, Limit: *limit, IncludeCases: *includeCases, FormalRelease: *formalRelease,
	}
	if err := options.Validate(); err != nil {
		fatal(err)
	}
	var requestedModes []string
	if strings.TrimSpace(*modes) != "" {
		requestedModes = strings.Split(*modes, ",")
	}
	report, err := memoryeval.RunLongMemEval(context.Background(), memoryeval.LongMemEvalConfig{InputPath: *input, ExpectedSHA256: *datasetSHA256, SemanticCache: *semanticCache, Split: *split, Modes: requestedModes, SemanticWeight: *semanticWeight, Limit: *limit, TopK: *topK, IncludeCases: *includeCases})
	if err != nil {
		fatal(err)
	}
	var evidence *memoryeval.LongMemEvalEvidence
	if *evidenceOutput != "" || *formalRelease {
		built, buildErr := memoryeval.NewLongMemEvalEvidenceEvaluator().Build(report, *formalRelease)
		if buildErr != nil {
			fatal(buildErr)
		}
		evidence = &built
	}
	if err = writeJSON(*output, report); err != nil {
		fatal(err)
	}
	if evidence != nil {
		if err = writeJSON(*evidenceOutput, evidence); err != nil {
			fatal(err)
		}
	}
}

type longMemEvalCLIOptions struct {
	Input, Output, EvidenceOutput, DatasetSHA256, SemanticCache, Split string
	Limit                                                              int
	IncludeCases, FormalRelease                                        bool
}

func (options longMemEvalCLIOptions) Validate() error {
	if strings.TrimSpace(options.Input) == "" {
		return fmt.Errorf("-input is required")
	}
	if options.Output != "" && options.Output == options.EvidenceOutput {
		return fmt.Errorf("report and evidence outputs must be different files")
	}
	if !options.FormalRelease {
		return nil
	}
	if options.Split != "development" && options.Split != "holdout" {
		return fmt.Errorf("formal LongMemEval requires -split development or holdout")
	}
	if strings.TrimSpace(options.Output) == "" || strings.TrimSpace(options.EvidenceOutput) == "" {
		return fmt.Errorf("formal LongMemEval requires -output and -evidence-output")
	}
	if strings.TrimSpace(options.DatasetSHA256) == "" || strings.TrimSpace(options.SemanticCache) == "" {
		return fmt.Errorf("formal LongMemEval requires a pinned dataset hash and semantic cache")
	}
	if options.Limit != 0 || !options.IncludeCases {
		return fmt.Errorf("formal LongMemEval requires the full split and -include-cases")
	}
	return nil
}

func writeJSON(path string, value any) (returnErr error) {
	destination := os.Stdout
	if path != "" {
		file, err := os.Create(path)
		if err != nil {
			return fmt.Errorf("create JSON output %s: %w", path, err)
		}
		destination = file
		defer func() {
			if closeErr := file.Close(); closeErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close JSON output %s: %w", path, closeErr))
			}
		}()
	}
	encoder := json.NewEncoder(destination)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode JSON output: %w", err)
	}
	return nil
}

func fatal(err error) {
	log.Print(err)
	os.Exit(2)
}
