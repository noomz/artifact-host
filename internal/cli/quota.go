package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"
)

const quotaUsage = "usage: ah quota | ah quota set user|team ID SIZE|default"

// cmdQuota prints the quota of the token's user and teams, or with set,
// sets an owner's limit using the admin token. SIZE is bytes or a whole
// number of KiB, MiB, GiB, or TiB; default returns the owner to the server's
// default.
func cmdQuota(args []string) int {
	if len(args) > 0 && args[0] == "set" {
		return cmdQuotaSet(args[1:])
	}
	fs := flag.NewFlagSet("quota", flag.ContinueOnError)
	base := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	token := fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *token == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, quotaUsage+" (URL and user token required)")
		return 2
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(*base, "/")+"/v1/quota", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	return dump(req)
}

func cmdQuotaSet(args []string) int {
	base := os.Getenv("ARTIFACT_HOST_URL")
	admin := os.Getenv("ARTIFACT_HOST_ADMIN_TOKEN")
	if len(args) != 3 || (args[0] != "user" && args[0] != "team") || base == "" || admin == "" {
		fmt.Fprintln(os.Stderr, quotaUsage+" (set needs ARTIFACT_HOST_URL and ARTIFACT_HOST_ADMIN_TOKEN)")
		return 2
	}
	var limit *int64
	if args[2] != "default" {
		n, err := domain.ParseByteSize(args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		limit = &n
	}
	body, err := json.Marshal(map[string]*int64{"bytes": limit})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	target := strings.TrimRight(base, "/") + "/v1/quotas/" + args[0] + "/" + url.PathEscape(args[1])
	req, err := http.NewRequest(http.MethodPut, target, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", "application/json")
	return dump(req)
}
