package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// staticFile writes a minimal static linux/amd64 ELF header and returns its path.
func staticFile(t *testing.T) string {
	t.Helper()
	header := elf.Header64{
		Ident:   [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:    uint16(elf.ET_EXEC),
		Machine: uint16(elf.EM_X86_64),
		Version: uint32(elf.EV_CURRENT),
		Ehsize:  64,
	}
	var out bytes.Buffer
	if err := binary.Write(&out, binary.LittleEndian, header); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "static")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun(t *testing.T) {
	// Arrange
	static := staticFile(t)
	text := filepath.Join(t.TempDir(), "text")
	if err := os.WriteFile(text, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		paths []string
		code  int
		want  string
	}{
		{"static binaries pass", []string{static, static}, 0, ""},
		{"nothing to check", nil, 1, "no binaries"},
		{"missing file", []string{filepath.Join(t.TempDir(), "absent")}, 1, "no such file"},
		{"a later file is refused", []string{static, text}, 1, "not an ELF file"},
	}

	for _, c := range cases {
		// Act
		var stderr bytes.Buffer
		code := run(c.paths, &stderr)

		// Assert
		if code != c.code || !strings.Contains(stderr.String(), c.want) {
			t.Fatalf("%s: code %d, stderr %q", c.name, code, stderr.String())
		}
	}
}
