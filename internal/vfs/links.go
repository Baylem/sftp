package vfs

import (
	"context"
	"errors"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// symlink creates the link p pointing to target. The target is stored as
// given; the agent resolves it inside the server's folder whenever it
// follows it, so "/x" means the server's own /x.
func (f *FS) symlink(ctx context.Context, p, target string) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	if target == "" {
		return sftp.ErrSSHFxBadMessage
	}
	defer f.forget(loc)
	return f.fail("symlink", f.filesFor(loc).Symlink(ctx, loc.rest, target))
}

// link creates the hard link p to the existing file target, in the same
// server.
func (f *FS) link(ctx context.Context, p, target string) error {
	dst, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	src, err := f.resolveWrite(ctx, target)
	if err != nil {
		return err
	}
	if !src.sameServer(dst) {
		return sftp.ErrSSHFxOpUnsupported
	}
	defer f.forget(dst)
	err = f.filesFor(dst).Link(ctx, dst.rest, src.rest)
	if errors.Is(err, apiclient.ErrExists) {
		return failure("file exists or is a directory")
	}
	return f.fail("link", err)
}

// Readlink implements sftp.ReadlinkFileLister.
func (f *FS) Readlink(p string) (string, error) {
	ctx := context.Background()
	loc, err := f.resolve(ctx, p)
	if err != nil {
		return "", err
	}
	if loc.kind != kindRemote {
		return "", failure("not a link")
	}
	target, err := f.filesFor(loc).Readlink(ctx, loc.rest)
	if errors.Is(err, apiclient.ErrExists) {
		return "", failure("not a link")
	}
	if err != nil {
		return "", f.fail("readlink", err)
	}
	return target, nil
}
