package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/domainry/domainry-agent/internal/architecturemetrics"
)

func TestWriteReportDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	report := architecturemetrics.Report{Version: architecturemetrics.ReportVersion, Module: "example.com/report", SourceSHA256: "digest"}
	if err := writeReport(path, report); err != nil {
		t.Fatal(err)
	}
	if err := writeReport(path, report); err == nil {
		t.Fatal("architecture report overwrite was accepted")
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		t.Fatalf("report bytes=%d err=%v", len(raw), err)
	}
}
