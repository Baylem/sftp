package vfs

import (
	"context"
	"errors"
	"io"
	"strconv"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/GameplanePanel/gameplane/sftp/internal/sftpext"
	"github.com/pkg/sftp"
)

// copyChunk is the size of one copy-data step.
const copyChunk = 256 << 10

// Ext returns the handler of the OpenSSH extensions pkg/sftp does not know
// (package sftpext).
func (f *FS) Ext() sftpext.Handler { return extHandler{f} }

type extHandler struct{ f *FS }

// Fsync flushes a file open for writing on this connection. A file open only
// for reading has nothing to flush.
func (x extHandler) Fsync(ctx context.Context, p string) error {
	loc, err := x.f.resolve(ctx, p)
	if err != nil {
		return err
	}
	if w := x.f.writerFor(loc); w != nil {
		return w.Sync()
	}
	return nil
}

func (x extHandler) StatVFS(ctx context.Context, p string) (*sftp.StatVFS, error) {
	return x.f.statVFS(ctx, p)
}

// Lsetstat is setstat on the entry itself: a symbolic link at the end of the
// path is changed, not its target (the agent's nofollow), its owner included.
func (x extHandler) Lsetstat(ctx context.Context, p string, flags uint32, attrs []byte) error {
	return x.f.setstatPath(ctx, p, flags, attrs, true)
}

// CopyData copies a range of src into dst, a file open for writing on this
// connection (copy-data, the "cp" of OpenSSH's sftp client). The bytes pass
// through this server; the destination still changes only at its close.
func (x extHandler) CopyData(ctx context.Context, src string, srcOff, length uint64, dst string, dstOff uint64) error {
	f := x.f
	if srcOff > maxOffset || dstOff > maxOffset || length > maxOffset {
		return sftp.ErrSSHFxBadMessage
	}
	dloc, err := f.resolve(ctx, dst)
	if err != nil {
		return err
	}
	w := f.writerFor(dloc)
	if w == nil {
		return failure("destination not open for writing")
	}
	sloc, err := f.resolve(ctx, src)
	if err != nil {
		return err
	}
	if sloc.kind != kindRemote {
		return failure("is a directory")
	}
	var r io.Reader
	if sw := f.writerFor(sloc); sw != nil {
		r = io.NewSectionReader(sw, int64(srcOff), maxOffset)
	} else {
		body, err := f.filesFor(sloc).Download(ctx, sloc.rest, int64(srcOff))
		switch {
		case errors.Is(err, apiclient.ErrBadOffset):
			body = io.NopCloser(eofReader{})
		case err != nil:
			return f.fail("copy", err)
		}
		defer func() { _ = body.Close() }()
		r = body
	}
	if length > 0 {
		r = io.LimitReader(r, int64(length))
	}
	buf := make([]byte, copyChunk)
	off := int64(dstOff)
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			if _, err := w.WriteAt(buf[:n], off); err != nil {
				return err
			}
			off += int64(n)
		}
		switch {
		case rerr == nil:
		case errors.Is(rerr, io.EOF), errors.Is(rerr, io.ErrUnexpectedEOF):
			return nil
		default:
			return f.fail("copy", rerr)
		}
	}
}

// maxOffset bounds offsets and lengths from the wire to int64.
const maxOffset = 1<<63 - 1

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// HomeDirectory is "/" for every session: the server list of a tree login,
// or the server's own folder for a login with a target.
func (x extHandler) HomeDirectory() string { return "/" }

func (x extHandler) UserName(uid uint32) string  { return ownerName(uid) }
func (x extHandler) GroupName(gid uint32) string { return ownerName(gid) }

// ownerName names the ids every Gameplane volume has; "" otherwise, which
// clients show as the number.
func ownerName(id uint32) string {
	switch id {
	case 0:
		return "root"
	case agentID, legacyAgentID:
		return "gameplane"
	}
	return ""
}

// agentID is the uid and gid of the Gameplane agent, the owner of what SFTP
// uploads ("gameplane" in leet). Agents before it ran as legacyAgentID.
const (
	agentID       = 643143
	legacyAgentID = 65532
)

// LookupUserName implements sftp.NameLookupFileLister for "ls -l".
func (f *FS) LookupUserName(uid string) string { return lookupName(uid) }

// LookupGroupName implements sftp.NameLookupFileLister for "ls -l".
func (f *FS) LookupGroupName(gid string) string { return lookupName(gid) }

func lookupName(s string) string {
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return s
	}
	if n := ownerName(uint32(id)); n != "" {
		return n
	}
	return s
}
