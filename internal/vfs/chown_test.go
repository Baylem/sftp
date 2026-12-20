package vfs

import (
	"encoding/binary"
	"errors"
	"net/http"
	"syscall"
	"testing"

	"github.com/pkg/sftp"
)

// chownReq is the Setstat OpenSSH sends for chown and chgrp: the UIDGID flag
// with both ids, the unchanged one copied from its stat.
func chownReq(p string, uid, gid uint32) *sftp.Request {
	attrs := make([]byte, 8)
	binary.BigEndian.PutUint32(attrs, uid)
	binary.BigEndian.PutUint32(attrs[4:], gid)
	return &sftp.Request{Method: "Setstat", Filepath: p, Flags: attrUIDGID, Attrs: attrs}
}

func TestOwnerAttrs(t *testing.T) {
	blob := []byte{0, 0, 0, 0, 0, 0, 0, 9, 0, 0, 3, 232, 0, 0, 0xff, 0xdc}
	if uid, gid, ok := ownerAttrs(attrSize|attrUIDGID, blob); !ok || uid != 1000 || gid != 65500 {
		t.Fatalf("after size: %d %d %v", uid, gid, ok)
	}
	if uid, gid, ok := ownerAttrs(attrUIDGID, blob[8:]); !ok || uid != 1000 || gid != 65500 {
		t.Fatalf("alone: %d %d %v", uid, gid, ok)
	}
	if _, _, ok := ownerAttrs(attrUIDGID, blob[:7]); ok {
		t.Fatal("short blob accepted")
	}
	// A size above the signed 64-bit range is malformed, so no owner is read.
	huge := append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, blob[8:]...)
	if _, _, ok := ownerAttrs(attrSize|attrUIDGID, huge); ok {
		t.Fatal("size above MaxInt64 accepted")
	}
}

func TestStatReportsOwner(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/world")
	fx.api.setOwner(testNS, "survival", "/world", 1000, 0)
	fx.api.seedFile(testNS, "survival", "/old.txt", []byte("x"))
	l, err := fx.fs.Filelist(opReq("Stat", "/survival/world"))
	if err != nil {
		t.Fatal(err)
	}
	infos := listNames(t, l)
	st, ok := infos[0].Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 1000 || st.Gid != 0 {
		t.Fatalf("owner not reported: %#v", infos[0].Sys())
	}
	// An agent that sends no owner keeps Sys nil: pkg/sftp then sends none.
	l, err = fx.fs.Filelist(opReq("Stat", "/survival/old.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if sys := listNames(t, l)[0].Sys(); sys != nil {
		t.Fatalf("owner invented: %#v", sys)
	}
}

func TestChownSendsOnlyChangedID(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/world")
	fx.api.setOwner(testNS, "survival", "/world", 65532, 0)
	// "chown 1000 world": the root group (not allowed) is unchanged, so only
	// the uid goes to the API and the call succeeds.
	if err := fx.fs.Filecmd(chownReq("/survival/world", 1000, 0)); err != nil {
		t.Fatalf("chown: %v", err)
	}
	// Setting what is already there makes no call.
	if err := fx.fs.Filecmd(chownReq("/survival/world", 1000, 0)); err != nil {
		t.Fatalf("no-op chown: %v", err)
	}
	chowns := fx.api.snapshot().chowns
	if len(chowns) != 1 || chowns[0].Get("uid") != "1000" || chowns[0].Has("gid") || chowns[0].Get("path") != "/world" {
		t.Fatalf("chown calls = %v", chowns)
	}
}

func TestChownRefusals(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/s.txt", []byte("s"))
	fx.api.setOwner(testNS, "survival", "/s.txt", 65532, 65532)
	if err := fx.fs.Filecmd(chownReq("/survival/s.txt", 0, 65532)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("chown to root err = %v, want permission denied", err)
	}
	if err := fx.fs.Filecmd(chownReq("/survival", 1000, 1000)); !errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		t.Errorf("chown server folder err = %v, want permission denied", err)
	}
	if err := fx.fs.Filecmd(chownReq("/survival/none", 1000, 1000)); !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("chown missing err = %v, want no such file", err)
	}
	fx.api.setChownFail(http.StatusNotImplemented)
	if err := fx.fs.Filecmd(chownReq("/survival/s.txt", 1000, 65532)); !errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
		t.Errorf("chown where off err = %v, want op unsupported", err)
	}
}

// chgrp after a listing must not put back an owner that changed since: the
// uid OpenSSH sends back is the stale one the cached stat showed it. The
// request is ambiguous, so it fails, and the retry (with a fresh stat) works.
func TestChgrpKeepsOwnerChangedAfterListing(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/world")
	fx.api.seedFile(testNS, "survival", "/world/level.dat", []byte("x"))
	fx.api.setOwner(testNS, "survival", "/world/level.dat", 65532, 65532)
	if _, err := fx.fs.Filelist(opReq("List", "/survival/world")); err != nil {
		t.Fatal(err)
	}
	// Another session gives the file to the game after the listing.
	fx.api.setOwner(testNS, "survival", "/world/level.dat", 1000, 65532)
	l, err := fx.fs.Filelist(opReq("Stat", "/survival/world/level.dat"))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := listNames(t, l)[0].Sys().(*syscall.Stat_t); !ok || st.Uid != 65532 {
		t.Fatalf("stat not answered from the listing: %#v", listNames(t, l)[0].Sys())
	}
	// "chgrp 1000 level.dat" sends the uid it was shown.
	if err := fx.fs.Filecmd(chownReq("/survival/world/level.dat", 65532, 1000)); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("ambiguous chgrp err = %v, want failure", err)
	}
	if chowns := fx.api.snapshot().chowns; len(chowns) != 0 {
		t.Fatalf("ambiguous chgrp sent %v", chowns)
	}
	// The retry stats the current owner and sends it back.
	l, err = fx.fs.Filelist(opReq("Stat", "/survival/world/level.dat"))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := listNames(t, l)[0].Sys().(*syscall.Stat_t); !ok || st.Uid != 1000 {
		t.Fatalf("retry stat still cached: %#v", listNames(t, l)[0].Sys())
	}
	if err := fx.fs.Filecmd(chownReq("/survival/world/level.dat", 1000, 1000)); err != nil {
		t.Fatalf("chgrp retry: %v", err)
	}
	chowns := fx.api.snapshot().chowns
	if len(chowns) != 1 || chowns[0].Has("uid") || chowns[0].Get("gid") != "1000" {
		t.Fatalf("chown calls = %v, want only gid=1000", chowns)
	}
}

// Without a cached stat answer the requested ids are compared with the
// current owner only, so chown back to an earlier owner still works.
func TestChownAfterFreshStatSendsID(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedFile(testNS, "survival", "/s.txt", []byte("s"))
	fx.api.setOwner(testNS, "survival", "/s.txt", 1000, 65532)
	if _, err := fx.fs.Filelist(opReq("Stat", "/survival/s.txt")); err != nil {
		t.Fatal(err)
	}
	if err := fx.fs.Filecmd(chownReq("/survival/s.txt", 65532, 65532)); err != nil {
		t.Fatalf("chown: %v", err)
	}
	chowns := fx.api.snapshot().chowns
	if len(chowns) != 1 || chowns[0].Get("uid") != "65532" || chowns[0].Has("gid") {
		t.Fatalf("chown calls = %v, want only uid=65532", chowns)
	}
}

// chgrp back to the listed group after another session changed it is the same
// ambiguous request (here on the group): it fails instead of reporting success
// without a change.
func TestChgrpToListedGroupAfterChangeFails(t *testing.T) {
	fx := newFixture(t, nil, Options{}, testServers)
	fx.api.seedDir(testNS, "survival", "/world")
	fx.api.seedFile(testNS, "survival", "/world/level.dat", []byte("x"))
	fx.api.setOwner(testNS, "survival", "/world/level.dat", 65532, 1000)
	if _, err := fx.fs.Filelist(opReq("List", "/survival/world")); err != nil {
		t.Fatal(err)
	}
	fx.api.setOwner(testNS, "survival", "/world/level.dat", 65532, 65532)
	l, err := fx.fs.Filelist(opReq("Stat", "/survival/world/level.dat"))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := listNames(t, l)[0].Sys().(*syscall.Stat_t); !ok || st.Gid != 1000 {
		t.Fatalf("stat not answered from the listing: %#v", listNames(t, l)[0].Sys())
	}
	if err := fx.fs.Filecmd(chownReq("/survival/world/level.dat", 65532, 1000)); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("ambiguous chgrp err = %v, want failure", err)
	}
	if chowns := fx.api.snapshot().chowns; len(chowns) != 0 {
		t.Fatalf("ambiguous chgrp sent %v", chowns)
	}
}
