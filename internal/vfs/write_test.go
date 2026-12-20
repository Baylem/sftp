package vfs

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// pattern returns n bytes that differ from one position to the next.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func TestSequentialWriteIsOneStream(t *testing.T) {
	var wrote int
	fx := newFixture(t, nil, Options{OnBytes: func(dir string, n int) {
		if dir == "write" {
			wrote += n
		}
	}}, testServers)
	data := pattern(1 << 20)
	w, err := fx.fs.Filewrite(openReq("/survival/big.bin", fxfWrite|fxfCreat|fxfTrunc))
	if err != nil {
		t.Fatalf("open for write: %v", err)
	}
	const chunk = 64 << 10
	for off := 0; off < len(data); off += chunk {
		if n, err := w.WriteAt(data[off:off+chunk], int64(off)); err != nil || n != chunk {
			t.Fatalf("WriteAt(%d) = %d, %v", off, n, err)
		}
	}
	closeOrFail(t, w)

	st := fx.api.snapshot()
	if len(st.editWrites) != 1 || st.editWrites[0].Get("offset") != "0" {
		t.Fatalf("edit writes = %v, want one streamed PUT with offset=0", st.editWrites)
	}
	if st.editCommits != 1 || st.editAborts != 0 {
		t.Fatalf("commits=%d aborts=%d, want 1 and 0", st.editCommits, st.editAborts)
	}
	got, ok := fx.api.fileData(testNS, "survival", "/big.bin")
	if !ok || !bytes.Equal(got, data) {
		t.Fatalf("committed file differs from written data (ok=%v, len=%d)", ok, len(got))
	}
	if wrote != len(data) {
		t.Fatalf("OnBytes(write) total = %d, want %d", wrote, len(data))
	}
}

func TestResumeAtOffsetKeepsPrefix(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/r.bin", []byte("0123456789"))
	w, err := fx.fs.Filewrite(openReq("/survival/r.bin", fxfWrite))
	if err != nil {
		t.Fatalf("open for resume: %v", err)
	}
	if n, err := w.WriteAt([]byte("ABC"), 10); err != nil || n != 3 {
		t.Fatalf("WriteAt(10) = %d, %v", n, err)
	}
	closeOrFail(t, w)

	st := fx.api.snapshot()
	if len(st.editWrites) != 1 || st.editWrites[0].Get("offset") != "10" {
		t.Fatalf("edit writes = %v, want one PUT with offset=10", st.editWrites)
	}
	got, _ := fx.api.fileData(testNS, "survival", "/r.bin")
	if string(got) != "0123456789ABC" {
		t.Fatalf("resumed file = %q, want 0123456789ABC", got)
	}
}

// A write past the end of the file, out of order, is held and then written in
// place: the gap between the chunks is zero bytes, and the upload commits.
func TestOutOfOrderWriteCommitsWithZeroGaps(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/o.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("aaaa"), 0); err != nil {
		t.Fatalf("first WriteAt: %v", err)
	}
	if _, err := w.WriteAt([]byte("bbbb"), 8); err != nil {
		t.Fatalf("gapped WriteAt: %v", err)
	}
	// Beyond the reorder window: the held chunk is written first, then this one.
	const far = 8 << 20
	if _, err := w.WriteAt([]byte("cccc"), far); err != nil {
		t.Fatalf("far WriteAt: %v", err)
	}
	closeOrFail(t, w)
	got, ok := fx.api.fileData(testNS, "survival", "/o.bin")
	if !ok || len(got) != far+4 {
		t.Fatalf("committed = %v, len %d; want %d bytes", ok, len(got), far+4)
	}
	if string(got[:12]) != "aaaa\x00\x00\x00\x00bbbb" || string(got[far:]) != "cccc" {
		t.Fatalf("content = %q ... %q", got[:12], got[far:])
	}
}

// A write at an offset below the stream's position ends the stream and starts
// a new one at that offset, so bytes already sent are overwritten in place.
func TestBackwardsWriteOverwritesInPlace(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/back.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("aaaa"), 0); err != nil {
		t.Fatalf("first WriteAt: %v", err)
	}
	if _, err := w.WriteAt([]byte("bb"), 0); err != nil {
		t.Fatalf("backwards WriteAt: %v", err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/back.bin"); string(got) != "bbaa" {
		t.Fatalf("committed = %q, want bbaa", got)
	}
}

func TestZeroLengthCreateMakesEmptyFile(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/empty.txt", fxfWrite|fxfCreat|fxfTrunc))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	closeOrFail(t, w)
	got, ok := fx.api.fileData(testNS, "survival", "/empty.txt")
	if !ok || len(got) != 0 {
		t.Fatalf("empty create: exists=%v len=%d, want an empty file", ok, len(got))
	}
}

func TestExclusiveCreateOnExistingFails(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/e.txt", []byte("old"))
	if _, err := fx.fs.Filewrite(openReq("/survival/e.txt", fxfWrite|fxfCreat|fxfExcl)); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("excl on existing err = %v, want failure", err)
	}
}

// O_APPEND semantics: a write at an offset inside the content the file had at
// open goes to the end, and each later write follows the one before it.
func TestAppendWritesToEnd(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/a.txt", []byte("abc"))
	w, err := fx.fs.Filewrite(openReq("/survival/a.txt", fxfWrite|fxfAppend))
	if err != nil {
		t.Fatalf("append open: %v", err)
	}
	if _, err := w.WriteAt([]byte("XY"), 0); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := w.WriteAt([]byte("Z"), 1); err != nil {
		t.Fatalf("second append: %v", err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/a.txt"); string(got) != "abcXYZ" {
		t.Fatalf("appended file = %q, want abcXYZ", got)
	}
}

func TestStreamFailuresSurfaceAndDoNotCommit(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{413, sftp.ErrSSHFxFailure},
		{507, sftp.ErrSSHFxFailure},
		{403, sftp.ErrSSHFxPermissionDenied},
	}
	for _, c := range cases {
		fx := newFixture(t, nil, Options{}, testServers)
		fx.api.setStreamFail(c.status)
		w, err := fx.fs.Filewrite(openReq("/survival/fail.bin", fxfWrite|fxfCreat))
		if err != nil {
			t.Fatalf("status %d: open: %v", c.status, err)
		}
		_, err = w.WriteAt(pattern(1024), 0)
		if err == nil {
			err = w.(io.Closer).Close()
		}
		if !errors.Is(err, c.want) {
			t.Errorf("status %d: err = %v, want %v", c.status, err, c.want)
		}
		if fx.api.has(testNS, "survival", "/fail.bin") {
			t.Errorf("status %d: failed upload was committed", c.status)
		}
	}
}

func TestTransferErrorDoesNotCommit(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/cut.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt(pattern(4096), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	w.(*writer).TransferError(errors.New("connection lost"))
	if err := w.(io.Closer).Close(); err == nil {
		t.Fatal("Close after TransferError returned nil")
	}
	if fx.api.has(testNS, "survival", "/cut.bin") {
		t.Fatal("transfer cut mid-way was committed")
	}
}

func TestRenameVariants(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/a.txt", []byte("a"))
	fx.api.seedFile(testNS, "survival", "/b.txt", []byte("b"))

	if err := fx.fs.Filecmd(&sftp.Request{Method: "Rename", Filepath: "/survival/a.txt", Target: "/survival/c.txt"}); err != nil {
		t.Fatalf("plain rename: %v", err)
	}
	if fx.api.has(testNS, "survival", "/a.txt") || !fx.api.has(testNS, "survival", "/c.txt") {
		t.Fatal("plain rename did not move the file")
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Rename", Filepath: "/survival/c.txt", Target: "/survival/b.txt"}); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("rename onto existing err = %v, want failure", err)
	}
	if err := fx.fs.PosixRename(&sftp.Request{Method: "PosixRename", Filepath: "/survival/c.txt", Target: "/survival/b.txt"}); err != nil {
		t.Fatalf("posix rename over existing: %v", err)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/b.txt"); string(got) != "a" {
		t.Fatalf("posix rename target = %q, want a", got)
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Rename", Filepath: "/survival/b.txt", Target: "/_namespaces/" + otherNS + "/modded/b.txt"}); !errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
		t.Fatalf("cross-server rename err = %v, want op unsupported", err)
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Rename", Filepath: "/survival/none", Target: "/survival/z"}); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("missing source err = %v, want no such file", err)
	}
}

func TestMkdirRmdirRemove(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/f.txt", []byte("f"))

	if err := fx.fs.Filecmd(opReq("Mkdir", "/survival/newdir")); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := fx.fs.Filecmd(opReq("Mkdir", "/survival/newdir")); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("mkdir existing err = %v, want failure", err)
	}
	if err := fx.fs.Filecmd(opReq("Mkdir", "/survival/newdir/sub")); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := fx.fs.Filecmd(opReq("Remove", "/survival/newdir")); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("remove directory err = %v, want failure", err)
	}
	if err := fx.fs.Filecmd(opReq("Rmdir", "/survival/newdir")); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("rmdir non-empty err = %v, want failure", err)
	}
	if err := fx.fs.Filecmd(opReq("Rmdir", "/survival/newdir/sub")); err != nil {
		t.Fatalf("rmdir empty: %v", err)
	}
	if err := fx.fs.Filecmd(opReq("Rmdir", "/survival/newdir")); err != nil {
		t.Fatalf("rmdir now-empty: %v", err)
	}
	if err := fx.fs.Filecmd(opReq("Remove", "/survival/f.txt")); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	if err := fx.fs.Filecmd(opReq("Mkdir", "/survival")); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("mkdir server folder err = %v, want permission denied", err)
	}
	for _, q := range fx.api.snapshot().deletes {
		if q.Has("recursive") {
			t.Fatalf("delete sent recursive: %v", q)
		}
	}
}

func TestSetstatRules(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/s.txt", []byte("s"))
	set := func(p string, flags uint32, attrs []byte) error {
		return fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: p, Flags: flags, Attrs: attrs})
	}
	if err := set("/survival/s.txt", attrPerm, be32(0o600)); err != nil {
		t.Errorf("chmod-style setstat: %v", err)
	}
	if err := set("/survival/s.txt", attrPerm|attrModTime, append(be32(0o600), be32(10, 20)...)); err != nil {
		t.Errorf("chmod and time setstat: %v", err)
	}
	// chown to root: the agent refuses root as an owner.
	if err := set("/survival/s.txt", attrUIDGID, be32(0, 0)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("chown err = %v, want permission denied", err)
	}
	// A size is applied now: truncating to zero empties the file.
	if err := set("/survival/s.txt", attrSize, be64(0)); err != nil {
		t.Errorf("truncate setstat: %v", err)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/s.txt"); len(got) != 0 {
		t.Errorf("truncated file has %d bytes, want 0", len(got))
	}
	// A block shorter than its flags say is a malformed request.
	if err := set("/survival/s.txt", attrPerm, nil); !errors.Is(err, sftp.ErrSSHFxBadMessage) {
		t.Errorf("short setstat err = %v, want bad message", err)
	}
	if err := set("/survival/none", attrPerm, be32(0o600)); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("setstat missing err = %v, want no such file", err)
	}
	// A server's own folder is the game's data root: its mode and size are
	// refused, its times are not.
	if err := set("/survival", attrPerm, be32(0o644)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("mode setstat on server folder err = %v, want permission denied", err)
	}
	if err := set("/survival", attrSize, be64(0)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("size setstat on server folder err = %v, want permission denied", err)
	}
	if err := set("/survival", attrModTime, be32(10, 20)); err != nil {
		t.Errorf("times setstat on server folder: %v", err)
	}
}

func TestSymlinkLinkAndReadlink(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/a.txt", []byte("hello world"))
	fx.api.seedDir(testNS, "survival", "/d")

	// pkg/sftp sends the link's target in Filepath and the new link in Target.
	// An absolute target is an SFTP path in the same server: it is stored
	// relative to the link's folder.
	for name, c := range map[string]struct{ sent, stored string }{
		"rel": {"a.txt", "a.txt"},
		"abs": {"/survival/a.txt", "a.txt"},
	} {
		err := fx.fs.Filecmd(&sftp.Request{Method: "Symlink", Filepath: c.sent, Target: "/survival/" + name})
		if err != nil {
			t.Fatalf("symlink %s: %v", name, err)
		}
		if got, err := fx.fs.Readlink("/survival/" + name); err != nil || got != c.stored {
			t.Fatalf("readlink %s = %q, %v; want %q", name, got, err, c.stored)
		}
	}
	st := fx.api.snapshot()
	if len(st.symlinks) != 2 {
		t.Fatalf("symlink calls = %v, want 2", st.symlinks)
	}
	for _, q := range st.symlinks {
		if q.Get("path") != "/rel" && q.Get("path") != "/abs" || q.Get("target") == "" {
			t.Errorf("symlink query %v, want path=/rel or /abs with a target", q)
		}
	}

	// Lstat reports the link itself, Stat its target.
	l, err := fx.fs.Lstat(opReq("Lstat", "/survival/rel"))
	if err != nil {
		t.Fatalf("lstat link: %v", err)
	}
	if info := listNames(t, l)[0]; info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("lstat mode = %v, want a symlink", info.Mode())
	}
	s2, err := fx.fs.Filelist(opReq("Stat", "/survival/rel"))
	if err != nil {
		t.Fatalf("stat link: %v", err)
	}
	if info := listNames(t, s2)[0]; info.Mode()&os.ModeSymlink != 0 || info.Size() != 11 {
		t.Fatalf("stat through link = mode %v size %d, want the file (size 11)", info.Mode(), info.Size())
	}
	if n := fx.api.snapshot().statFollows; n == 0 {
		t.Fatal("stat did not ask the API to follow the link")
	}

	// A hard link is a second name for the file.
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Link", Filepath: "/survival/a.txt", Target: "/survival/h.txt"}); err != nil {
		t.Fatalf("link: %v", err)
	}
	if got, ok := fx.api.fileData(testNS, "survival", "/h.txt"); !ok || string(got) != "hello world" {
		t.Fatalf("hard link content = %q (%v)", got, ok)
	}
	if hl := fx.api.snapshot().hardlinks; len(hl) != 1 || hl[0].Get("path") != "/h.txt" || hl[0].Get("target") != "/a.txt" {
		t.Fatalf("link calls = %v, want path=/h.txt target=/a.txt", hl)
	}

	// Refusals: an existing name and a folder fail; a reserved name, an
	// empty target and another server are refused before the API.
	failing := []struct {
		name string
		req  *sftp.Request
		want error
	}{
		{"symlink onto existing", &sftp.Request{Method: "Symlink", Filepath: "x", Target: "/survival/a.txt"}, sftp.ErrSSHFxFailure},
		{"link onto existing", &sftp.Request{Method: "Link", Filepath: "/survival/a.txt", Target: "/survival/h.txt"}, sftp.ErrSSHFxFailure},
		{"link to folder", &sftp.Request{Method: "Link", Filepath: "/survival/d", Target: "/survival/d2"}, sftp.ErrSSHFxFailure},
		{"link to missing", &sftp.Request{Method: "Link", Filepath: "/survival/none", Target: "/survival/n2"}, sftp.ErrSSHFxNoSuchFile},
		{"symlink at reserved name", &sftp.Request{Method: "Symlink", Filepath: "a.txt", Target: "/survival/.gameplane-x"}, sftp.ErrSSHFxPermissionDenied},
		{"link to reserved name", &sftp.Request{Method: "Link", Filepath: "/survival/.gameplane-x", Target: "/survival/r"}, sftp.ErrSSHFxPermissionDenied},
		{"symlink empty target", &sftp.Request{Method: "Symlink", Filepath: "", Target: "/survival/e"}, sftp.ErrSSHFxBadMessage},
		{"symlink in server folder", &sftp.Request{Method: "Symlink", Filepath: "a.txt", Target: "/survival"}, sftp.ErrSSHFxPermissionDenied},
		{"link across servers", &sftp.Request{Method: "Link", Filepath: "/survival/a.txt", Target: "/_namespaces/" + otherNS + "/modded/h"}, sftp.ErrSSHFxOpUnsupported},
	}
	for _, c := range failing {
		if err := fx.fs.Filecmd(c.req); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if fx.api.has(testNS, "survival", "/d2") || fx.api.has(testNS, "survival", "/e") {
		t.Error("a refused link was created")
	}

	// Readlink refusals: a regular file and a folder are not links; a
	// missing path and a reserved name do not exist.
	for _, p := range []string{"/survival/a.txt", "/survival/d", "/survival"} {
		if _, err := fx.fs.Readlink(p); !errors.Is(err, sftp.ErrSSHFxFailure) {
			t.Errorf("readlink %s err = %v, want failure", p, err)
		}
	}
	for _, p := range []string{"/survival/none", "/survival/.gameplane-x"} {
		if _, err := fx.fs.Readlink(p); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
			t.Errorf("readlink %s err = %v, want no such file", p, err)
		}
	}
	// Removing a link removes the link only.
	if err := fx.fs.Filecmd(opReq("Remove", "/survival/rel")); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if fx.api.has(testNS, "survival", "/rel") || !fx.api.has(testNS, "survival", "/a.txt") {
		t.Fatal("remove of a link did not leave exactly the target")
	}
}

func TestTransferCapBlocksThenReleases(t *testing.T) {
	fx := newFixture(t, nil, Options{Limiter: NewLimiter(1)}, testServers)
	first, err := fx.fs.Filewrite(openReq("/survival/one.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if _, err := fx.fs.Filewrite(openReq("/survival/two.bin", fxfWrite|fxfCreat)); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("second open err = %v, want failure", err)
	}
	closeOrFail(t, first)
	third, err := fx.fs.Filewrite(openReq("/survival/three.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open after release: %v", err)
	}
	closeOrFail(t, third)
}

func TestTargetLoginWritesInsideServer(t *testing.T) {
	target := &apiclient.Target{Namespace: testNS, Server: "survival"}
	fx := newFixture(t, target, Options{}, testServers)
	if err := fx.fs.Filecmd(opReq("Mkdir", "/mods")); err != nil {
		t.Fatalf("mkdir in target root: %v", err)
	}
	if !fx.api.has(testNS, "survival", "/mods") {
		t.Fatal("mkdir did not create the folder on the target server")
	}
}

// TestEndToEndOverSFTPProtocol drives the real pkg/sftp request server and
// client over an in-memory pipe, through the FS handlers.
func TestEndToEndOverSFTPProtocol(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	cliConn, srvConn := net.Pipe()
	srv := sftp.NewRequestServer(srvConn, fx.fs.Handlers())
	served := make(chan error, 1)
	go func() { served <- srv.Serve() }()

	client, err := sftp.NewClientPipe(cliConn, cliConn)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
		<-served
	})

	big := pattern(3 << 20)
	if err := client.Mkdir("/survival/up"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f, err := client.Create("/survival/up/big.bin")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for off := 0; off < len(big); off += 32 << 10 {
		end := min(off+32<<10, len(big))
		if _, err := f.Write(big[off:end]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close upload: %v", err)
	}
	if got, ok := fx.api.fileData(testNS, "survival", "/up/big.bin"); !ok || !bytes.Equal(got, big) {
		t.Fatalf("uploaded file differs (ok=%v, len=%d)", ok, len(got))
	}

	rf, err := client.Open("/survival/up/big.bin")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	back, err := io.ReadAll(rf)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("close download: %v", err)
	}
	if !bytes.Equal(back, big) {
		t.Fatalf("downloaded %d bytes, differs from upload", len(back))
	}

	if err := client.Rename("/survival/up/big.bin", "/survival/up/moved.bin"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	entries, err := client.ReadDir("/survival/up")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "moved.bin" || entries[0].Size() != int64(len(big)) {
		t.Fatalf("readdir = %v, want moved.bin of %d bytes", entries, len(big))
	}
}

// Chunks as a worker pool may deliver pipelined writes arrive out of order.
// Backwards chunks start new edit streams, so the request count is not fixed;
// what must hold is that the committed file is the whole upload.
func TestReorderedChunksCommitWhole(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/re.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const chunk = 1000
	data := pattern(6 * chunk)
	// Chunks 2, 1, 0, 5, 3, 4: as a worker pool may deliver pipelined writes.
	for _, i := range []int{2, 1, 0, 5, 3, 4} {
		if n, err := w.WriteAt(data[i*chunk:(i+1)*chunk], int64(i*chunk)); err != nil || n != chunk {
			t.Fatalf("WriteAt chunk %d = %d, %v", i, n, err)
		}
	}
	closeOrFail(t, w)
	if st := fx.api.snapshot(); st.editCommits != 1 || st.editAborts != 0 {
		t.Fatalf("commits=%d aborts=%d, want 1 and 0", st.editCommits, st.editAborts)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/re.bin"); !bytes.Equal(got, data) {
		t.Fatalf("reordered upload differs: got %d bytes, want %d", len(got), len(data))
	}
}

// OpenSSH keeps 64 writes in flight; a worker pool can deliver all of them
// before the first one. The writer must hold them, not abort.
func TestFullOpenSSHWindowOutOfOrderCommits(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/window.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const chunk, chunks = 32 << 10, 64
	data := pattern(chunks * chunk)
	order := make([]int, 0, chunks)
	for i := 1; i < chunks; i++ {
		order = append(order, i)
	}
	order = append(order, 0)
	for _, i := range order {
		if n, err := w.WriteAt(data[i*chunk:(i+1)*chunk], int64(i*chunk)); err != nil || n != chunk {
			t.Fatalf("WriteAt chunk %d = %d, %v", i, n, err)
		}
	}
	closeOrFail(t, w)
	if st := fx.api.snapshot(); st.editCommits != 1 || st.editAborts != 0 {
		t.Fatalf("commits=%d aborts=%d, want 1 and 0", st.editCommits, st.editAborts)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/window.bin"); !bytes.Equal(got, data) {
		t.Fatalf("upload differs: got %d bytes, want %d", len(got), len(data))
	}
}

// A gap between chunks is zero bytes in the committed file; the upload commits.
func TestChunkGapAtCloseCommitsZeroFill(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/gap.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("aaaa"), 0); err != nil {
		t.Fatalf("WriteAt 0: %v", err)
	}
	if _, err := w.WriteAt([]byte("cccc"), 8); err != nil {
		t.Fatalf("WriteAt 8: %v", err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/gap.bin"); string(got) != "aaaa\x00\x00\x00\x00cccc" {
		t.Fatalf("gapped file = %q, want aaaa, four zero bytes, cccc", got)
	}
}

// A new file whose first write starts past offset 0 gets zero bytes before it.
func TestFirstChunkMissingForNewFileZeroFills(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/nofirst.bin", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("bbbb"), 4); err != nil {
		t.Fatalf("WriteAt 4: %v", err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/nofirst.bin"); string(got) != "\x00\x00\x00\x00bbbb" {
		t.Fatalf("file = %q, want four zero bytes then bbbb", got)
	}
}

// A resumed upload whose chunks arrive backwards still lands each chunk at its
// own offset, and commits the whole file.
func TestResumeWithBackwardsChunkCommitsWhole(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/res.bin", []byte("0123456789"))
	w, err := fx.fs.Filewrite(openReq("/survival/res.bin", fxfWrite))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("CC"), 12); err != nil {
		t.Fatalf("WriteAt 12: %v", err)
	}
	if _, err := w.WriteAt([]byte("AA"), 10); err != nil {
		t.Fatalf("WriteAt 10: %v", err)
	}
	closeOrFail(t, w)
	st := fx.api.snapshot()
	if len(st.editWrites) != 2 || st.editWrites[0].Get("offset") != "12" || st.editWrites[1].Get("offset") != "10" {
		t.Fatalf("edit writes = %v, want offsets 12 then 10", st.editWrites)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/res.bin"); string(got) != "0123456789AACC" {
		t.Fatalf("resumed file = %q, want 0123456789AACC", got)
	}
}
