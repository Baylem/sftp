package sftpext

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"

	"github.com/pkg/sftp"
)

// decoder reads SFTP wire values; ok turns false on the first short read.
type decoder struct {
	b  []byte
	ok bool
}

func newDecoder(b []byte) decoder { return decoder{b: b, ok: true} }

func (d *decoder) u32() uint32 {
	if !d.ok || len(d.b) < 4 {
		d.ok = false
		return 0
	}
	v := binary.BigEndian.Uint32(d.b)
	d.b = d.b[4:]
	return v
}

func (d *decoder) u64() uint64 {
	if !d.ok || len(d.b) < 8 {
		d.ok = false
		return 0
	}
	v := binary.BigEndian.Uint64(d.b)
	d.b = d.b[8:]
	return v
}

func (d *decoder) str() string {
	n := d.u32()
	if !d.ok || uint64(len(d.b)) < uint64(n) {
		d.ok = false
		return ""
	}
	v := string(d.b[:n])
	d.b = d.b[n:]
	return v
}

// encoder builds one packet body (type byte first).
type encoder struct{ b []byte }

func (e *encoder) byte(v byte)  { e.b = append(e.b, v) }
func (e *encoder) u32(v uint32) { e.b = binary.BigEndian.AppendUint32(e.b, v) }
func (e *encoder) u64(v uint64) { e.b = binary.BigEndian.AppendUint64(e.b, v) }
func (e *encoder) str(v string) {
	e.u32(wireLen(len(v)))
	e.b = append(e.b, v...)
}

// wireLen converts a length for the wire. Packets stay far below 4 GiB.
func wireLen(n int) uint32 {
	if n < 0 || n > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}

// packet returns the body with its length prefix.
func (e *encoder) packet() []byte {
	out := make([]byte, 4, 4+len(e.b))
	binary.BigEndian.PutUint32(out, wireLen(len(e.b)))
	return append(out, e.b...)
}

// status builds an SSH_FXP_STATUS answer for err.
func status(id uint32, err error) []byte {
	code, msg := statusOf(err)
	var e encoder
	e.byte(fxpStatus)
	e.u32(id)
	e.u32(code)
	e.str(msg)
	e.str("")
	return e.packet()
}

// statusOf maps an error to a status code and message. pkg/sftp's status
// errors keep their code; any other error is a failure carrying its text,
// which the file system keeps free of internal detail.
func statusOf(err error) (uint32, string) {
	switch {
	case err == nil:
		return fxOK, "OK"
	case errors.Is(err, sftp.ErrSSHFxEOF), errors.Is(err, io.EOF):
		return fxEOF, "EOF"
	case errors.Is(err, sftp.ErrSSHFxNoSuchFile):
		return fxNoSuchFile, "No such file"
	case errors.Is(err, sftp.ErrSSHFxPermissionDenied):
		return fxPermission, "Permission denied"
	case errors.Is(err, sftp.ErrSSHFxBadMessage):
		return fxBadMessage, "Bad message"
	case errors.Is(err, sftp.ErrSSHFxConnectionLost):
		return fxConnLost, "Connection lost"
	case errors.Is(err, sftp.ErrSSHFxOpUnsupported):
		return fxOpUnsupported, "Operation unsupported"
	default:
		msg := err.Error()
		if i := strings.Index(msg, ": "+sftp.ErrSSHFxFailure.Error()); i > 0 {
			msg = msg[:i]
		}
		return fxFailure, msg
	}
}

// answer performs one extended request and builds its reply.
func (s *Session) answer(id uint32, name string, d decoder) []byte {
	ctx := s.ctx
	switch name {
	case "limits@openssh.com":
		var e encoder
		e.byte(fxpExtendedReply)
		e.u32(id)
		e.u64(MaxPacket)
		e.u64(MaxReadLen)
		e.u64(MaxWriteLen)
		e.u64(0) // no limit on open handles
		return e.packet()
	case "fsync@openssh.com":
		p, err := s.handleArg(&d)
		if err != nil {
			return status(id, err)
		}
		return status(id, s.h.Fsync(ctx, p))
	case "fstatvfs@openssh.com":
		p, err := s.handleArg(&d)
		if err != nil {
			return status(id, err)
		}
		st, err := s.h.StatVFS(ctx, p)
		if err != nil {
			return status(id, err)
		}
		return statvfsReply(id, st)
	case "lsetstat@openssh.com":
		p := d.str()
		flags := d.u32()
		if !d.ok {
			return status(id, sftp.ErrSSHFxBadMessage)
		}
		return status(id, s.h.Lsetstat(ctx, cleanPath(p), flags, d.b))
	case "expand-path@openssh.com":
		p := d.str()
		if !d.ok {
			return status(id, sftp.ErrSSHFxBadMessage)
		}
		return nameReply(id, s.expand(p))
	case "home-directory":
		_ = d.str() // the user name; there is one home per session
		return nameReply(id, s.h.HomeDirectory())
	case "copy-data":
		src, err := s.handleArg(&d)
		if err != nil {
			return status(id, err)
		}
		srcOff, length := d.u64(), d.u64()
		dst, err := s.handleArg(&d)
		if err != nil {
			return status(id, err)
		}
		dstOff := d.u64()
		if !d.ok {
			return status(id, sftp.ErrSSHFxBadMessage)
		}
		return status(id, s.h.CopyData(ctx, src, srcOff, length, dst, dstOff))
	case "users-groups-by-id@openssh.com":
		uids, gids := d.str(), d.str()
		if !d.ok || len(uids)%4 != 0 || len(gids)%4 != 0 {
			return status(id, sftp.ErrSSHFxBadMessage)
		}
		var e encoder
		e.byte(fxpExtendedReply)
		e.u32(id)
		e.str(names(uids, s.h.UserName))
		e.str(names(gids, s.h.GroupName))
		return e.packet()
	}
	return status(id, sftp.ErrSSHFxOpUnsupported)
}

// handleArg reads a handle and returns the path it was opened for.
func (s *Session) handleArg(d *decoder) (string, error) {
	h := d.str()
	if !d.ok {
		return "", sftp.ErrSSHFxBadMessage
	}
	p, ok := s.handlePath(h)
	if !ok {
		return "", failure("invalid handle")
	}
	return p, nil
}

// failure is a generic failure with a fixed message.
func failure(msg string) error { return &failureErr{msg} }

type failureErr struct{ msg string }

func (e *failureErr) Error() string { return e.msg }

// expand resolves "~" and "~/..." against the home folder and cleans the
// result, like expand-path@openssh.com on OpenSSH's server.
func (s *Session) expand(p string) string {
	home := s.h.HomeDirectory()
	switch {
	case p == "" || p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return cleanPath(home + "/" + p[2:])
	default:
		return cleanPath(p)
	}
}

// nameReply is an SSH_FXP_NAME with one entry and no attributes.
func nameReply(id uint32, p string) []byte {
	var e encoder
	e.byte(fxpName)
	e.u32(id)
	e.u32(1)
	e.str(p)
	e.str(p)
	e.u32(0) // no attributes
	return e.packet()
}

// statvfsReply encodes the statvfs@openssh.com reply.
func statvfsReply(id uint32, st *sftp.StatVFS) []byte {
	var e encoder
	e.byte(fxpExtendedReply)
	e.u32(id)
	for _, v := range []uint64{st.Bsize, st.Frsize, st.Blocks, st.Bfree, st.Bavail, st.Files, st.Ffree, st.Favail, st.Fsid, st.Flag, st.Namemax} {
		e.u64(v)
	}
	return e.packet()
}

// names answers a packed list of ids with a packed list of names, "" where
// the id has none.
func names(ids string, lookup func(uint32) string) string {
	var e encoder
	for i := 0; i+4 <= len(ids); i += 4 {
		e.str(lookup(binary.BigEndian.Uint32([]byte(ids[i : i+4]))))
	}
	return string(e.b)
}
