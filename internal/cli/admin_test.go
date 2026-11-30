package cli

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

func TestAdminBackfillSizes(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(httpapi.New(sites.New(db, testDataDB(t), blob.NewMemory()), "admin", "").Handler())
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_ADMIN_TOKEN", "admin")
	if code := Main([]string{"admin", "backfill-sizes"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	t.Setenv("ARTIFACT_HOST_ADMIN_TOKEN", "wrong")
	if code := Main([]string{"admin", "backfill-sizes"}); code == 0 {
		t.Fatal("wrong admin token exited 0")
	}
	if code := Main([]string{"admin", "nope"}); code != 2 {
		t.Fatalf("unknown admin command exit %d", code)
	}
}
