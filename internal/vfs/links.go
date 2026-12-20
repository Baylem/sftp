package vfs

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/pkg/sftp"
)

// symlink creates the link p pointing to target. A relative target is
// stored as given. An absolute target is an SFTP path: it must name a place
// in the same server and is stored relative to the link's folder, because
// the game reads links as plain paths in its own container. The agent
// refuses a target that would leave the server's folder.
func (f *FS) symlink(ctx context.Context, p, target string) error {
	loc, err := f.resolveWrite(ctx, p)
	if err != nil {
		return err
	}
	if target == "" {
		return sftp.ErrSSHFxBadMessage
	}
	if strings.HasPrefix(target, "/") {
		dst, err := f.resolve(ctx, target)
		if err != nil {
			return err
		}
		if !dst.sameServer(loc) {
			return sftp.ErrSSHFxOpUnsupported
		}
		rel, err := filepath.Rel(path.Dir("/"+loc.rest), "/"+dst.rest)
		if err != nil {
			return sftp.ErrSSHFxBadMessage
		}
		target = filepath.ToSlash(rel)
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
