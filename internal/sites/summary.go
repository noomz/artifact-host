package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	stdhtml "html"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// indexPage is the file whose <title> names a version.
const indexPage = "index.html"

// maxTitle is the most runes of a page title kept.
const maxTitle = 200

var titleRE = regexp.MustCompile(`(?is)<title(?:\s[^>]*)?>(.*?)</title`)

// fileSum is one file's path and the sha256 of its bytes.
type fileSum struct {
	path string
	sum  [32]byte
}

// contentDigest is the hex sha256 over files sorted by path, each fed as
// "path NUL hex(sha256(bytes)) LF". Equal file sets give equal digests in
// any order. No files gives "", so versions without files never match.
func contentDigest(files []fileSum) string {
	if len(files) == 0 {
		return ""
	}
	sorted := append([]fileSum(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].path < sorted[j].path })
	h := sha256.New()
	for _, f := range sorted {
		io.WriteString(h, f.path+"\x00"+hex.EncodeToString(f.sum[:])+"\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pageTitle is the text of the first <title> in page, entity-decoded,
// whitespace-collapsed and cut to maxTitle runes; empty when there is none.
func pageTitle(page []byte) string {
	m := titleRE.FindSubmatch(page)
	if m == nil {
		return ""
	}
	t := strings.Join(strings.Fields(stdhtml.UnescapeString(strings.ToValidUTF8(string(m[1]), ""))), " ")
	if utf8.RuneCountInString(t) > maxTitle {
		t = strings.TrimSpace(string([]rune(t)[:maxTitle]))
	}
	return t
}

// versionContent is what a publish of files records: their inventory, title
// and digest.
func versionContent(files []domain.File) meta.Content {
	c := meta.Content{Files: make([]domain.VersionFile, len(files))}
	sums := make([]fileSum, len(files))
	for i, f := range files {
		c.Files[i] = domain.VersionFile{Path: f.Path, Size: int64(len(f.Body)), ContentType: f.ContentType}
		sums[i] = fileSum{f.Path, sha256.Sum256(f.Body)}
		if f.Path == indexPage {
			c.Title = pageTitle(f.Body)
		}
	}
	c.Digest = contentDigest(sums)
	return c
}

// summarize reads a version's files from S3 and records its title and
// digest, for versions published before they were kept. The caller holds the
// site lock.
func (h *Host) summarize(ctx context.Context, v meta.Version) error {
	prefix := objectKey(v.Site, v.ID, "")
	objs, err := h.Blob.List(ctx, prefix)
	if err != nil {
		return err
	}
	if len(objs) == 0 {
		return fmt.Errorf("summarize %s: no objects under %s", v.ID, prefix)
	}
	sums := make([]fileSum, len(objs))
	var title string
	for i, o := range objs {
		p := strings.TrimPrefix(o.Key, prefix)
		sum, page, err := h.hashObject(ctx, o.Key, p == indexPage)
		if err != nil {
			return err
		}
		sums[i] = fileSum{p, sum}
		if p == indexPage {
			title = pageTitle(page)
		}
	}
	return h.Meta.RecordSummary(ctx, v.ID, title, contentDigest(sums))
}

// hashObject streams one object through sha256, keeping its bytes only when
// keep is set.
func (h *Host) hashObject(ctx context.Context, key string, keep bool) ([32]byte, []byte, error) {
	r, _, err := h.Blob.Get(ctx, key)
	if err != nil {
		return [32]byte{}, nil, err
	}
	defer r.Close()
	hash := sha256.New()
	var page bytes.Buffer
	w := io.Writer(hash)
	if keep {
		w = io.MultiWriter(hash, &page)
	}
	if _, err := io.Copy(w, r); err != nil {
		return [32]byte{}, nil, err
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum, page.Bytes(), nil
}
