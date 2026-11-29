package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func main() {
	input := flag.String("input", "", "path to a Domainry Agent Eval suite JSON file")
	flag.Parse()
	if *input == "" {
		fatal(fmt.Errorf("-input is required"))
	}
	raw, err := os.ReadFile(*input)
	if err != nil {
		fatal(err)
	}
	var suite agenteval.Suite
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&suite); err != nil {
		fatal(err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("input contains multiple JSON values")
		}
		fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		fatal(err)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

func fatal(err error) {
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(2)
}
