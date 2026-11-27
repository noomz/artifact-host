package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

func TestBackfillSizesIsAdminOnly(t *testing.T) {
	s, ts, admin := testServer(t)
	ctx := context.Background()
	if err := s.Host.Meta.CreateUser(ctx, "u", "Ada", TokenHash("usertok")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Host.Publish(ctx, domain.Principal{User: "u"}, sites.PublishIn{Files: []domain.File{{Path: "index.html", Body: []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"", "usertok"} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/admin/backfill-sizes", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d", tok, res.StatusCode)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/admin/backfill-sizes", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var got sites.BackfillStatus
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil || res.StatusCode != http.StatusOK || got != (sites.BackfillStatus{Done: 1}) {
		t.Fatalf("status %d %+v %v", res.StatusCode, got, err)
	}
}
