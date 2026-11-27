package meta

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// V8: an owner of any project, an empty one included, cannot be deleted.
func TestDeleteOwnerOfProject(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "owners.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTeam(ctx, "t", "Ops"); err != nil {
		t.Fatal(err)
	}
	mine, err := db.CreateProject(ctx, domain.UserOwner("u"), "Empty", domain.VisInherit, "")
	if err != nil {
		t.Fatal(err)
	}
	ours, err := db.CreateProject(ctx, domain.TeamOwner("t"), "Shared", domain.VisInherit, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteUser(ctx, "u"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete user owning an empty project: %v", err)
	}
	if err := db.DeleteTeam(ctx, "t"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete team owning a project: %v", err)
	}
	for _, p := range []domain.Node{mine, ours} {
		if _, err := db.BeginDelete(ctx, p.ID, false); err != nil {
			t.Fatal(err)
		}
		if err := db.DeleteContainers(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DeleteUser(ctx, "u"); err != nil {
		t.Fatalf("delete user with no projects: %v", err)
	}
	if err := db.DeleteTeam(ctx, "t"); err != nil {
		t.Fatalf("delete team with no projects: %v", err)
	}
}
