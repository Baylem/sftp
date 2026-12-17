package vfs

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// Filelist serves List (directory listing) and Stat requests. Readlink is not
// supported.
func (f *FS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	ctx := r.Context()
	switch r.Method {
	case "List":
		loc, err := f.resolve(ctx, r.Filepath)
		if err != nil {
			return nil, err
		}
		infos, err := f.listLocation(ctx, loc)
		if err != nil {
			return nil, err
		}
		return infosToLister(infos), nil
	case "Stat":
		return f.stat(ctx, r.Filepath)
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

// Lstat answers Lstat requests. Symlinks are reported as themselves, which is
// what the API's stat does.
func (f *FS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	return f.stat(r.Context(), r.Filepath)
}

// stat returns a one-entry lister for p.
func (f *FS) stat(ctx context.Context, p string) (sftp.ListerAt, error) {
	loc, err := f.resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	info, err := f.statLocation(ctx, loc)
	if err != nil {
		return nil, err
	}
	return listerAt{info}, nil
}

// Filecmd handles Setstat, Rename, Mkdir, Rmdir and Remove. Link, Symlink and
// Readlink are refused.
func (f *FS) Filecmd(r *sftp.Request) error {
	ctx := r.Context()
	switch r.Method {
	case "Setstat":
		return f.setstat(ctx, r)
	case "Rename":
		return f.rename(ctx, r.Filepath, r.Target, false)
	case "Mkdir":
		return f.mkdir(ctx, r.Filepath)
	case "Rmdir":
		return f.rmdir(ctx, r.Filepath)
	case "Remove":
		return f.remove(ctx, r.Filepath)
	default:
		return sftp.ErrSSHFxOpUnsupported
	}
}

// PosixRename implements sftp.PosixRenameFileCmder. The POSIX extension
// replaces an existing target.
func (f *FS) PosixRename(r *sftp.Request) error {
	return f.rename(r.Context(), r.Filepath, r.Target, true)
}

// SSH_FILEXFER_ATTR_* bits of a Setstat request's attribute flags.
const (
	attrFlagSize   = 0x00000001
	attrFlagUIDGID = 0x00000002
)

// setstat accepts mode and time changes as no-ops, after checking the path
// exists. Owner changes (chown, chgrp) go to the API's chown, which allows
// only the game's ids and the agent's own; truncation through attributes is
// refused.
//
// The attribute flags come from r.Flags: for Setstat (and Fsetstat) pkg/sftp
// stores the packet's attribute flags there. r.AttrFlags() reads a private
// copy that only the library's own packet decoding fills since v1.13.13, so
// the owner is read from r.Attrs here too.
func (f *FS) setstat(ctx context.Context, r *sftp.Request) error {
	if r.Flags&attrFlagSize != 0 {
		return sftp.ErrSSHFxOpUnsupported
	}
	if r.Flags&attrFlagUIDGID != 0 {
		uid, gid, ok := ownerAttrs(r.Flags, r.Attrs)
		if !ok {
			// No ids in the request: nothing to change, refuse it.
			return sftp.ErrSSHFxPermissionDenied
		}
		return f.chown(ctx, r.Filepath, uid, gid)
	}
	loc, err := f.resolve(ctx, r.Filepath)
	if err != nil {
		return err
	}
	if loc.virtual() {
		return nil
	}
	if _, err := f.filesFor(loc).Stat(ctx, loc.rest); err != nil {
		return f.fail("setstat", err)
	}
	return nil
}

// ownerAttrs reads the uid and gid of a setstat attribute blob. The blob
// starts after the flags word: the size (8 bytes) comes first when set, then
// uid and gid (4 bytes each).
func ownerAttrs(flags uint32, attrs []byte) (uid, gid uint32, ok bool) {
	off := 0
	if flags&attrFlagSize != 0 {
		off = 8
	}
	if len(attrs) < off+8 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(attrs[off:]), binary.BigEndian.Uint32(attrs[off+4:]), true
}

// chown sets the owner and/or group of one entry. OpenSSH sends both ids,
// the unchanged one copied from its earlier stat, so only the id that differs
// from the current owner goes to the API: "chown 1000 world" on a folder in a
// group the agent may not set still works. Virtual folders and read-only
// servers are refused.
func (f *FS) chown(ctx context.Context, p string, uid, gid uint32) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	files := f.filesFor(loc)
	e, err := files.Stat(ctx, loc.rest)
	if err != nil {
		return f.fail("chown stat", err)
	}
	newUID, newGID := int64(uid), int64(gid)
	// OpenSSH chown and chgrp send back the id they leave alone as the stat
	// showed it. When that stat came from the listing cache and the owner has
	// changed since, an id equal to the shown one may be either the one left
	// alone or one the user asked for: refuse rather than guess. The entry is
	// dropped from the cache, so a retry stats the current owner and works.
	if servedUID, servedGID, ok := f.servedOwner(loc); ok && e.HasOwner &&
		((servedUID == uid && e.UID != uid) || (servedGID == gid && e.GID != gid)) {
		f.forget(loc)
		return sftp.ErrSSHFxFailure
	}
	if e.HasOwner {
		if e.UID == uid {
			newUID = -1
		}
		if e.GID == gid {
			newGID = -1
		}
	}
	if newUID < 0 && newGID < 0 {
		return nil
	}
	defer f.forget(loc)
	return f.fail("chown", files.Chown(ctx, loc.rest, newUID, newGID))
}

// rename moves from to to inside one server. Virtual nodes and the server root
// are refused, and so is a move between servers.
func (f *FS) rename(ctx context.Context, from, to string, overwrite bool) error {
	src, err := f.resolveWrite(ctx, from)
	if err != nil {
		return err
	}
	dst, err := f.resolveWrite(ctx, to)
	if err != nil {
		return err
	}
	if !src.sameServer(dst) {
		return sftp.ErrSSHFxOpUnsupported
	}
	defer f.forget(src)
	defer f.forget(dst)
	return f.fail("rename", f.filesFor(src).Rename(ctx, src.rest, dst.rest, overwrite))
}

// mkdir creates a directory. An existing path, file or directory, is an error.
func (f *FS) mkdir(ctx context.Context, p string) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	files := f.filesFor(loc)
	_, err = files.Stat(ctx, loc.rest)
	switch {
	case err == nil:
		return failure("file exists")
	case !errors.Is(err, apiclient.ErrNotFound):
		return f.fail("mkdir", err)
	}
	defer f.forget(loc)
	return f.fail("mkdir", files.Mkdir(ctx, loc.rest))
}

// rmdir removes an empty directory. A non-empty directory fails, because the
// API delete is never recursive.
func (f *FS) rmdir(ctx context.Context, p string) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	files := f.filesFor(loc)
	e, err := files.Stat(ctx, loc.rest)
	if err != nil {
		return f.fail("rmdir", err)
	}
	if !e.Dir {
		return failure("not a directory")
	}
	defer f.forget(loc)
	err = files.DeleteDir(ctx, loc.rest)
	switch {
	case errors.Is(err, apiclient.ErrExists):
		// Replaced by a file since the stat above.
		return failure("not a directory")
	case err != nil:
		return f.fail("rmdir", err)
	}
	return nil
}

// remove deletes a file. A directory is refused; use Rmdir for those. A path
// this connection listed recently is checked against that listing instead of
// a stat call, so removing many files (a globbed "rm *") costs one API call
// per file.
func (f *FS) remove(ctx context.Context, p string) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	files := f.filesFor(loc)
	isDir := false
	if info, ok := f.cachedInfo(loc, removeCacheTTL); ok {
		isDir = info.IsDir()
	} else {
		e, err := files.Stat(ctx, loc.rest)
		if err != nil {
			return f.fail("remove", err)
		}
		isDir = e.Dir
	}
	if isDir {
		return failure("is a directory")
	}
	defer f.forget(loc)
	err = files.DeleteFile(ctx, loc.rest)
	switch {
	case errors.Is(err, apiclient.ErrExists):
		// Replaced by a folder since the listing or stat above.
		return failure("is a directory")
	case err != nil:
		return f.fail("remove", err)
	}
	return nil
}
