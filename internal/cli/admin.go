package cli

import (
	"fmt"
	"net/http"
	"os"
	"strings"
)

func cmdAdmin(args []string) int {
	if len(args) != 1 || args[0] != "backfill-sizes" {
		fmt.Fprintln(os.Stderr, "usage: ah admin backfill-sizes")
		return 2
	}
	url := os.Getenv("ARTIFACT_HOST_URL")
	admin := os.Getenv("ARTIFACT_HOST_ADMIN_TOKEN")
	if url == "" || admin == "" {
		fmt.Fprintln(os.Stderr, "ARTIFACT_HOST_URL and ARTIFACT_HOST_ADMIN_TOKEN required")
		return 2
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(url, "/")+"/v1/admin/backfill-sizes", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	return dump(req)
}
