package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	quality "github.com/selamy-labs/software-factory-engine/tools/quality"
)

func write(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunPassesWhenCoverageMeetsFloors(t *testing.T) {
	// Arrange
	lcov := write(t, "r.dat", "SF:a/b.go\nLF:10\nLH:10\nend_of_record\n")
	floors := write(t, "f.json", `{"a": 90}`)

	// Act
	err := run(lcov, floors, "", io.Discard)

	// Assert
	if err != nil {
		t.Fatalf("want pass, got %v", err)
	}
}

func TestRunFailsOnLoweredFloorAndPrintsIt(t *testing.T) {
	// Arrange
	lcov := write(t, "r.dat", "SF:a/b.go\nLF:10\nLH:10\nend_of_record\n")
	floors := write(t, "f.json", `{"a": 80}`)
	base := write(t, "b.json", `{"a": 90}`)
	var out bytes.Buffer

	// Act
	err := run(lcov, floors, base, &out)

	// Assert
	if !errors.Is(err, quality.ErrFloorViolation) || !strings.Contains(out.String(), "decreased") {
		t.Fatalf("want ErrFloorViolation with a printed reason, got %v / %q", err, out.String())
	}
}

func TestRunReportsMissingFiles(t *testing.T) {
	// Arrange
	missing := filepath.Join(t.TempDir(), "nope")
	present := write(t, "r.dat", "")
	floors := write(t, "f.json", `{}`)

	// Act
	errLcov := run(missing, floors, "", io.Discard)
	errFloors := run(present, missing, "", io.Discard)
	errBase := run(present, floors, missing, io.Discard)

	// Assert
	if errLcov == nil || errFloors == nil || errBase == nil {
		t.Fatalf("want errors for missing files, got %v / %v / %v", errLcov, errFloors, errBase)
	}
}

func TestRealMainExitCodes(t *testing.T) {
	// Arrange
	lcov := write(t, "r.dat", "SF:a/b.go\nLF:10\nLH:9\nend_of_record\n")
	floors := write(t, "f.json", `{"a": 95}`)

	// Act
	okCode := realMain([]string{"--lcov", lcov, "--floors", write(t, "ok.json", `{"a": 90}`)}, io.Discard)
	failCode := realMain([]string{"--lcov", lcov, "--floors", floors}, io.Discard)
	usageCode := realMain([]string{"--bogus"}, io.Discard)

	// Assert
	if okCode != 0 || failCode != 1 || usageCode != 2 {
		t.Fatalf("exit codes ok=%d fail=%d usage=%d", okCode, failCode, usageCode)
	}
}
