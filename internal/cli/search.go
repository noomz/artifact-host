package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const searchUsage = "usage: ah search [TEXT] [--tag T]... [--kind project|folder|artifact|file] [--in NODE]"

// cmdSearch prints every item a search finds as one JSON array, following
// the server's cursor from page to page.
func cmdSearch(args []string) int {
	c := newAPICommand("search")
	var tags []string
	c.fs.Func("tag", "tag the item must carry (repeatable)", func(s string) error { tags = append(tags, s); return nil })
	kind := c.fs.String("kind", "", "project|folder|artifact|file")
	in := c.fs.String("in", "", "only items under this node")
	pos, err := parseInterspersed(c.fs, args)
	if err != nil {
		return 2
	}
	if *c.base == "" || *c.token == "" || len(pos) > 1 {
		fmt.Fprintln(os.Stderr, searchUsage+" (URL and user token required)")
		return 2
	}
	q := url.Values{"tag": tags}
	if len(pos) == 1 {
		q.Set("q", pos[0])
	}
	for k, v := range map[string]string{"kind": *kind, "in": *in} {
		if v != "" {
			q.Set(k, v)
		}
	}
	items := []json.RawMessage{}
	for refused := 0; ; {
		req, err := c.request(http.MethodGet, "/v1/search?"+q.Encode(), nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests && refused < searchMaxRefused {
			refused++
			searchWait(retryAfter(res.Header.Get("Retry-After")))
			continue
		}
		refused = 0
		if res.StatusCode >= 300 {
			fmt.Fprintf(os.Stderr, "%s\n%s\n", res.Status, b)
			return 1
		}
		var page struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor string            `json:"next_cursor"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		items = append(items, page.Items...)
		if page.NextCursor == "" {
			break
		}
		q.Set("cursor", page.NextCursor)
	}
	out, err := json.Marshal(items)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(string(out))
	return 0
}

// The server limits each caller's search rate, so a search longer than a
// burst of pages waits for Retry-After between pages. searchMaxRefused
// bounds the waits in a row before giving up.
const searchMaxRefused = 30

var searchWait = time.Sleep

// retryAfter reads a Retry-After in seconds: 1 s when absent or unreadable,
// at most 10 s.
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		n = 1
	}
	return time.Duration(min(n, 10)) * time.Second
}
