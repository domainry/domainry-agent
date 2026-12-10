package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/domainry/domainry-agent/internal/architecturemetrics"
)

func main() {
	root := flag.String("root", ".", "module root containing go.mod")
	output := flag.String("output", "", "new path for the machine-readable report; stdout when omitted")
	flag.Parse()
	if flag.NArg() != 0 {
		fatal(fmt.Errorf("architecture report does not accept positional arguments"))
	}
	report, err := architecturemetrics.Build(*root)
	if err != nil {
		fatal(err)
	}
	if err = writeReport(*output, report); err != nil {
		fatal(err)
	}
}

func writeReport(path string, report architecturemetrics.Report) (returnErr error) {
	destination := io.Writer(os.Stdout)
	var file *os.File
	if strings.TrimSpace(path) != "" {
		var err error
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("create architecture report %s: %w", path, err)
		}
		destination = file
		defer func() {
			if closeErr := file.Close(); closeErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close architecture report %s: %w", path, closeErr))
			}
		}()
	}
	encoder := json.NewEncoder(destination)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("encode architecture report: %w", err)
	}
	return nil
}

func fatal(err error) {
	log.Print(err)
	os.Exit(2)
}
