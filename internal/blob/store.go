package blob

import (
	"context"
	"errors"
	"io"
)

var ErrNotFound = errors.New("blob not found")

type Store interface {
	Put(ctx context.Context, key string, body []byte, contentType string) error
	Get(ctx context.Context, key string) (io.ReadCloser, string, error)
	DeletePrefix(ctx context.Context, prefix string) error
	// List returns every object under prefix with its size.
	List(ctx context.Context, prefix string) ([]Object, error)
}

// Object is a stored object's key, relative to the store, and size in bytes.
type Object struct {
	Key  string
	Size int64
}
