package vfs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// lsetstat changes a link itself (nofollow), setstat its target.
func TestLsetstatChangesTheLinkNotTheTarget(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/t.txt", []byte("target"))
	fx.api.seedSymlink(testNS, "survival", "/l", "t.txt")
	before := fx.api.modTime(testNS, "survival", "/t.txt")

	if err := fx.fs.Ext().Lsetstat(context.Background(), "/survival/l", attrModTime, be32(1000, 2000)); err != nil {
		t.Fatalf("Lsetstat: %v", err)
	}
	if got := fx.api.modTime(testNS, "survival", "/l").Unix(); got != 2000 {
		t.Errorf("link mtime = %d, want 2000", got)
	}
	if got := fx.api.modTime(testNS, "survival", "/t.txt"); !got.Equal(before) {
		t.Errorf("lsetstat changed the target's mtime to %v", got)
	}
	if target, ok := fx.api.linkTarget(testNS, "survival", "/l"); !ok || target != "t.txt" {
		t.Errorf("the link is now %q (link %v), want a link to t.txt", target, ok)
	}

	// A plain setstat goes through the link to the target.
	err := fx.fs.Filecmd(&sftp.Request{Method: "Setstat", Filepath: "/survival/l", Flags: attrModTime, Attrs: be32(3000, 4000)})
	if err != nil {
		t.Fatalf("Setstat: %v", err)
	}
	if got := fx.api.modTime(testNS, "survival", "/t.txt").Unix(); got != 4000 {
		t.Errorf("target mtime = %d, want 4000", got)
	}
	if got := fx.api.modTime(testNS, "survival", "/l").Unix(); got != 2000 {
		t.Errorf("setstat changed the link's own mtime to %d", got)
	}

	sent := fx.api.snapshot().setattrs
	if len(sent) != 2 || sent[0].Get("nofollow") != "true" || sent[1].Has("nofollow") {
		t.Fatalf("setattr calls = %v, want nofollow=true for lsetstat only", sent)
	}
}

// A read through a link returns the whole target, not as many bytes as the
// link's own size.
func TestReadThroughSymlinkReturnsWholeTarget(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	content := []byte("0123456789 a file much longer than its link's target")
	fx.api.seedFile(testNS, "survival", "/data.txt", content)
	fx.api.seedSymlink(testNS, "survival", "/l", "data.txt")

	r, err := fx.fs.Fileread(opReq("Get", "/survival/l"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer closeOrFail(t, r)
	buf := make([]byte, len(content)+16)
	n, err := r.ReadAt(buf, 0)
	if n != len(content) || string(buf[:n]) != string(content) || (err != nil && !errors.Is(err, io.EOF)) {
		t.Fatalf("ReadAt = %d %q %v, want the whole %d bytes", n, buf[:n], err, len(content))
	}
}

// Writing to a link changes the target; the link stays a link.
func TestWriteThroughSymlinkChangesTargetAndKeepsLink(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/target.txt", []byte("old content"))
	fx.api.seedSymlink(testNS, "survival", "/link.txt", "target.txt")

	w, err := fx.fs.Filewrite(openReq("/survival/link.txt", fxfWrite|fxfCreat|fxfTrunc))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := w.WriteAt([]byte("new"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	closeOrFail(t, w)
	if got, ok := fx.api.fileData(testNS, "survival", "/target.txt"); !ok || string(got) != "new" {
		t.Fatalf("target = %q (%v), want new", got, ok)
	}
	if target, ok := fx.api.linkTarget(testNS, "survival", "/link.txt"); !ok || target != "target.txt" {
		t.Fatalf("link = %q (link %v), want it to stay a link to target.txt", target, ok)
	}

	// Without truncation the open keeps the target's content.
	w, err = fx.fs.Filewrite(openReq("/survival/link.txt", fxfWrite))
	if err != nil {
		t.Fatalf("open without truncation: %v", err)
	}
	if _, err := w.WriteAt([]byte("N"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	closeOrFail(t, w)
	if got, _ := fx.api.fileData(testNS, "survival", "/target.txt"); string(got) != "New" {
		t.Fatalf("target after a partial rewrite = %q, want New", got)
	}
	if _, ok := fx.api.linkTarget(testNS, "survival", "/link.txt"); !ok {
		t.Fatal("the link was replaced by a file")
	}
}

// An absolute symlink target is an SFTP path in the same server; the API gets
// it relative to the link's folder. Another server's path is unsupported.
func TestSymlinkAbsoluteTargetBecomesRelative(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/a/b")
	fx.api.seedFile(testNS, "survival", "/world/x", []byte("x"))
	link := func(linkPath, target string) error {
		// pkg/sftp: Filepath is the target as sent, Target the new link.
		return fx.fs.Filecmd(&sftp.Request{Method: "Symlink", Filepath: target, Target: linkPath})
	}
	for _, c := range []struct{ link, target, stored string }{
		{"/survival/a/b/l", "/survival/world/x", "../../world/x"},
		{"/survival/l2", "/survival/world/x", "world/x"},
		{"/survival/a/l3", "/survival/a/b", "b"},
		// A relative target goes to the agent unchanged.
		{"/survival/a/b/r", "../../world/x", "../../world/x"},
		{"/survival/a/b/r2", "x", "x"},
	} {
		if err := link(c.link, c.target); err != nil {
			t.Fatalf("symlink %s -> %s: %v", c.link, c.target, err)
		}
		if got, err := fx.fs.Readlink(c.link); err != nil || got != c.stored {
			t.Errorf("symlink %s -> %s stored %q (%v), want %q", c.link, c.target, got, err, c.stored)
		}
	}
	// Reading through the rewritten link reaches the target.
	r, err := fx.fs.Fileread(opReq("Get", "/survival/a/b/l"))
	if err != nil {
		t.Fatalf("open through the link: %v", err)
	}
	buf := make([]byte, 4)
	if n, err := r.ReadAt(buf, 0); n != 1 || string(buf[:n]) != "x" || (err != nil && !errors.Is(err, io.EOF)) {
		t.Errorf("read through the link = %d %q %v, want x", n, buf[:n], err)
	}
	closeOrFail(t, r)

	before := len(fx.api.snapshot().symlinks)
	for _, c := range []struct {
		name, link, target string
		want               error
	}{
		{"another server", "/survival/o", "/_namespaces/" + otherNS + "/modded/x", sftp.ErrSSHFxOpUnsupported},
		{"the server folder", "/survival/o", "/survival", sftp.ErrSSHFxOpUnsupported},
		{"the tree root", "/survival/o", "/", sftp.ErrSSHFxOpUnsupported},
		{"an unknown server", "/survival/o", "/nosuch/x", sftp.ErrSSHFxNoSuchFile},
		{"a reserved name", "/survival/o", "/survival/.gameplane-mods.json", sftp.ErrSSHFxNoSuchFile},
	} {
		if err := link(c.link, c.target); !errors.Is(err, c.want) {
			t.Errorf("symlink to %s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if fx.api.has(testNS, "survival", "/o") {
		t.Error("a refused symlink was created")
	}
	if n := len(fx.api.snapshot().symlinks); n != before {
		t.Errorf("refused symlinks reached the API: %d calls, want %d", n, before)
	}
}

// On a target login the server's folder is "/": an absolute target is a path
// in that server.
func TestSymlinkAbsoluteTargetOnTargetLogin(t *testing.T) {
	fx := newFixture(t, &apiclient.Target{Namespace: testNS, Server: "survival"}, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/a")
	fx.api.seedFile(testNS, "survival", "/world/x", []byte("x"))
	if err := fx.fs.Filecmd(&sftp.Request{Method: "Symlink", Filepath: "/world/x", Target: "/a/l"}); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got, err := fx.fs.Readlink("/a/l"); err != nil || got != "../world/x" {
		t.Fatalf("stored %q (%v), want ../world/x", got, err)
	}
}

// The file system's reserved list is the agent's, and each prefix is hidden
// from reads and refused for writes.
func TestReservedPrefixesMatchFakeAndAreEnforced(t *testing.T) {
	if !reflect.DeepEqual(reservedPrefixes, fakeReservedPrefixes) {
		t.Fatalf("reservedPrefixes = %v, the fake's list is %v", reservedPrefixes, fakeReservedPrefixes)
	}
	fx := newFixture(t, nil, Options{}, testServers)
	ctx := context.Background()
	for _, p := range reservedPrefixes {
		name := "/survival/" + p + "x"
		if !fakeReserved(name) {
			t.Errorf("fakeReserved(%q) = false, want true", name)
		}
		if _, err := fx.fs.resolve(ctx, name); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
			t.Errorf("resolve(%q) err = %v, want no such file", name, err)
		}
		if _, err := fx.fs.resolveWrite(ctx, name); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
			t.Errorf("resolveWrite(%q) err = %v, want permission denied", name, err)
		}
		// A reserved component below a folder counts too.
		deep := "/survival/d/" + p + "x/f"
		if _, err := fx.fs.resolve(ctx, deep); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
			t.Errorf("resolve(%q) err = %v, want no such file", deep, err)
		}
	}
	// Near misses are plain names.
	for _, name := range []string{"/survival/.gameplan", "/survival/.uploads", "/survival/.write", "/survival/.env"} {
		if _, err := fx.fs.resolve(ctx, name); err != nil {
			t.Errorf("resolve(%q) = %v, want ok", name, err)
		}
		if _, err := fx.fs.resolveWrite(ctx, name); err != nil {
			t.Errorf("resolveWrite(%q) = %v, want ok", name, err)
		}
	}
}

// The fake refuses a ".." component like the agent, instead of clamping it
// at the root.
func TestFakeRefusesDotDotPaths(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/b", []byte("b"))
	for _, p := range []string{"/a/../b", "/../b", "..", "/a/.."} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.api.srv.URL+"/servers/survival/files/stat?path="+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := fx.api.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || string(body) != "path escapes root\n" {
			t.Errorf("stat path=%s: %d %q, want 400 path escapes root", p, resp.StatusCode, body)
		}
	}
}

// A link whose target is missing: stat answers no such file (stat(2) ENOENT),
// lstat the link itself, and a write through it is refused as an escape from
// the root (the agent keeps the link and its walk refuses it), nothing created.
func TestDanglingLinkStatLstatAndWrite(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedSymlink(testNS, "survival", "/dang", "nowhere.txt")

	if _, err := fx.fs.Filelist(opReq("Stat", "/survival/dang")); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Fatalf("stat through a dangling link err = %v, want no such file", err)
	}
	l, err := fx.fs.Lstat(opReq("Lstat", "/survival/dang"))
	if err != nil {
		t.Fatalf("lstat of a dangling link: %v", err)
	}
	if info := listNames(t, l)[0]; info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("lstat mode %v, want a symbolic link", info.Mode())
	}

	if _, err := fx.fs.Filewrite(openReq("/survival/dang", fxfWrite|fxfCreat|fxfTrunc)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("write through a dangling link err = %v, want permission denied", err)
	}
	if fx.api.has(testNS, "survival", "/nowhere.txt") || fx.api.openSessions() != 0 {
		t.Fatal("a refused write created the target or left a session")
	}
	if target, ok := fx.api.linkTarget(testNS, "survival", "/dang"); !ok || target != "nowhere.txt" {
		t.Fatalf("the link is now %q (link %v), want it unchanged", target, ok)
	}
}

// lsetstat with an owner compares and changes the link's own owner
// (nofollow=true); a plain chown compares its target's owner and follows.
func TestLsetstatChownChangesTheLink(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/t.txt", []byte("target"))
	fx.api.setOwner(testNS, "survival", "/t.txt", 1000, 0)
	fx.api.seedSymlink(testNS, "survival", "/l", "t.txt")
	fx.api.setOwner(testNS, "survival", "/l", 65532, 0)

	// The target already has uid 1000: comparing with it would send nothing.
	if err := fx.fs.Ext().Lsetstat(context.Background(), "/survival/l", attrUIDGID, be32(1000, 0)); err != nil {
		t.Fatalf("Lsetstat: %v", err)
	}
	sent := fx.api.snapshot().chowns
	if len(sent) != 1 || sent[0].Get("nofollow") != "true" || sent[0].Get("uid") != "1000" || sent[0].Has("gid") {
		t.Fatalf("chown calls = %v, want one uid=1000 nofollow=true", sent)
	}
	if got := fx.api.ownerOf(testNS, "survival", "/l"); got != [2]uint32{1000, 0} {
		t.Errorf("link owner = %v, want [1000 0]", got)
	}
	if got := fx.api.ownerOf(testNS, "survival", "/t.txt"); got != [2]uint32{1000, 0} {
		t.Errorf("lsetstat changed the target's owner to %v", got)
	}

	// A plain chown follows: the target's uid 1000 is compared, so asking
	// for 65532 sends it without nofollow.
	if err := fx.fs.Filecmd(chownReq("/survival/l", 65532, 0)); err != nil {
		t.Fatalf("chown: %v", err)
	}
	sent = fx.api.snapshot().chowns
	if len(sent) != 2 || sent[1].Has("nofollow") || sent[1].Get("uid") != "65532" {
		t.Fatalf("chown calls = %v, want a second uid=65532 without nofollow", sent)
	}
	if got := fx.api.ownerOf(testNS, "survival", "/t.txt"); got != [2]uint32{65532, 0} {
		t.Errorf("target owner = %v, want [65532 0]", got)
	}
	if got := fx.api.ownerOf(testNS, "survival", "/l"); got != [2]uint32{1000, 0} {
		t.Errorf("chown changed the link's own owner to %v", got)
	}
}
