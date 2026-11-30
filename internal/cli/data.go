package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const dataUsage = "usage: ah data on|off|status SITE_ID | ah data export|clear SITE_ID [--collection C] (URL and user token required)"

// cmdData runs the owner API for site data (site-data I.cli). export writes
// NDJSON to stdout as it arrives and exits 1 if the stream is cut off.
func cmdData(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, dataUsage)
		return 2
	}
	action := args[0]
	fs := flag.NewFlagSet("data "+action, flag.ContinueOnError)
	base := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	token := fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token")
	collection := fs.String("collection", "", "only this collection (export and clear)")
	positional, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return 2
	}
	byCollection := action == "export" || action == "clear"
	if *base == "" || *token == "" || len(positional) != 1 || (*collection != "" && !byCollection) {
		fmt.Fprintln(os.Stderr, dataUsage)
		return 2
	}
	site := strings.TrimRight(*base, "/") + "/v1/sites/" + url.PathEscape(positional[0])
	query := ""
	if *collection != "" {
		query = "?" + url.Values{"collection": {*collection}}.Encode()
	}
	var req *http.Request
	switch action {
	case "on", "off":
		body, _ := json.Marshal(map[string]string{"data": action})
		req, err = http.NewRequest(http.MethodPatch, site, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	case "status":
		req, err = http.NewRequest(http.MethodGet, site+"/data", nil)
	case "export":
		req, err = http.NewRequest(http.MethodGet, site+"/data/export"+query, nil)
	case "clear":
		req, err = http.NewRequest(http.MethodDelete, site+"/data"+query, nil)
	default:
		fmt.Fprintln(os.Stderr, dataUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	if action == "export" {
		return stream(req)
	}
	return dump(req)
}

// stream copies a successful response to stdout as it arrives.
func stream(req *http.Request) int {
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if res.StatusCode >= 300 {
		return printResponse(res, nil)
	}
	defer res.Body.Close()
	if _, err := io.Copy(os.Stdout, res.Body); err != nil {
		fmt.Fprintln(os.Stderr, "export cut off:", err)
		return 1
	}
	return 0
}
