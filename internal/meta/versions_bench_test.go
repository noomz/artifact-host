package meta

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// BenchmarkPublishBookkeeping times the database work a 200-file publish adds:
// insert the uploading row with its inventory, then commit it.
func BenchmarkPublishBookkeeping(b *testing.B) {
	db, err := Open(b.TempDir() + "/bench.db")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		b.Fatal(err)
	}
	if err := db.InsertSite(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisPublic}); err != nil {
		b.Fatal(err)
	}
	files := make([]domain.VersionFile, 200)
	for i := range files {
		files[i] = domain.VersionFile{Path: fmt.Sprintf("f%d.txt", i), Size: 4096, ContentType: "text/plain; charset=utf-8"}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := time.Now()
		ver := domain.VersionID(fmt.Sprintf("v%d", i))
		if err := db.BeginVersion(ctx, "s", ver, files, now.Add(time.Minute), now); err != nil {
			b.Fatal(err)
		}
		if err := db.CommitVersion(ctx, "s", ver, Commit{Visibility: domain.VisPublic}, now); err != nil {
			b.Fatal(err)
		}
	}
}
