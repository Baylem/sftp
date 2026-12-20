package apiclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorded is one request a test server received.
type recorded struct {
	method string
	path   string
	query  url.Values
	auth   string
	body   []byte
}

// recorder keeps the requests a test server sees. Its lock lets the test
// goroutine read them after a call returns.
type recorder struct {
	mu   sync.Mutex
	reqs []recorded
}

// serve records each request, then answers it with answer.
func (rc *recorder) serve(answer http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.reqs = append(rc.reqs, recorded{
			method: r.Method, path: r.URL.Path, query: r.URL.Query(),
			auth: r.Header.Get("Authorization"), body: body,
		})
		rc.mu.Unlock()
		answer(w, r)
	}
}

// last returns the most recent request.
func (rc *recorder) last(t *testing.T) recorded {
	t.Helper()
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.reqs) == 0 {
		t.Fatal("the server saw no request")
	}
	return rc.reqs[len(rc.reqs)-1]
}

// wantOp checks the method, endpoint, bearer token and namespace of a request
// made for the files of server "survival" in namespace "mods".
func wantOp(t *testing.T, got recorded, method, op string) {
	t.Helper()
	if got.method != method || got.path != "/servers/survival/files/"+op {
		t.Fatalf("request = %s %s, want %s /servers/survival/files/%s", got.method, got.path, method, op)
	}
	if got.auth != "Bearer gpsftp_tok" {
		t.Errorf("Authorization = %q, want the session token", got.auth)
	}
	if got.query.Get("namespace") != "mods" {
		t.Errorf("namespace = %q, want mods", got.query.Get("namespace"))
	}
}

// editFor is an open edit session on /a/b.txt with id e7, on a client whose
// API is c.
func editFor(c *Client) *Edit {
	return &Edit{f: c.Files("gpsftp_tok", "mods", "survival"), path: "/a/b.txt", id: "e7"}
}

func TestOpenEditSendsFlagsAndReadsID(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"e7"}`))
	}))
	e, err := c.Files("gpsftp_tok", "mods", "survival").OpenEdit(context.Background(), "/a/b.txt", true, true)
	if err != nil {
		t.Fatalf("OpenEdit: %v", err)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodPost, "editopen")
	if got.query.Get("path") != "/a/b.txt" || got.query.Get("keep") != "true" || got.query.Get("excl") != "true" || got.query.Has("id") {
		t.Fatalf("editopen query = %v", got.query)
	}
	if e.id != "e7" || e.path != "/a/b.txt" {
		t.Fatalf("edit = id %q path %q", e.id, e.path)
	}
}

func TestOpenEditOmitsUnsetFlags(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"e1"}`))
	}))
	if _, err := c.Files("gpsftp_tok", "mods", "survival").OpenEdit(context.Background(), "/n.txt", false, false); err != nil {
		t.Fatalf("OpenEdit: %v", err)
	}
	if q := rc.last(t).query; q.Has("keep") || q.Has("excl") {
		t.Fatalf("editopen query = %v, want no keep or excl", q)
	}
}

func TestOpenEditBadAnswers(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"no id", http.StatusOK, `{}`, ErrFailure},
		{"not json", http.StatusOK, `nope`, ErrFailure},
		{"already exists", http.StatusConflict, `exists`, ErrExists},
	}
	for _, c := range cases {
		status, body := c.status, c.body
		cl := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
		_, err := cl.Files("gpsftp_tok", "mods", "survival").OpenEdit(context.Background(), "/a", false, true)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
}

func TestEditWriteAtStreamsBodyAtOffset(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if err := editFor(c).WriteAt(context.Background(), []byte("hello"), 12); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodPut, "editwrite")
	if got.query.Get("offset") != "12" || got.query.Get("id") != "e7" || got.query.Get("path") != "/a/b.txt" || string(got.body) != "hello" {
		t.Fatalf("editwrite query %v body %q", got.query, got.body)
	}
}

func TestEditWriteChunkedBody(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if err := editFor(c).Write(context.Background(), 0, strings.NewReader("abc"), -1); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := rc.last(t); got.query.Get("offset") != "0" || string(got.body) != "abc" {
		t.Fatalf("chunked editwrite offset %q body %q", got.query.Get("offset"), got.body)
	}
}

func TestEditWriteStatusMapping(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusRequestEntityTooLarge, ErrTooLarge},
		{http.StatusInsufficientStorage, ErrNoSpace},
		{http.StatusForbidden, ErrPermission},
		{http.StatusRequestedRangeNotSatisfiable, ErrBadOffset},
		{http.StatusServiceUnavailable, ErrUnavailable},
	}
	for _, c := range cases {
		status := c.status
		cl := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "refused", status)
		})
		err := editFor(cl).WriteAt(context.Background(), []byte("x"), 0)
		if !errors.Is(err, c.want) {
			t.Errorf("status %d: err = %v, want %v", status, err, c.want)
		}
	}
}

func TestEditReadAtReturnsEOFAtEnd(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantN   int
		wantEOF bool
	}{
		{"full", "hello", 5, false},
		{"short", "hi", 2, true},
		{"none", "", 0, true},
	}
	for _, c := range cases {
		payload := c.body
		rc := &recorder{}
		cl := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(payload))
		}))
		buf := make([]byte, 5)
		n, err := editFor(cl).ReadAt(context.Background(), buf, 3)
		if n != c.wantN {
			t.Errorf("%s: n = %d, want %d", c.name, n, c.wantN)
		}
		// io.ReaderAt callers expect io.EOF itself, not a wrapped copy.
		isEOF := errors.Is(err, io.EOF) && errors.Unwrap(err) == nil
		if c.wantEOF != isEOF || (!c.wantEOF && err != nil) {
			t.Errorf("%s: err = %v, want EOF=%v", c.name, err, c.wantEOF)
		}
		got := rc.last(t)
		wantOp(t, got, http.MethodGet, "editread")
		if got.query.Get("offset") != "3" || got.query.Get("length") != "5" || got.query.Get("id") != "e7" {
			t.Errorf("%s: editread query %v", c.name, got.query)
		}
	}
}

func TestEditReadAtErrors(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusInternalServerError, ErrFailure},
		{http.StatusNotFound, ErrNotFound},
	}
	for _, c := range cases {
		status := c.status
		cl := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", status)
		})
		n, err := editFor(cl).ReadAt(context.Background(), make([]byte, 4), 0)
		if n != 0 || !errors.Is(err, c.want) {
			t.Errorf("status %d: n=%d err=%v, want %v", status, n, err, c.want)
		}
	}
}

// A body that breaks off mid-way is a transport failure, not the end of the
// file.
func TestEditReadAtBrokenBodyIsUnavailable(t *testing.T) {
	cl := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nZZ\r\nbad\r\n")
		_ = buf.Flush()
	})
	_, err := editFor(cl).ReadAt(context.Background(), make([]byte, 4), 0)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("broken body err = %v, want unavailable", err)
	}
}

func TestEditSizeReadsJSON(t *testing.T) {
	rc := &recorder{}
	cl := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"size":42}`))
	}))
	n, err := editFor(cl).Size(context.Background())
	if err != nil || n != 42 {
		t.Fatalf("Size = %d, %v; want 42", n, err)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodGet, "editstat")
	if got.query.Get("id") != "e7" {
		t.Fatalf("editstat query %v", got.query)
	}
}

func TestEditTruncateSyncCommitAbortRequests(t *testing.T) {
	rc := &recorder{}
	cl := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	e := editFor(cl)
	ctx := context.Background()

	if err := e.Truncate(ctx, 9); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodPost, "edittruncate")
	if got.query.Get("size") != "9" {
		t.Fatalf("edittruncate size = %q, want 9", got.query.Get("size"))
	}

	if err := e.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	wantOp(t, rc.last(t), http.MethodPost, "editsync")

	if err := e.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	wantOp(t, rc.last(t), http.MethodPost, "editcommit")

	if err := e.Abort(ctx); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	got = rc.last(t)
	wantOp(t, got, http.MethodDelete, "editabort")
	if got.query.Get("id") != "e7" {
		t.Fatalf("editabort query %v", got.query)
	}
}

func TestEditCommitAndAbortMapNotFound(t *testing.T) {
	cl := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	})
	e := editFor(cl)
	if err := e.Commit(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Commit err = %v, want not found", err)
	}
	if err := e.Abort(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Abort err = %v, want not found", err)
	}
}

func TestSetAttrSendsOnlySetFields(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	f := c.Files("gpsftp_tok", "mods", "survival")
	mode := uint32(0o4755) // setid bits are not sent
	atime := time.Unix(1700000001, 0)
	mtime := time.Unix(1700000002, 0)
	size := int64(10)
	if err := f.SetAttr(context.Background(), "/a/b.txt", Attrs{Mode: &mode, Atime: &atime, Mtime: &mtime, Size: &size}); err != nil {
		t.Fatalf("SetAttr: %v", err)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodPost, "setattr")
	want := map[string]string{"path": "/a/b.txt", "mode": "755", "atime": "1700000001", "mtime": "1700000002", "size": "10"}
	for k, v := range want {
		if got.query.Get(k) != v {
			t.Errorf("setattr %s = %q, want %q", k, got.query.Get(k), v)
		}
	}

	if got.query.Has("nofollow") {
		t.Errorf("setattr without NoFollow sent nofollow=%q", got.query.Get("nofollow"))
	}

	if err := f.SetAttr(context.Background(), "/a/b.txt", Attrs{}); err != nil {
		t.Fatalf("empty SetAttr: %v", err)
	}
	if q := rc.last(t).query; q.Has("mode") || q.Has("atime") || q.Has("mtime") || q.Has("size") || q.Has("nofollow") {
		t.Fatalf("empty SetAttr sent %v", q)
	}

	if err := f.SetAttr(context.Background(), "/a/l", Attrs{Mtime: &mtime, NoFollow: true}); err != nil {
		t.Fatalf("NoFollow SetAttr: %v", err)
	}
	got = rc.last(t)
	wantOp(t, got, http.MethodPost, "setattr")
	if got.query.Get("nofollow") != "true" || got.query.Get("mtime") != "1700000002" || got.query.Get("path") != "/a/l" {
		t.Errorf("NoFollow SetAttr sent %v, want path=/a/l mtime=1700000002 nofollow=true", got.query)
	}
}

func TestStatfsDecodesFigures(t *testing.T) {
	rc := &recorder{}
	c := newTestClient(t, rc.serve(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"blockSize":4096,"fragmentSize":1024,"blocks":10,"blocksFree":4,` +
			`"blocksAvailable":3,"files":20,"filesFree":9,"nameMax":255,"readOnly":true,"id":7}`))
	}))
	st, err := c.Files("gpsftp_tok", "mods", "survival").Statfs(context.Background(), "/a")
	if err != nil {
		t.Fatalf("Statfs: %v", err)
	}
	want := Statfs{BlockSize: 4096, FragSize: 1024, Blocks: 10, BlocksFree: 4, BlocksAvail: 3, Files: 20, FilesFree: 9, NameMax: 255, ReadOnly: true, ID: 7}
	if st != want {
		t.Fatalf("Statfs = %+v, want %+v", st, want)
	}
	got := rc.last(t)
	wantOp(t, got, http.MethodGet, "statfs")
	if got.query.Get("path") != "/a" {
		t.Fatalf("statfs query %v", got.query)
	}
}

func TestStatfsErrors(t *testing.T) {
	notFound := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	})
	if _, err := notFound.Files("gpsftp_tok", "mods", "survival").Statfs(context.Background(), "/a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing path err = %v, want not found", err)
	}
	badJSON := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	if _, err := badJSON.Files("gpsftp_tok", "mods", "survival").Statfs(context.Background(), "/a"); !errors.Is(err, ErrFailure) {
		t.Errorf("bad body err = %v, want failure", err)
	}
}

// Every edit call reports an unreachable API as unavailable, and a cancelled
// context as the cancellation.
func TestEditCallsReportUnreachableAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	c, err := NewWithHTTPClient(Config{BaseURL: srv.URL, ServiceToken: testServiceToken}, srv.Client())
	if err != nil {
		t.Fatalf("NewWithHTTPClient: %v", err)
	}
	srv.Close()
	f := c.Files("gpsftp_tok", "mods", "survival")
	e := &Edit{f: f, path: "/a", id: "e7"}
	ctx := context.Background()
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
	_, err = f.OpenEdit(ctx, "/a", false, false)
	check("OpenEdit", err)
	check("WriteAt", e.WriteAt(ctx, []byte("x"), 0))
	_, err = e.ReadAt(ctx, make([]byte, 1), 0)
	check("ReadAt", err)
	_, err = e.Size(ctx)
	check("Size", err)
	check("Truncate", e.Truncate(ctx, 1))
	check("Sync", e.Sync(ctx))
	check("Commit", e.Commit(ctx))
	check("Abort", e.Abort(ctx))
	check("SetAttr", f.SetAttr(ctx, "/a", Attrs{}))
	_, err = f.Statfs(ctx, "/a")
	check("Statfs", err)
}

func TestEditCallsHonourCancelledContext(t *testing.T) {
	cl := newTestClient(t, func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cl.Files("gpsftp_tok", "mods", "survival").OpenEdit(ctx, "/a", false, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenEdit with a cancelled context err = %v, want canceled", err)
	}
}
