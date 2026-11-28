package deploy

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
)

// CheckStaticExecutable reads ELF headers and refuses anything but a static
// linux/amd64 executable: the distroless bases have no libc or dynamic loader,
// so a dynamic binary would only fail when the deployed image starts.
func CheckStaticExecutable(r io.ReaderAt) error {
	f, err := elf.NewFile(r)
	if err != nil {
		return fmt.Errorf("not an ELF file: %w", err)
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 {
		return fmt.Errorf("not amd64: %s %s", f.Class, f.Machine)
	}
	if f.Type != elf.ET_EXEC {
		return fmt.Errorf("not a fixed executable: %s", f.Type)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP || p.Type == elf.PT_DYNAMIC {
			return errors.New("dynamically linked: has " + p.Type.String())
		}
	}
	return nil
}
