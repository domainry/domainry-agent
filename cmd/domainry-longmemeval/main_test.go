package main

import (
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/memoryeval"
)

func TestLongMemEvalCLIFormalReleaseRequirements(t *testing.T) {
	valid := longMemEvalCLIOptions{
		Input: "dataset.json", Output: "report.json", EvidenceOutput: "evidence.json",
		DatasetSHA256: memoryeval.LongMemEvalOfficialSHA256, SemanticCache: "semantic.json",
		Split: "holdout", IncludeCases: true, FormalRelease: true,
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, contains string
		mutate         func(*longMemEvalCLIOptions)
	}{
		{"all split", "development or holdout", func(value *longMemEvalCLIOptions) { value.Split = "all" }},
		{"no evidence", "-output and -evidence-output", func(value *longMemEvalCLIOptions) { value.EvidenceOutput = "" }},
		{"no semantic cache", "pinned dataset hash and semantic cache", func(value *longMemEvalCLIOptions) { value.SemanticCache = "" }},
		{"limited", "full split", func(value *longMemEvalCLIOptions) { value.Limit = 1 }},
		{"summary only", "full split", func(value *longMemEvalCLIOptions) { value.IncludeCases = false }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := valid
			test.mutate(&options)
			if err := options.Validate(); err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}
