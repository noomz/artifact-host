package httpapi

import (
	"path/filepath"
	"testing"

	"github.com/noomz/artifact-host/internal/meta"
)

// testDataDB opens an empty site-data.db that closes with the test.
func testDataDB(tb testing.TB) *meta.DataDB {
	tb.Helper()
	d, err := meta.OpenData(filepath.Join(tb.TempDir(), "site-data.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = d.Close() })
	return d
}
