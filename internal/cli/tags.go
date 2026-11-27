package cli

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const tagUsage = "usage: ah tag add|rm ID [--path P] TAG..."

// cmdTag adds or removes tags on a project, folder, or site, or with --path
// on a file of a site, one request per tag. It stops at the first failure and
// otherwise prints the target's tags after the last change.
func cmdTag(args []string) int {
	methods := map[string]string{"add": http.MethodPut, "rm": http.MethodDelete}
	if len(args) < 1 || methods[args[0]] == "" {
		fmt.Fprintln(os.Stderr, tagUsage)
		return 2
	}
	c := newAPICommand("tag " + args[0])
	filePath := c.fs.String("path", "", "file path in the site's current version")
	pos, err := parseInterspersed(c.fs, args[1:])
	if err != nil {
		return 2
	}
	if *c.base == "" || *c.token == "" || len(pos) < 2 {
		fmt.Fprintln(os.Stderr, tagUsage+" (URL and user token required)")
		return 2
	}
	onFile := false
	c.fs.Visit(func(f *flag.Flag) { onFile = onFile || f.Name == "path" })
	var out []byte
	for _, tag := range pos[1:] {
		path := "/v1/nodes/" + url.PathEscape(pos[0]) + "/tags/" + escapeTag(tag)
		if onFile {
			path = "/v1/sites/" + url.PathEscape(pos[0]) + "/file-tags/" + escapeTag(tag) + "?" + url.Values{"path": {*filePath}}.Encode()
		}
		req, err := c.request(methods[args[0]], path, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		out, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode >= 300 {
			fmt.Fprintf(os.Stderr, "tag %q: %s\n%s\n", tag, res.Status, out)
			return 1
		}
	}
	os.Stdout.Write(out)
	return 0
}

// escapeTag escapes a tag for a URL path, dots included, so the tags "." and
// ".." are not cleaned out of the path.
func escapeTag(tag string) string {
	return strings.ReplaceAll(url.PathEscape(tag), ".", "%2E")
}
