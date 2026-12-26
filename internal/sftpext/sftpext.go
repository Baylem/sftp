// Package sftpext adds the OpenSSH SFTP extensions that pkg/sftp's request
// server does not know to an SFTP session. It sits between the SSH channel
// and the request server: it reads every client packet, answers the
// extended requests it handles itself, passes everything else on, and adds
// its extensions to the server's VERSION packet. It also watches OPEN and
// HANDLE packets, so the extensions that name a file handle (fsync,
// fstatvfs, copy-data) know which file it is.
//
// pkg/sftp itself answers statvfs@openssh.com, posix-rename@openssh.com and
// hardlink@openssh.com.
package sftpext

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"sync"

	"github.com/pkg/sftp"
)

// SFTP v3 packet types used here.
const (
	fxpInit          = 1
	fxpVersion       = 2
	fxpOpen          = 3
	fxpClose         = 4
	fxpStatus        = 101
	fxpHandle        = 102
	fxpName          = 104
	fxpExtended      = 200
	fxpExtendedReply = 201
)

// SSH_FX status codes.
const (
	fxOK            = 0
	fxEOF           = 1
	fxNoSuchFile    = 2
	fxPermission    = 3
	fxFailure       = 4
	fxBadMessage    = 5
	fxConnLost      = 7
	fxOpUnsupported = 8
)

// Limits this server advertises with limits@openssh.com, the same values
// OpenSSH's sftp-server uses. maxPacket is also the largest packet accepted.
const (
	MaxPacket   = 256 * 1024
	MaxReadLen  = MaxPacket - 1024
	MaxWriteLen = MaxPacket - 1024
)

// maxExtended caps the extended requests one session answers at once. Each
// holds its packet, up to MaxPacket, until its reply is written, so without a
// cap a client that never reads replies could fill the server's memory.
// OpenSSH's sftp-server answers one at a time.
const maxExtended = 4

// Handler performs the file operations behind the extensions.
type Handler interface {
	// Fsync flushes a file open for writing on this connection.
	Fsync(ctx context.Context, path string) error
	// StatVFS answers statvfs figures for the volume behind path.
	StatVFS(ctx context.Context, path string) (*sftp.StatVFS, error)
	// Lsetstat is setstat that never follows a symlink.
	Lsetstat(ctx context.Context, path string, flags uint32, attrs []byte) error
	// CopyData copies length bytes (0: to the end) from src at srcOff into
	// dst, open for writing on this connection, at dstOff.
	CopyData(ctx context.Context, src string, srcOff, length uint64, dst string, dstOff uint64) error
	// HomeDirectory is the session's home folder.
	HomeDirectory() string
	// UserName and GroupName name a numeric owner; "" when unknown.
	UserName(uid uint32) string
	GroupName(gid uint32) string
}

// extensions lists the extensions this package answers, with their
// versions as OpenSSH advertises them.
var extensions = [][2]string{
	{"fstatvfs@openssh.com", "2"},
	{"fsync@openssh.com", "1"},
	{"lsetstat@openssh.com", "1"},
	{"limits@openssh.com", "1"},
	{"expand-path@openssh.com", "1"},
	{"copy-data", "1"},
	{"home-directory", "1"},
	{"users-groups-by-id@openssh.com", "1"},
}

func handled(name string) bool {
	for _, e := range extensions {
		if e[0] == name {
			return true
		}
	}
	return false
}

// Session wraps one SFTP channel. Use Inner as the request server's channel
// and call Run alongside it.
type Session struct {
	ch  io.ReadWriteCloser
	h   Handler
	ctx context.Context

	inR *io.PipeReader // what the request server reads
	inW *io.PipeWriter

	writeMu sync.Mutex // one packet at a time on ch
	outBuf  []byte     // partial packet from the request server

	mu      sync.Mutex
	opens   map[uint32]string // OPEN request id -> path, until its HANDLE or STATUS
	handles map[string]string // handle -> path
	wg      sync.WaitGroup
	slots   chan struct{} // one entry per extended request in progress
	closed  bool
}

// New wraps ch for handler h. ctx bounds the extension calls and must end
// when the client goes away: while maxExtended of them run, Run does not read
// the channel, so it cannot see the client leave.
func New(ctx context.Context, ch io.ReadWriteCloser, h Handler) *Session {
	r, w := io.Pipe()
	return &Session{
		ch: ch, h: h, ctx: ctx, inR: r, inW: w,
		opens: map[uint32]string{}, handles: map[string]string{},
		slots: make(chan struct{}, maxExtended),
	}
}

// Inner is the channel to give the request server.
func (s *Session) Inner() io.ReadWriteCloser { return inner{s} }

type inner struct{ s *Session }

func (i inner) Read(p []byte) (int, error)  { return i.s.inR.Read(p) }
func (i inner) Write(p []byte) (int, error) { return i.s.serverWrite(p) }
func (i inner) Close() error                { return i.s.Close() }

// Close ends the session and its channel.
func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.inW.CloseWithError(io.EOF)
	return s.ch.Close()
}

// Run reads client packets until the channel ends, then waits for the
// extension calls in progress. It closes the request server's input.
func (s *Session) Run() error {
	defer s.wg.Wait()
	for {
		pkt, err := readPacket(s.ch)
		if err != nil {
			_ = s.inW.CloseWithError(err)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if s.intercept(pkt) {
			continue
		}
		if _, err := s.inW.Write(pkt); err != nil {
			return fmt.Errorf("pass packet: %w", err)
		}
	}
}

// readPacket reads one length-prefixed packet, prefix included.
func readPacket(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxPacket+1024 {
		return nil, fmt.Errorf("sftp packet length %d out of range", n)
	}
	pkt := make([]byte, 4+int(n))
	copy(pkt, hdr[:])
	if _, err := io.ReadFull(r, pkt[4:]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return pkt, nil
}

// intercept looks at a client packet. It returns true when the packet was
// answered here and must not reach the request server.
func (s *Session) intercept(pkt []byte) bool {
	typ := pkt[4]
	body := pkt[5:]
	switch typ {
	case fxpOpen:
		d := newDecoder(body)
		id := d.u32()
		name := d.str()
		if d.ok {
			s.mu.Lock()
			s.opens[id] = cleanPath(name)
			s.mu.Unlock()
		}
	case fxpClose:
		d := newDecoder(body)
		_ = d.u32()
		handle := d.str()
		if d.ok {
			s.mu.Lock()
			delete(s.handles, handle)
			s.mu.Unlock()
		}
	case fxpExtended:
		d := newDecoder(body)
		id := d.u32()
		name := d.str()
		if !d.ok || !handled(name) {
			return false
		}
		// At the cap, wait instead of reading on: the SSH window then stops
		// the client.
		select {
		case s.slots <- struct{}{}:
		case <-s.ctx.Done():
			return true
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { <-s.slots }()
			s.send(s.answer(id, name, d))
		}()
		return true
	}
	return false
}

// serverWrite takes the request server's output, which may arrive in
// pieces, and forwards whole packets: the VERSION packet gains this
// package's extensions, and HANDLE answers to OPEN are remembered.
func (s *Session) serverWrite(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.outBuf = append(s.outBuf, p...)
	for len(s.outBuf) >= 4 {
		n := int(binary.BigEndian.Uint32(s.outBuf))
		if len(s.outBuf) < 4+n {
			break
		}
		pkt := s.outBuf[:4+n]
		if n > 0 {
			pkt = s.observe(pkt)
		}
		if _, err := s.ch.Write(pkt); err != nil {
			return 0, err
		}
		s.outBuf = s.outBuf[4+n:]
	}
	if len(s.outBuf) == 0 {
		s.outBuf = nil
	}
	return len(p), nil
}

// observe inspects one server packet and returns the packet to send.
func (s *Session) observe(pkt []byte) []byte {
	typ := pkt[4]
	switch typ {
	case fxpVersion:
		return withExtensions(pkt)
	case fxpHandle, fxpStatus:
		d := newDecoder(pkt[5:])
		id := d.u32()
		s.mu.Lock()
		if p, ok := s.opens[id]; ok {
			delete(s.opens, id)
			if typ == fxpHandle {
				if h := d.str(); d.ok {
					s.handles[h] = p
				}
			}
		}
		s.mu.Unlock()
	}
	return pkt
}

// withExtensions appends this package's extensions to a VERSION packet.
func withExtensions(pkt []byte) []byte {
	var e encoder
	e.b = append(e.b, pkt[4:]...)
	for _, x := range extensions {
		e.str(x[0])
		e.str(x[1])
	}
	return e.packet()
}

// send writes one packet of this package's own on the channel.
func (s *Session) send(pkt []byte) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.ch.Write(pkt)
}

// handlePath returns the path of an open handle.
func (s *Session) handlePath(h string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.handles[h]
	return p, ok
}

// cleanPath makes a client path absolute and clean, as pkg/sftp does with
// its default start folder "/".
func cleanPath(p string) string { return path.Clean("/" + p) }
