package credentials_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
)

func TestTenantsContract(t *testing.T) {
	// Arrange
	want := credentials.TenantTrailers{Keys: []string{"Factory-Item", "Factory-Attempt"}, CoAuthoredBy: "Fixture", CommitAuthorName: "Bot", CommitAuthorEmail: "bot@example.com"}
	dir := t.TempDir()
	policy := `{"owner":"example","publisher_app":"publisher","billing_secret":{"secret":"projects/example-project/secrets/key"},"commit_trailers":["Factory-Item","Factory-Attempt"],"commit_author":{"name":"Bot","email":"bot@example.com"},"co_authored_by":"Fixture","critic_comment_identity":"reviewer","operator_accounts":["reviewer"],"ci_check_name":"ci","ci_app_id":1}`
	if err := os.WriteFile(filepath.Join(dir, "example.json"), []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		port credentials.Tenants
	}{
		{"fake", credentials.FakeTenants{"example": want}},
		{"directory", controller.TenantDir(dir)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			got, err := tc.port.Trailers("example")
			// Assert
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("trailers=%+v err=%v", got, err)
			}
		})
		t.Run(tc.name+" missing", func(t *testing.T) {
			// Act
			_, err := tc.port.Trailers("missing")
			// Assert
			if err == nil {
				t.Fatal("missing owner accepted")
			}
		})
	}
}
