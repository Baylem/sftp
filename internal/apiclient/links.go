package apiclient

import (
	"context"
	"net/http"
	"net/url"
)

// StatFollow is Stat for a link's target: the agent follows a symbolic link
// at path, inside the server's folder.
func (f *Files) StatFollow(ctx context.Context, path string) (Entry, error) {
	var out Entry
	q := f.query(url.Values{"path": {path}, "follow": {"true"}})
	if err := f.c.callJSON(ctx, "stat", http.MethodGet, f.endpoint("stat"), f.token, q, nil, &out, maxListBody); err != nil {
		return Entry{}, err
	}
	return out, nil
}

// Symlink creates a symbolic link at path that points to target. An
// existing entry at path maps to ErrExists.
func (f *Files) Symlink(ctx context.Context, path, target string) error {
	q := f.query(url.Values{"path": {path}, "target": {target}})
	return f.c.exec(ctx, "symlink", http.MethodPost, f.endpoint("symlink"), f.token, q, nil)
}

// Link creates a hard link at path to the existing file target.
func (f *Files) Link(ctx context.Context, path, target string) error {
	q := f.query(url.Values{"path": {path}, "target": {target}})
	return f.c.exec(ctx, "link", http.MethodPost, f.endpoint("link"), f.token, q, nil)
}

// Readlink returns the target of the symbolic link at path. Anything else
// at path maps to ErrExists (409).
func (f *Files) Readlink(ctx context.Context, path string) (string, error) {
	var out struct {
		Target string `json:"target"`
	}
	q := f.query(url.Values{"path": {path}})
	if err := f.c.callJSON(ctx, "readlink", http.MethodGet, f.endpoint("readlink"), f.token, q, nil, &out, maxListBody); err != nil {
		return "", err
	}
	return out.Target, nil
}
