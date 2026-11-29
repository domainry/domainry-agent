package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteNewJSONCreatesImmutableOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "suite.json")
	want := map[string]any{"suite": "v01", "cases": float64(7)}
	if err := writeNewJSON(path, want); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["suite"] != want["suite"] || got["cases"] != want["cases"] {
		t.Fatalf("got=%v", got)
	}
	if err = writeNewJSON(path, map[string]any{"suite": "overwritten"}); err == nil {
		t.Fatal("immutable output was overwritten")
	}
	rawAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAfter) != string(raw) {
		t.Fatal("immutable output changed after rejected overwrite")
	}
}
