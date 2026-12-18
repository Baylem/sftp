package vfs

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/pkg/sftp"
)

func TestWriterReadAtReadsOwnWrites(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/r.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("hello"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	r := w.(io.ReaderAt)
	buf := make([]byte, 4)
	if n, err := r.ReadAt(buf, 1); n != 4 || err != nil || string(buf) != "ello" {
		t.Fatalf("ReadAt(1) = %d, %v, %q; want 4, nil, ello", n, err, buf)
	}
	buf = make([]byte, 4)
	if n, err := r.ReadAt(buf, 3); n != 2 || !errors.Is(err, io.EOF) || string(buf[:n]) != "lo" {
		t.Fatalf("ReadAt(3) = %d, %v, %q; want 2, EOF, lo", n, err, buf[:n])
	}
	if n, err := r.ReadAt(buf, 10); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past the end = %d, %v; want 0, EOF", n, err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/r.bin"); string(got) != "hello" {
		t.Fatalf("committed = %q, want hello", got)
	}
}

func TestWriterSyncFlushesAndEditsEnd(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/s.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("abc"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := w.(*writer).Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if n := fx.api.snapshot().editSyncs; n != 1 {
		t.Fatalf("editsync calls = %d, want 1", n)
	}
	if got := w.(*writer).Size(); got != 3 {
		t.Fatalf("Size = %d, want 3", got)
	}
	closeOrFail(t, w)
	if fx.api.openSessions() != 0 {
		t.Fatal("edit session left open after Close")
	}
}

// When the agent loses the session under an open handle, its reads, syncs and
// close report an error and the file is not replaced.
func TestWriterFailsWhenSessionIsGone(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/g.txt", []byte("keep"))
	w, err := fx.fs.Filewrite(openReq("/survival/g.txt", fxfWrite|fxfTrunc))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("new"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	fx.api.dropEdits()
	if _, err := w.(io.ReaderAt).ReadAt(make([]byte, 3), 0); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("ReadAt after the session was lost: err = %v, want a failure", err)
	}
	if err := w.(*writer).Sync(); err == nil {
		t.Error("Sync after the session was lost returned nil")
	}
	if err := w.(io.Closer).Close(); err == nil {
		t.Error("Close after the session was lost returned nil")
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/g.txt"); string(got) != "keep" {
		t.Fatalf("file changed to %q after a lost session", got)
	}
}

func TestWriterUseAfterCloseIsRefused(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/c.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("ok"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	closeOrFail(t, w)
	wr := w.(*writer)
	if _, err := wr.WriteAt([]byte("late"), 2); err == nil {
		t.Error("WriteAt after Close returned nil")
	}
	if _, err := wr.ReadAt(make([]byte, 2), 0); err == nil {
		t.Error("ReadAt after Close returned nil")
	}
	if err := wr.Sync(); err == nil {
		t.Error("Sync after Close returned nil")
	}
	if err := wr.Close(); err != nil {
		t.Errorf("second Close = %v, want the first Close's result (nil)", err)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/c.bin"); string(got) != "ok" {
		t.Fatalf("committed = %q, want ok", got)
	}
}

func TestWriterRejectsNegativeOffsetAndAcceptsEmptyWrite(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/n.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("x"), -1); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Errorf("negative offset err = %v, want failure", err)
	}
	if n, err := w.WriteAt(nil, 0); n != 0 || err != nil {
		t.Errorf("empty WriteAt = %d, %v; want 0, nil", n, err)
	}
	closeOrFail(t, w)
}

func TestTransferErrorWithNilReasonAborts(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/nil.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("partial"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	w.(*writer).TransferError(nil)
	if err := w.(io.Closer).Close(); err == nil {
		t.Fatal("Close after TransferError(nil) returned nil")
	}
	if fx.api.has(testNS, "survival", "/nil.bin") {
		t.Fatal("aborted upload was committed")
	}
}

func TestFilewriteRefusesUnwritableTargets(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/dir")
	fx.api.seedFile(testNS, "survival", "/exists.txt", []byte("e"))
	cases := []struct {
		name  string
		p     string
		flags uint32
		want  error
	}{
		{"directory", "/survival/dir", fxfWrite | fxfCreat, sftp.ErrSSHFxFailure},
		{"missing without create", "/survival/nope", fxfWrite, sftp.ErrSSHFxNoSuchFile},
		{"reserved name", "/survival/.gameplane-x", fxfWrite | fxfCreat, sftp.ErrSSHFxPermissionDenied},
		{"server folder", "/survival", fxfWrite | fxfCreat, sftp.ErrSSHFxPermissionDenied},
		{"namespaces folder", "/_namespaces", fxfWrite | fxfCreat, sftp.ErrSSHFxPermissionDenied},
	}
	for _, c := range cases {
		if _, err := fx.fs.Filewrite(openReq(c.p, c.flags)); !errors.Is(err, c.want) {
			t.Errorf("%s: open err = %v, want %v", c.name, err, c.want)
		}
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/exists.txt"); string(got) != "e" {
		t.Fatalf("refused opens changed a file: %q", got)
	}
}

// A commit the API refuses leaves the file as it was and reports the error.
func TestCommitFailuresLeaveFileUnchanged(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	// Like the agent, the open itself is refused when the folder is missing
	// or is not a folder.
	if _, err := fx.fs.Filewrite(openReq("/survival/missing/x.bin", fxfWrite|fxfCreat)); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("open under a missing folder err = %v, want no such file", err)
	}
	fx.api.seedFile(testNS, "survival", "/plain.txt", []byte("p"))
	if _, err := fx.fs.Filewrite(openReq("/survival/plain.txt/x.bin", fxfWrite|fxfCreat)); !errors.Is(err, sftp.ErrSSHFxBadMessage) {
		t.Fatalf("open under a file err = %v, want bad message (the API's 400)", err)
	}
	if fx.api.has(testNS, "survival", "/missing/x.bin") || fx.api.openSessions() != 0 {
		t.Fatal("a refused open left a file or a session")
	}

	// A folder that vanishes between the open and the commit: the commit is
	// refused and nothing is created.
	fx.api.seedDir(testNS, "survival", "/gone")
	w, err := fx.fs.Filewrite(openReq("/survival/gone/x.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open under a folder: %v", err)
	}
	if _, err := w.WriteAt([]byte("x"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	fx.api.removeNode(testNS, "survival", "/gone")
	if err := w.(io.Closer).Close(); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("commit into a vanished folder err = %v, want no such file", err)
	}
	if fx.api.has(testNS, "survival", "/gone/x.bin") {
		t.Fatal("commit into a vanished folder created the file")
	}

	// An exclusive create that lost a race to another writer.
	x, err := fx.fs.Filewrite(openReq("/survival/ex.bin", fxfWrite|fxfCreat|fxfExcl))
	if err != nil {
		t.Fatalf("exclusive open: %v", err)
	}
	if _, err := x.WriteAt([]byte("new"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	fx.api.seedFile(testNS, "survival", "/ex.bin", []byte("old"))
	if err := x.(io.Closer).Close(); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("exclusive commit over a new file err = %v, want failure", err)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/ex.bin"); string(got) != "old" {
		t.Fatalf("exclusive commit replaced the file: %q", got)
	}
}

func TestOpenFileReadWriteRoundTrip(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	f, err := fx.fs.OpenFile(openReq("/survival/rw.bin", fxfRead|fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := f.WriteAt([]byte("data"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	buf := make([]byte, 4)
	if n, err := f.ReadAt(buf, 0); n != 4 || err != nil || string(buf) != "data" {
		t.Fatalf("ReadAt own write = %d, %v, %q", n, err, buf)
	}
	closeOrFail(t, f)
	if got, _ := fx.api.fileData(testNS, "survival", "/rw.bin"); string(got) != "data" {
		t.Fatalf("committed = %q, want data", got)
	}

	if _, err := fx.fs.OpenFile(openReq("/survival/none.bin", fxfRead|fxfWrite)); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("OpenFile without create err = %v, want no such file", err)
	}
}

// A read-write open that changes nothing leaves an existing file as it was.
func TestOpenFileWithoutChangeKeepsContent(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/keep.txt", []byte("keep"))
	f, err := fx.fs.OpenFile(openReq("/survival/keep.txt", fxfRead|fxfWrite))
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	buf := make([]byte, 4)
	if n, err := f.ReadAt(buf, 0); n != 4 || err != nil || string(buf) != "keep" {
		t.Fatalf("ReadAt = %d, %v, %q", n, err, buf)
	}
	closeOrFail(t, f)
	if got, _ := fx.api.fileData(testNS, "survival", "/keep.txt"); string(got) != "keep" {
		t.Fatalf("file changed to %q", got)
	}
	if st := fx.api.snapshot(); st.editAborts != 1 || st.editCommits != 0 {
		t.Fatalf("aborts=%d commits=%d, want 1 and 0", st.editAborts, st.editCommits)
	}
}

// A stat of a file open for writing here reports its size as this connection
// sees it: a new file exists before its commit, an existing one grows at once.
func TestStatShowsOpenWriterSize(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/old.txt", []byte("abc"))

	nw, err := fx.fs.Filewrite(openReq("/survival/new.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open new: %v", err)
	}
	if _, err := nw.WriteAt([]byte("seven!!"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	l, err := fx.fs.Filelist(opReq("Stat", "/survival/new.bin"))
	if err != nil {
		t.Fatalf("stat of a new open file: %v", err)
	}
	if info := listNames(t, l)[0]; info.Size() != 7 || info.Name() != "new.bin" {
		t.Fatalf("new open file: size %d name %q, want 7 new.bin", info.Size(), info.Name())
	}
	closeOrFail(t, nw)

	ow, err := fx.fs.Filewrite(openReq("/survival/old.txt", fxfWrite))
	if err != nil {
		t.Fatalf("open existing: %v", err)
	}
	if _, err := ow.WriteAt([]byte("wxyzw"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	l, err = fx.fs.Filelist(opReq("Stat", "/survival/old.txt"))
	if err != nil {
		t.Fatalf("stat of an open existing file: %v", err)
	}
	if info := listNames(t, l)[0]; info.Size() != 5 {
		t.Fatalf("open existing file size = %d, want 5", info.Size())
	}
	closeOrFail(t, ow)
}

// O_APPEND: a write past the content the file had at open keeps its offset.
func TestAppendBeyondOpenSizeKeepsOffset(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/log.txt", []byte("abc"))
	w, err := fx.fs.Filewrite(openReq("/survival/log.txt", fxfWrite|fxfAppend))
	if err != nil {
		t.Fatalf("append open: %v", err)
	}
	if _, err := w.WriteAt([]byte("Q"), 10); err != nil {
		t.Fatalf("WriteAt 10: %v", err)
	}
	closeOrFail(t, w)
	want := append(append([]byte("abc"), make([]byte, 7)...), 'Q')
	if got, _ := fx.api.fileData(testNS, "survival", "/log.txt"); !bytes.Equal(got, want) {
		t.Fatalf("appended file = %q, want %q", got, want)
	}
}
