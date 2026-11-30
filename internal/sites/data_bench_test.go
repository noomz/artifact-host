package sites

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// BenchmarkPutDoc10k measures a CAS replace through the Host on a site with
// 10,000 docs, with a quota set so every put reads the owner's usage. Both
// DB files live on disk, so each commit pays its sync.
func BenchmarkPutDoc10k(b *testing.B) {
	db, err := meta.Open(b.TempDir() + "/artifact-host.db")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "ada", []byte("h")); err != nil {
		b.Fatal(err)
	}
	h := New(db, testDataDB(b), blob.NewMemory())
	ada := domain.Principal{User: "u"}
	site := dataSite(b, h, ada)
	limit := int64(1 << 30)
	if _, err := h.SetQuota(ctx, domain.Principal{Admin: true}, domain.UserOwner("u"), &limit); err != nil {
		b.Fatal(err)
	}
	if q, err := h.dataQuota(ctx, domain.UserOwner("u")); err != nil || q == nil {
		b.Fatalf("quota not enforced (%v), so puts would skip the usage reads", err)
	}
	body := docBody(b, `{"text":"a line of transcript","at":12345}`)
	revs := make([]domain.Rev, domain.MaxDocs)
	ids := make([]domain.DocID, domain.MaxDocs)
	for i := range domain.MaxDocs {
		ids[i] = mustParse(domain.ParseDocID(fmt.Sprintf("d%05d", i)))
		w, err := h.PutDoc(ctx, site, notes, ids[i], domain.ExpectAbsent(), body)
		if err != nil {
			b.Fatal(err)
		}
		revs[i] = w.Rev
	}
	lat := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for n := range b.N {
		i := n % domain.MaxDocs
		start := time.Now()
		w, err := h.PutDoc(ctx, site, notes, ids[i], domain.ExpectRev(revs[i]), body)
		lat = append(lat, time.Since(start))
		if err != nil {
			b.Fatal(err)
		}
		revs[i] = w.Rev
	}
	b.StopTimer()
	slices.Sort(lat)
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds()), "p50-µs")
	b.ReportMetric(float64(lat[len(lat)*95/100].Microseconds()), "p95-µs")
}
