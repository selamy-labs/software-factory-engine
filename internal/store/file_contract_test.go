package store

import "testing"

func TestFileContract(t *testing.T) {
	RunContractTests(t, func() Store {
		s, err := NewFile(t.TempDir(), 8<<20)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}
