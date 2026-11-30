package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

func TestQuotaCommand(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "ada", "ada", httpapi.TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTeam(ctx, "t", "core"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddMember(ctx, "t", "ada"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(httpapi.New(sites.New(db, testDataDB(t), blob.NewMemory()), "admin", "").Handler())
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "ada-token")
	t.Setenv("ARTIFACT_HOST_ADMIN_TOKEN", "admin")

	if code := Main([]string{"quota", "set", "team", "t", "500MiB"}); code != 0 {
		t.Fatalf("quota set exit %d", code)
	}
	out, code := captureStdout(t, func() int { return Main([]string{"quota"}) })
	var got []struct {
		OwnerType string `json:"owner_type"`
		OwnerID   string `json:"owner_id"`
		Limit     *int64 `json:"limit"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("ah quota: exit %d %q %v", code, out, err)
	}
	if len(got) != 2 || got[1].OwnerID != "t" || got[1].Limit == nil || *got[1].Limit != 500<<20 {
		t.Fatalf("ah quota printed %s", out)
	}
	if code := Main([]string{"quota", "set", "team", "t", "default"}); code != 0 {
		t.Fatalf("quota set default exit %d", code)
	}
	qs, err := db.Quotas(ctx, []domain.ProjectOwner{domain.TeamOwner("t")}, nil)
	if err != nil || qs[0].Limit != nil {
		t.Fatalf("after set default: %+v %v", qs, err)
	}
	for _, args := range [][]string{{"quota", "set", "team", "t", "1GB"}, {"quota", "set", "group", "t", "1"}, {"quota", "extra"}} {
		if code := Main(args); code != 2 {
			t.Errorf("%v exit %d, want 2", args, code)
		}
	}
	t.Setenv("ARTIFACT_HOST_ADMIN_TOKEN", "ada-token")
	if code := Main([]string{"quota", "set", "user", "ada", "1"}); code != 1 {
		t.Fatalf("quota set with a user token exit %d, want 1", code)
	}
}
