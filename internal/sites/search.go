package sites

import (
	"context"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// SearchPage is the most items one search page holds (V10).
const SearchPage = 200

// SearchIn is a search as the caller sent it: name text, tags that must all
// match, a kind, a node to search under, and the previous page's cursor.
type SearchIn struct {
	Q      string
	Tags   []string
	Kind   string
	In     domain.NodeID
	Cursor string
}

// Search returns one page of the nodes and files actor may find (V10) and
// the next page's cursor, "" on the last page. In must itself be in actor's
// discovery scope, else ErrNotFound, so a hidden, missing, and grant-only
// node look the same.
func (h *Host) Search(ctx context.Context, actor domain.Principal, in SearchIn) ([]meta.SearchItem, string, error) {
	if actor.User == "" && !actor.Admin {
		return nil, "", domain.ErrUnauthorized
	}
	kind, err := domain.ParseItemKind(in.Kind)
	if err != nil {
		return nil, "", err
	}
	q := meta.SearchQuery{Actor: actor, Q: strings.TrimSpace(in.Q), Kind: kind, In: in.In, Limit: SearchPage}
	for _, raw := range in.Tags {
		tag, err := domain.NormalizeTag(raw)
		if err != nil {
			return nil, "", err
		}
		q.Tags = append(q.Tags, tag)
	}
	if in.Cursor != "" {
		c, err := meta.ParseCursor(in.Cursor)
		if err != nil {
			return nil, "", err
		}
		q.After = &c
	}
	if in.In != "" {
		if _, err := h.node(ctx, actor, in.In, "", toRead); err != nil {
			return nil, "", err
		}
	}
	items, next, err := h.Meta.Search(ctx, q)
	if err != nil || next == nil {
		return items, "", err
	}
	return items, next.String(), nil
}
