package vfs

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// be32 and be64 encode attribute words the way a setstat block carries them.
func be32(vs ...uint32) []byte {
	b := make([]byte, 0, 4*len(vs))
	for _, v := range vs {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func TestParseAttrsEachFlag(t *testing.T) {
	if a, ok := parseAttrs(0, nil); !ok || a.size != nil || a.hasOwner || a.mode != nil || a.atime != nil || a.mtime != nil {
		t.Fatalf("empty block = %+v, ok=%v; want nothing set", a, ok)
	}
	if a, ok := parseAttrs(attrFlagSize, be64(4096)); !ok || a.size == nil || *a.size != 4096 {
		t.Fatalf("size block = %+v, ok=%v", a, ok)
	}
	if a, ok := parseAttrs(attrFlagUIDGID, be32(1000, 65532)); !ok || !a.hasOwner || a.uid != 1000 || a.gid != 65532 {
		t.Fatalf("owner block = %+v, ok=%v", a, ok)
	}
	// Only the permission bits are kept: setid and sticky bits are dropped.
	if a, ok := parseAttrs(attrFlagPermissions, be32(0o104755)); !ok || a.mode == nil || *a.mode != 0o755 {
		t.Fatalf("mode block = %+v, ok=%v", a, ok)
	}
	if a, ok := parseAttrs(attrFlagACModTime, be32(1_700_000_001, 1_700_000_002)); !ok || a.atime == nil || a.mtime == nil ||
		a.atime.Unix() != 1_700_000_001 || a.mtime.Unix() != 1_700_000_002 {
		t.Fatalf("time block = %+v, ok=%v", a, ok)
	}
}

func TestParseAttrsAllFlagsInWireOrder(t *testing.T) {
	flags := uint32(attrFlagSize | attrFlagUIDGID | attrFlagPermissions | attrFlagACModTime)
	body := be64(7)
	body = append(body, be32(1, 2)...)
	body = append(body, be32(0o600)...)
	body = append(body, be32(3, 4)...)
	a, ok := parseAttrs(flags, body)
	if !ok || a.size == nil || *a.size != 7 || !a.hasOwner || a.uid != 1 || a.gid != 2 || a.mode == nil || *a.mode != 0o600 {
		t.Fatalf("all flags = %+v, ok=%v", a, ok)
	}
	if a.atime == nil || a.mtime == nil || a.atime.Unix() != 3 || a.mtime.Unix() != 4 {
		t.Fatalf("times after the mode = %v %v", a.atime, a.mtime)
	}
}

func TestParseAttrsShortAndOversizedBlocks(t *testing.T) {
	cases := []struct {
		name  string
		flags uint32
		body  []byte
	}{
		{"size short", attrFlagSize, make([]byte, 7)},
		{"owner short", attrFlagUIDGID, make([]byte, 7)},
		{"mode short", attrFlagPermissions, make([]byte, 3)},
		{"times short", attrFlagACModTime, make([]byte, 7)},
		{"no bytes", attrFlagPermissions, nil},
		{"second field short", attrFlagSize | attrFlagUIDGID, make([]byte, 8)},
		{"size above MaxInt64", attrFlagSize, be64(math.MaxInt64 + 1)},
		{"mode short in a full block", attrFlagSize | attrFlagUIDGID | attrFlagPermissions | attrFlagACModTime, make([]byte, 19)},
	}
	for _, c := range cases {
		if _, ok := parseAttrs(c.flags, c.body); ok {
			t.Errorf("%s: block accepted", c.name)
		}
	}
	if a, ok := parseAttrs(attrFlagSize, be64(math.MaxInt64)); !ok || a.size == nil || *a.size != math.MaxInt64 {
		t.Fatalf("largest size = %+v, ok=%v", a, ok)
	}
}

func TestParseAttrsIgnoresExtendedAndTrailingBytes(t *testing.T) {
	const extended = 0x80000000
	a, ok := parseAttrs(attrFlagPermissions|extended, append(be32(0o644), 1, 2, 3, 4, 5))
	if !ok || a.mode == nil || *a.mode != 0o644 {
		t.Fatalf("mode with extended flag and trailing bytes = %+v, ok=%v", a, ok)
	}
}

func TestAPIAttrsReportsOnlyAPIChanges(t *testing.T) {
	owner, _ := parseAttrs(attrFlagUIDGID, be32(1000, 1000))
	if _, has := owner.apiAttrs(); has {
		t.Fatal("owner-only block reported a change for the API")
	}
	mode, _ := parseAttrs(attrFlagPermissions, be32(0o600))
	if api, has := mode.apiAttrs(); !has || api.Mode == nil || *api.Mode != 0o600 {
		t.Fatalf("mode block = %+v, %v", api, has)
	}
}

func TestSetstatMalformedBlockIsBadMessage(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/s.txt", []byte("s"))
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/s.txt", Flags: attrPerm}); !errors.Is(err, sftp.ErrSSHFxBadMessage) {
		t.Fatalf("setstat without its block err = %v, want bad message", err)
	}
	if err := fx.fs.Ext().Lsetstat(context.Background(), "/survival/s.txt", attrSize, be32(0)); !errors.Is(err, sftp.ErrSSHFxBadMessage) {
		t.Fatalf("lsetstat with a short block err = %v, want bad message", err)
	}
}

func TestSetstatChangesModeAndTimes(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/t.txt", []byte("t"))
	attrs := append(be32(0o600), be32(1_700_000_001, 1_700_000_002)...)
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/t.txt", Flags: attrPerm | attrModTime, Attrs: attrs}); err != nil {
		t.Fatalf("setstat: %v", err)
	}
	l, err := fx.fs.Filelist(opReq("Stat", "/survival/t.txt"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	info := listNames(t, l)[0]
	if info.Mode().Perm() != 0o600 || info.ModTime().Unix() != 1_700_000_002 {
		t.Fatalf("after setstat: mode %v, mtime %v", info.Mode(), info.ModTime())
	}
	sent := fx.api.snapshot().setattrs
	if len(sent) != 1 || sent[0].Get("mode") != "600" || sent[0].Get("atime") != "1700000001" ||
		sent[0].Get("mtime") != "1700000002" || sent[0].Has("size") {
		t.Fatalf("setattr calls = %v", sent)
	}
}

func TestSetstatSizeOnClosedFileSendsSizeFirst(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/sz.txt", []byte("0123456789"))
	attrs := append(be64(4), be32(0o640)...)
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/sz.txt", Flags: attrSize | attrPerm, Attrs: attrs}); err != nil {
		t.Fatalf("setstat: %v", err)
	}
	sent := fx.api.snapshot().setattrs
	if len(sent) != 2 || sent[0].Get("size") != "4" || sent[0].Has("mode") || sent[1].Get("mode") != "640" || sent[1].Has("size") {
		t.Fatalf("setattr calls = %v, want size then mode", sent)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/sz.txt"); string(got) != "0123" {
		t.Fatalf("truncated file = %q, want 0123", got)
	}
}

func TestSetstatWithoutChangeAnswersLikeStat(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/n.txt", []byte("n"))
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/n.txt"}); err != nil {
		t.Fatalf("empty setstat: %v", err)
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/none"}); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("empty setstat on a missing file err = %v, want no such file", err)
	}
	if n := len(fx.api.snapshot().setattrs); n != 0 {
		t.Fatalf("empty setstat sent %d setattr calls", n)
	}
}

func TestSetstatOnVirtualFolders(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	set := func(p string, flags uint32, attrs []byte) error {
		return fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: p, Flags: flags, Attrs: attrs})
	}
	denied := []struct {
		p     string
		flags uint32
		attrs []byte
	}{
		{"/", attrPerm, be32(0o600)},
		{"/", attrModTime, be32(1, 2)},
		{"/_namespaces", attrSize, be64(0)},
		{"/_namespaces/" + otherNS, attrUIDGID, be32(0, 0)},
	}
	for _, d := range denied {
		if err := set(d.p, d.flags, d.attrs); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
			t.Errorf("setstat %s flags %#x: err = %v, want permission denied", d.p, d.flags, err)
		}
	}
	if err := set("/", 0, nil); err != nil {
		t.Errorf("empty setstat on the root: %v", err)
	}
	// A server's own folder is the game's data root: a mode or a size is
	// refused, the times and an empty setstat are not.
	for _, d := range []struct {
		flags uint32
		attrs []byte
	}{
		{attrPerm, be32(0o644)},
		{attrSize, be64(0)},
		{attrPerm | attrModTime, append(be32(0o644), be32(1, 2)...)},
	} {
		if err := set("/survival", d.flags, d.attrs); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
			t.Errorf("setstat on a server folder flags %#x: err = %v, want permission denied", d.flags, err)
		}
	}
	if err := set("/survival", attrModTime, be32(1, 2)); err != nil {
		t.Errorf("times setstat on a server folder: %v", err)
	}
	if err := set("/survival", 0, nil); err != nil {
		t.Errorf("empty setstat on a server folder: %v", err)
	}
	if n := len(fx.api.snapshot().setattrs); n != 1 {
		t.Errorf("setattr calls = %d, want 1 (only the times)", n)
	}
}

// The same rule holds on a target login, where the server's folder is "/".
func TestSetstatOnTargetServerFolderRefusesModeAndSize(t *testing.T) {
	fx := newFixture(t, &apiclient.Target{Namespace: testNS, Server: "survival"}, Options{}, testServers)
	set := func(flags uint32, attrs []byte) error {
		return fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/", Flags: flags, Attrs: attrs})
	}
	if err := set(attrPerm, be32(0o700)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("mode on the server folder err = %v, want permission denied", err)
	}
	if err := set(attrSize, be64(0)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("size on the server folder err = %v, want permission denied", err)
	}
	if err := set(attrModTime, be32(1, 2)); err != nil {
		t.Errorf("times on the server folder: %v", err)
	}
}

func TestSetstatOnReadOnlyServerIsDenied(t *testing.T) {
	no := false
	fx := newFixture(t, nil, Options{}, []apiclient.ServerRef{{Namespace: testNS, Server: "survival", Write: &no}})
	fx.api.seedFile(testNS, "survival", "/s.txt", []byte("s"))
	err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/s.txt", Flags: attrPerm, Attrs: be32(0o600)})
	if !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("setstat on a read-only server err = %v, want permission denied", err)
	}
	if n := len(fx.api.snapshot().setattrs); n != 0 {
		t.Fatalf("read-only server received %d setattr calls", n)
	}
}

// A file open for writing takes its size in the session at once, and its mode
// only after the commit, so the commit does not see the file change under it.
func TestSetstatOnOpenFileSizeNowModeAfterCommit(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/o.txt", []byte("0123456789"))
	w, err := fx.fs.Filewrite(openReq("/survival/o.txt", fxfWrite))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/o.txt", Flags: attrSize, Attrs: be64(4)}); err != nil {
		t.Fatalf("truncate open file: %v", err)
	}
	if st := fx.api.snapshot(); len(st.editTruncates) != 1 || st.editTruncates[0].Get("size") != "4" {
		t.Fatalf("edit truncates = %v, want size 4 at once", st.editTruncates)
	}
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/o.txt", Flags: attrPerm, Attrs: be32(0o640)}); err != nil {
		t.Fatalf("chmod open file: %v", err)
	}
	if n := len(fx.api.snapshot().setattrs); n != 0 {
		t.Fatalf("mode applied before the commit: %d setattr calls", n)
	}
	closeOrFail(t, w)
	if sent := fx.api.snapshot().setattrs; len(sent) != 1 || sent[0].Get("mode") != "640" {
		t.Fatalf("setattr after commit = %v, want mode 640", sent)
	}
	if got, _ := fx.api.fileData(testNS, "survival", "/o.txt"); string(got) != "0123" {
		t.Fatalf("committed file = %q, want 0123", got)
	}
}

// An open file's owner change goes to chown; its mode waits for the commit.
func TestSetstatOnOpenFileWithOwnerChownsNow(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/o2.txt", []byte("x"))
	w, err := fx.fs.Filewrite(openReq("/survival/o2.txt", fxfWrite))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	attrs := append(be32(65532, 65532), be32(0o600)...)
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/o2.txt", Flags: attrUIDGID | attrPerm, Attrs: attrs}); err != nil {
		t.Fatalf("owner and mode on open file: %v", err)
	}
	if n := len(fx.api.snapshot().chowns); n != 1 {
		t.Fatalf("chown calls = %d, want 1", n)
	}
	closeOrFail(t, w)
	if sent := fx.api.snapshot().setattrs; len(sent) != 1 || sent[0].Get("mode") != "600" {
		t.Fatalf("setattr after commit = %v, want mode 600", sent)
	}
}

func TestWriterSetAttrsAfterCloseIsRefused(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	w, err := fx.fs.Filewrite(openReq("/survival/c.txt", fxfWrite|fxfCreat))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	closeOrFail(t, w)
	size := int64(1)
	if err := w.(*writer).setAttrs(apiclient.Attrs{Size: &size}); err == nil {
		t.Fatal("setAttrs on a closed handle returned nil")
	}
}

func TestStatVFSRemoteFigures(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/f.txt", []byte("f"))
	st, err := fx.fs.StatVFS(opReq("StatVFS", "/survival/f.txt"))
	if err != nil {
		t.Fatalf("statvfs: %v", err)
	}
	if st.Bsize != 4096 || st.Frsize != 4096 || st.Blocks != 1000 || st.Bfree != 400 || st.Bavail != 300 ||
		st.Files != 100 || st.Ffree != 50 || st.Favail != 50 || st.Fsid != 42 || st.Namemax != 255 || st.Flag != statvfsNoSUID {
		t.Fatalf("statvfs = %+v", st)
	}
}

func TestStatVFSReadOnlyFlags(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/f.txt", []byte("f"))
	fx.api.setVolumeReadOnly(true)
	st, err := fx.fs.StatVFS(opReq("StatVFS", "/survival/f.txt"))
	if err != nil {
		t.Fatalf("read-only volume: %v", err)
	}
	if st.Flag&statvfsReadOnly == 0 {
		t.Fatalf("read-only volume: flag %#x lacks the read-only bit", st.Flag)
	}

	no := false
	fx2 := newFixture(t, nil, Options{}, []apiclient.ServerRef{{Namespace: testNS, Server: "survival", Write: &no}})
	fx2.api.seedFile(testNS, "survival", "/f.txt", []byte("f"))
	st, err = fx2.fs.StatVFS(opReq("StatVFS", "/survival/f.txt"))
	if err != nil {
		t.Fatalf("read-only server: %v", err)
	}
	if st.Flag&statvfsReadOnly == 0 {
		t.Fatalf("read-only server: flag %#x lacks the read-only bit", st.Flag)
	}
}

// Virtual folders have no volume: they answer fixed zeros without an API call.
func TestStatVFSVirtualFoldersAnswerZeros(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	for _, p := range []string{"/", "/_namespaces", "/_namespaces/" + otherNS} {
		st, err := fx.fs.StatVFS(opReq("StatVFS", p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if st.Blocks != 0 || st.Bsize != 4096 || st.Flag != statvfsReadOnly|statvfsNoSUID {
			t.Errorf("%s: statvfs = %+v", p, st)
		}
	}
	if n := fx.api.snapshot().statfsCalls; n != 0 {
		t.Fatalf("virtual folders made %d statfs calls", n)
	}
	// A server's top folder is a real volume.
	if st, err := fx.fs.StatVFS(opReq("StatVFS", "/survival")); err != nil || st.Blocks != 1000 {
		t.Fatalf("server folder statvfs = %+v, err %v", st, err)
	}
}

func TestStatVFSMissingAndHiddenPaths(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	if _, err := fx.fs.StatVFS(opReq("StatVFS", "/survival/none")); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("missing path err = %v, want no such file", err)
	}
	if _, err := fx.fs.StatVFS(opReq("StatVFS", "/survival/.gameplane-state")); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("hidden path err = %v, want no such file", err)
	}
}
