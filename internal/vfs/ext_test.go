package vfs

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/pkg/sftp"
)

func TestExtHomeAndOwnerNames(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	ext := fx.fs.Ext()
	if got := ext.HomeDirectory(); got != "/" {
		t.Fatalf("HomeDirectory = %q, want /", got)
	}
	for _, c := range []struct {
		id   uint32
		want string
	}{{0, "root"}, {65532, "gameplane"}, {1000, ""}} {
		if got := ext.UserName(c.id); got != c.want {
			t.Errorf("UserName(%d) = %q, want %q", c.id, got, c.want)
		}
		if got := ext.GroupName(c.id); got != c.want {
			t.Errorf("GroupName(%d) = %q, want %q", c.id, got, c.want)
		}
	}
}

func TestLookupNamesForLs(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	cases := map[string]string{
		"0":          "root",
		"65532":      "gameplane",
		"1000":       "1000",       // a known id without a name stays a number
		"nobody":     "nobody",     // not a number: sent back as it came
		"4294967296": "4294967296", // too large for a 32-bit id
	}
	for in, want := range cases {
		if got := fx.fs.LookupUserName(in); got != want {
			t.Errorf("LookupUserName(%q) = %q, want %q", in, got, want)
		}
		if got := fx.fs.LookupGroupName(in); got != want {
			t.Errorf("LookupGroupName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtFsyncFlushesOnlyOpenWriters(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/plain.txt", []byte("p"))
	ext := fx.fs.Ext()
	ctx := context.Background()

	if err := ext.Fsync(ctx, "/survival/plain.txt"); err != nil {
		t.Fatalf("fsync of a file not open for writing: %v", err)
	}
	if n := fx.api.snapshot().editSyncs; n != 0 {
		t.Fatalf("fsync of a read-only file reached the agent %d times", n)
	}

	w, err := fx.fs.Filewrite(openReq("/survival/w.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("abc"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := ext.Fsync(ctx, "/survival/w.bin"); err != nil {
		t.Fatalf("fsync of an open writer: %v", err)
	}
	if n := fx.api.snapshot().editSyncs; n != 1 {
		t.Fatalf("editsync calls = %d, want 1", n)
	}
	if err := ext.Fsync(ctx, "/survival/.gameplane-x"); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("fsync of a reserved path err = %v, want no such file", err)
	}
	closeOrFail(t, w)
	if fx.api.openSessions() != 0 {
		t.Fatal("an edit session outlived its handle")
	}
}

func TestExtStatVFSAndLsetstat(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/l.txt", []byte("l"))
	ext := fx.fs.Ext()
	ctx := context.Background()

	st, err := ext.StatVFS(ctx, "/survival/l.txt")
	if err != nil || st.Blocks != 1000 {
		t.Fatalf("StatVFS = %+v, err %v", st, err)
	}
	if err := ext.Lsetstat(ctx, "/survival/l.txt", attrPerm, be32(0o640)); err != nil {
		t.Fatalf("Lsetstat: %v", err)
	}
	if sent := fx.api.snapshot().setattrs; len(sent) != 1 || sent[0].Get("mode") != "640" || sent[0].Get("nofollow") != "true" {
		t.Fatalf("setattr calls = %v, want mode 640 with nofollow=true", sent)
	}
}

// copy-data from a committed file to an open writer, in place, with the
// destination still changing only at its close.
func TestExtCopyDataFromFileToOpenWriter(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/src.txt", []byte("0123456789"))
	ext := fx.fs.Ext()
	ctx := context.Background()

	dst, err := fx.fs.Filewrite(openReq("/survival/dst.txt", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/src.txt", 2, 5, "/survival/dst.txt", 0); err != nil {
		t.Fatalf("copy 5 bytes from offset 2: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/src.txt", 8, 0, "/survival/dst.txt", 5); err != nil {
		t.Fatalf("copy to the end: %v", err)
	}
	if fx.api.has(testNS, "survival", "/dst.txt") {
		t.Fatal("destination changed before its close")
	}
	closeOrFail(t, dst)
	if got, _ := fx.api.fileData(testNS, "survival", "/dst.txt"); string(got) != "2345689" {
		t.Fatalf("destination = %q, want 2345689", got)
	}
}

// A copy larger than one chunk, and a source that is itself open for writing.
func TestExtCopyDataSpansChunksAndReadsOpenSource(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	big := pattern(600 << 10)
	fx.api.seedFile(testNS, "survival", "/big.bin", big)
	ext := fx.fs.Ext()
	ctx := context.Background()

	dst, err := fx.fs.Filewrite(openReq("/survival/copy.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/big.bin", 0, 0, "/survival/copy.bin", 0); err != nil {
		t.Fatalf("copy: %v", err)
	}
	closeOrFail(t, dst)
	if got, _ := fx.api.fileData(testNS, "survival", "/copy.bin"); !bytes.Equal(got, big) {
		t.Fatalf("copied %d bytes, differs from the source", len(got))
	}

	src, err := fx.fs.Filewrite(openReq("/survival/live.txt", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	if _, err := src.WriteAt([]byte("abcdef"), 0); err != nil {
		t.Fatalf("write source: %v", err)
	}
	out, err := fx.fs.Filewrite(openReq("/survival/out.txt", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/live.txt", 1, 3, "/survival/out.txt", 0); err != nil {
		t.Fatalf("copy from an open source: %v", err)
	}
	closeOrFail(t, out)
	closeOrFail(t, src)
	if got, _ := fx.api.fileData(testNS, "survival", "/out.txt"); string(got) != "bcd" {
		t.Fatalf("copy from an open source = %q, want bcd", got)
	}
}

func TestExtCopyDataRefusals(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/src.txt", []byte("0123456789"))
	ext := fx.fs.Ext()
	ctx := context.Background()

	dst, err := fx.fs.Filewrite(openReq("/survival/dst.txt", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/src.txt", 0, 0, "/survival/closed.txt", 0); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Errorf("destination not open: err = %v, want failure", err)
	}
	if err := ext.CopyData(ctx, "/survival/src.txt", 0, 0, "/survival/.gameplane-x", 0); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("reserved destination: err = %v, want no such file", err)
	}
	if err := ext.CopyData(ctx, "/survival", 0, 0, "/survival/dst.txt", 0); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Errorf("source folder: err = %v, want failure", err)
	}
	if err := ext.CopyData(ctx, "/survival/none", 0, 0, "/survival/dst.txt", 0); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("missing source: err = %v, want no such file", err)
	}
	// An offset past the end of the source copies nothing and succeeds.
	if err := ext.CopyData(ctx, "/survival/src.txt", 100, 0, "/survival/dst.txt", 0); err != nil {
		t.Errorf("offset past the end: %v", err)
	}
	if err := ext.CopyData(ctx, "/survival/src.txt", 1<<63, 0, "/survival/dst.txt", 0); !errors.Is(err, sftp.ErrSSHFxBadMessage) {
		t.Errorf("oversized offset: err = %v, want bad message", err)
	}
	closeOrFail(t, dst)
}
