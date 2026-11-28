package deploy_test

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// elfFile returns a minimal ELF64 header followed by one program header per
// segment type.
func elfFile(t *testing.T, class elf.Class, machine elf.Machine, kind elf.Type, segments ...elf.ProgType) []byte {
	t.Helper()
	header := elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(class), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(kind),
		Machine:   uint16(machine),
		Version:   uint32(elf.EV_CURRENT),
		Phoff:     64,
		Ehsize:    64,
		Phentsize: 56,
		Phnum:     uint16(len(segments)),
	}
	var out bytes.Buffer
	if err := binary.Write(&out, binary.LittleEndian, header); err != nil {
		t.Fatal(err)
	}
	for _, s := range segments {
		if err := binary.Write(&out, binary.LittleEndian, elf.Prog64{Type: uint32(s)}); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

func TestCheckStaticExecutable(t *testing.T) {
	// Arrange
	cases := []struct {
		name string
		file []byte
		want string
	}{
		{"static executable", elfFile(t, elf.ELFCLASS64, elf.EM_X86_64, elf.ET_EXEC, elf.PT_LOAD, elf.PT_NOTE), ""},
		{"has an interpreter", elfFile(t, elf.ELFCLASS64, elf.EM_X86_64, elf.ET_EXEC, elf.PT_INTERP, elf.PT_LOAD), "dynamically linked"},
		{"has a dynamic segment", elfFile(t, elf.ELFCLASS64, elf.EM_X86_64, elf.ET_EXEC, elf.PT_LOAD, elf.PT_DYNAMIC), "dynamically linked"},
		{"position independent", elfFile(t, elf.ELFCLASS64, elf.EM_X86_64, elf.ET_DYN, elf.PT_LOAD), "not a fixed executable"},
		{"wrong machine", elfFile(t, elf.ELFCLASS64, elf.EM_AARCH64, elf.ET_EXEC, elf.PT_LOAD), "not amd64"},
		{"not ELF", []byte("#!/bin/sh\n"), "not an ELF file"},
	}

	for _, c := range cases {
		// Act
		err := deploy.CheckStaticExecutable(bytes.NewReader(c.file))

		// Assert
		if c.want == "" && err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Fatalf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

func TestCheckStaticExecutableRefusesARealDynamicBinary(t *testing.T) {
	// Arrange: the system shell is dynamically linked on the hosts this runs on.
	f, err := os.Open("/bin/sh")
	if err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
	defer f.Close()

	// Act
	err = deploy.CheckStaticExecutable(f)

	// Assert
	if err == nil {
		t.Fatal("/bin/sh accepted as static")
	}
}
