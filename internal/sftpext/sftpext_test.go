package sftpext

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/pkg/sftp"
)

// pipeConn is an io.ReadWriteCloser made of two pipes: reads come from r,
// writes go to w.
type pipeConn struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p pipeConn) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipeConn) Close() error {
	_ = p.r.Close()
	return p.w.Close()
}

type lsetCall struct {
	path  string
	flags uint32
	attrs []byte
}

type copyCall struct {
	src    string
	srcOff uint64
	length uint64
	dst    string
	dstOff uint64
}

// fakeHandler records what the extensions asked of the file system.
type fakeHandler struct {
	mu       sync.Mutex
	fsyncs   []string
	fsyncErr error
	lsetstat []lsetCall
	copies   []copyCall
}

func (h *fakeHandler) setFsyncErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fsyncErr = err
}

func (h *fakeHandler) Fsync(_ context.Context, p string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fsyncs = append(h.fsyncs, p)
	return h.fsyncErr
}

func (h *fakeHandler) StatVFS(_ context.Context, _ string) (*sftp.StatVFS, error) {
	return &sftp.StatVFS{
		Bsize: 4096, Frsize: 1024, Blocks: 10, Bfree: 4, Bavail: 3, Files: 20,
		Ffree: 9, Favail: 8, Fsid: 7, Flag: 2, Namemax: 255,
	}, nil
}

func (h *fakeHandler) Lsetstat(_ context.Context, p string, flags uint32, attrs []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lsetstat = append(h.lsetstat, lsetCall{path: p, flags: flags, attrs: append([]byte(nil), attrs...)})
	return nil
}

func (h *fakeHandler) CopyData(_ context.Context, src string, srcOff, length uint64, dst string, dstOff uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.copies = append(h.copies, copyCall{src: src, srcOff: srcOff, length: length, dst: dst, dstOff: dstOff})
	return nil
}

func (h *fakeHandler) HomeDirectory() string { return "/survival" }

func (h *fakeHandler) UserName(uid uint32) string {
	switch uid {
	case 0:
		return "root"
	case 65532:
		return "gameplane"
	}
	return ""
}

func (h *fakeHandler) GroupName(gid uint32) string { return h.UserName(gid) }

// newSession wraps a pair of pipes in a Session over h. The writer is the
// client's end (it sends requests) and the reader its end (it reads replies).
func newSession(t *testing.T, h Handler) (*Session, *io.PipeWriter, *io.PipeReader) {
	t.Helper()
	toSrvR, toSrvW := io.Pipe()
	fromSrvR, fromSrvW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, pipeConn{r: toSrvR, w: fromSrvW}, h)
	t.Cleanup(func() {
		cancel()
		_ = s.Close()
		_ = toSrvW.Close()
		_ = fromSrvR.Close()
	})
	return s, toSrvW, fromSrvR
}

// rig is a session with a stand-in request server behind it. The stand-in
// answers INIT with a bare VERSION, OPEN with HANDLE "h<id>", and every other
// request with STATUS OK, except extended requests, which get STATUS
// unsupported. Every packet it receives is recorded.
//
// The client must read each reply before it sends the next request: the
// pipes are synchronous, so a request sent before the previous reply is read
// can wait on a write that is itself waiting.
type rig struct {
	toSrv   *io.PipeWriter
	fromSrv *io.PipeReader
	runErr  chan error

	mu   sync.Mutex
	seen [][]byte
	h    *fakeHandler
}

func newRig(t *testing.T, h *fakeHandler) *rig {
	t.Helper()
	s, toSrv, fromSrv := newSession(t, h)
	r := &rig{toSrv: toSrv, fromSrv: fromSrv, runErr: make(chan error, 1), h: h}
	go func() { r.runErr <- s.Run() }()
	inner := s.Inner()
	go func() {
		for {
			pkt, err := readPacket(inner)
			if err != nil {
				return
			}
			r.record(pkt)
			if _, err := inner.Write(r.answer(pkt)); err != nil {
				return
			}
		}
	}()
	return r
}

func (r *rig) record(pkt []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, pkt)
}

// answer is the stand-in request server's reply to one packet.
func (r *rig) answer(pkt []byte) []byte {
	typ := pkt[4]
	d := newDecoder(pkt[5:])
	switch typ {
	case fxpInit:
		return testVersion(3)
	case fxpOpen:
		id := d.u32()
		return testHandle(id, fmt.Sprintf("h%d", id))
	}
	id := d.u32()
	if typ == fxpExtended {
		return testStatus(id, fxOpUnsupported)
	}
	return testStatus(id, fxOK)
}

func testVersion(v uint32) []byte {
	var e encoder
	e.byte(fxpVersion)
	e.u32(v)
	return e.packet()
}

func testHandle(id uint32, h string) []byte {
	var e encoder
	e.byte(fxpHandle)
	e.u32(id)
	e.str(h)
	return e.packet()
}

func testStatus(id, code uint32) []byte {
	var e encoder
	e.byte(fxpStatus)
	e.u32(id)
	e.u32(code)
	e.str("msg")
	e.str("")
	return e.packet()
}

// send writes one request built by fill.
func (r *rig) send(t *testing.T, fill func(e *encoder)) {
	t.Helper()
	var e encoder
	fill(&e)
	if _, err := r.toSrv.Write(e.packet()); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// recv reads one reply: its type and a decoder over its body.
func (r *rig) recv(t *testing.T) (byte, decoder) {
	t.Helper()
	pkt, err := readPacket(r.fromSrv)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	return pkt[4], newDecoder(pkt[5:])
}

// status reads one STATUS reply for id and returns its code.
func (r *rig) status(t *testing.T, id uint32) uint32 {
	t.Helper()
	typ, d := r.recv(t)
	if typ != fxpStatus {
		t.Fatalf("reply type %d, want STATUS", typ)
	}
	if got := d.u32(); got != id {
		t.Fatalf("STATUS for id %d, want %d", got, id)
	}
	return d.u32()
}

// open sends an OPEN for name with request id and reads its HANDLE, which
// the rig names h<id>.
func (r *rig) open(t *testing.T, id uint32, name string) string {
	t.Helper()
	r.send(t, func(e *encoder) {
		e.byte(fxpOpen)
		e.u32(id)
		e.str(name)
		e.u32(0x02) // SSH_FXF_WRITE
		e.u32(0)    // no attributes
	})
	typ, d := r.recv(t)
	if typ != fxpHandle || d.u32() != id {
		t.Fatalf("open %s: reply type %d, want HANDLE for %d", name, typ, id)
	}
	h := d.str()
	if !d.ok {
		t.Fatalf("open %s: bad HANDLE", name)
	}
	return h
}

// handshake sends INIT and returns the VERSION extensions as name=version.
func (r *rig) handshake(t *testing.T) []string {
	t.Helper()
	r.send(t, func(e *encoder) {
		e.byte(fxpInit)
		e.u32(3)
	})
	typ, d := r.recv(t)
	if typ != fxpVersion || d.u32() != 3 {
		t.Fatalf("reply type %d, want VERSION 3", typ)
	}
	var out []string
	for d.ok && len(d.b) > 0 {
		name := d.str()
		ver := d.str()
		out = append(out, name+"="+ver)
	}
	if !d.ok {
		t.Fatal("VERSION extension list is malformed")
	}
	return out
}

// extended returns a request builder for the named extension.
func extended(id uint32, name string, body ...[]byte) func(e *encoder) {
	return func(e *encoder) {
		e.byte(fxpExtended)
		e.u32(id)
		e.str(name)
		for _, b := range body {
			e.b = append(e.b, b...)
		}
	}
}

// strBytes encodes s as an SFTP string, for use as a raw body part.
func strBytes(s string) []byte {
	var e encoder
	e.str(s)
	return e.b
}

// u64Bytes encodes v as an SFTP uint64, for use as a raw body part.
func u64Bytes(v uint64) []byte {
	var e encoder
	e.u64(v)
	return e.b
}

// u32Bytes encodes vs as SFTP uint32 words, for use as a raw body part.
func u32Bytes(vs ...uint32) []byte {
	var e encoder
	for _, v := range vs {
		e.u32(v)
	}
	return e.b
}

func TestVersionAdvertisesExtensions(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	got := r.handshake(t)
	want := []string{
		"fstatvfs@openssh.com=2", "fsync@openssh.com=1", "lsetstat@openssh.com=1",
		"limits@openssh.com=1", "expand-path@openssh.com=1", "copy-data=1",
		"home-directory=1", "users-groups-by-id@openssh.com=1",
	}
	if len(got) != len(want) {
		t.Fatalf("extensions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("extension %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestServerPacketsAreForwardedWhole(t *testing.T) {
	s, _, fromSrv := newSession(t, &fakeHandler{})
	inner := s.Inner()
	ver := testVersion(3)
	go func() {
		// An empty packet, then a VERSION written in three pieces.
		_, _ = inner.Write([]byte{0, 0, 0, 0})
		_, _ = inner.Write(ver[:2])
		_, _ = inner.Write(ver[2:6])
		_, _ = inner.Write(ver[6:])
	}()
	var hdr [4]byte
	if _, err := io.ReadFull(fromSrv, hdr[:]); err != nil || !bytes.Equal(hdr[:], []byte{0, 0, 0, 0}) {
		t.Fatalf("empty packet = %v, %v", hdr, err)
	}
	pkt, err := readPacket(fromSrv)
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	if pkt[4] != fxpVersion || len(pkt) <= len(ver) {
		t.Fatalf("VERSION packet = %v, want the extensions appended", pkt)
	}
}

func TestLimitsReply(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.send(t, extended(7, "limits@openssh.com"))
	typ, d := r.recv(t)
	if typ != fxpExtendedReply || d.u32() != 7 {
		t.Fatalf("limits reply type %d, want EXTENDED_REPLY 7", typ)
	}
	if d.u64() != MaxPacket || d.u64() != MaxReadLen || d.u64() != MaxWriteLen || d.u64() != 0 || !d.ok {
		t.Fatal("limits values differ from the advertised limits")
	}
}

func TestExpandPath(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	cases := []struct{ in, want string }{
		{"~", "/survival"},
		{"", "/survival"},
		{"~/x/y", "/survival/x/y"},
		{"a/../b", "/b"},
		{"/c/./d/", "/c/d"},
	}
	for i, c := range cases {
		id := uint32(10 + i)
		r.send(t, extended(id, "expand-path@openssh.com", strBytes(c.in)))
		typ, d := r.recv(t)
		if typ != fxpName || d.u32() != id || d.u32() != 1 {
			t.Fatalf("expand %q: reply type %d, want NAME with one entry", c.in, typ)
		}
		if got := d.str(); got != c.want {
			t.Errorf("expand %q = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHomeDirectory(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.send(t, extended(3, "home-directory", strBytes("alice")))
	typ, d := r.recv(t)
	if typ != fxpName || d.u32() != 3 || d.u32() != 1 || d.str() != "/survival" {
		t.Fatalf("home-directory reply type %d is not /survival", typ)
	}
}

func TestUsersGroupsByID(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	uids := string(u32Bytes(0, 65532, 1000))
	gids := string(u32Bytes(65532))
	r.send(t, extended(4, "users-groups-by-id@openssh.com", strBytes(uids), strBytes(gids)))
	typ, d := r.recv(t)
	if typ != fxpExtendedReply || d.u32() != 4 {
		t.Fatalf("users-groups reply type %d, want EXTENDED_REPLY 4", typ)
	}
	userPacked := d.str()
	groupPacked := d.str()
	if !d.ok {
		t.Fatal("users-groups reply is malformed")
	}
	users := newDecoder([]byte(userPacked))
	if u1, u2, u3 := users.str(), users.str(), users.str(); u1 != "root" || u2 != "gameplane" || u3 != "" || !users.ok {
		t.Fatalf("user names = %q %q %q", u1, u2, u3)
	}
	groups := newDecoder([]byte(groupPacked))
	if g := groups.str(); g != "gameplane" || !groups.ok {
		t.Fatalf("group names = %q", g)
	}
}

func TestUsersGroupsMalformedIsBadMessage(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.send(t, extended(5, "users-groups-by-id@openssh.com", strBytes("abc"), strBytes("")))
	if code := r.status(t, 5); code != fxBadMessage {
		t.Fatalf("status = %d, want bad message", code)
	}
}

func TestHandleExtensionsAfterOpen(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	h := r.open(t, 3, "/survival/f.txt")

	r.send(t, extended(4, "fsync@openssh.com", strBytes(h)))
	if code := r.status(t, 4); code != fxOK {
		t.Fatalf("fsync status = %d, want OK", code)
	}
	if got := r.h.fsyncs; len(got) != 1 || got[0] != "/survival/f.txt" {
		t.Fatalf("fsync calls = %v, want /survival/f.txt", got)
	}

	r.send(t, extended(5, "fstatvfs@openssh.com", strBytes(h)))
	typ, d := r.recv(t)
	if typ != fxpExtendedReply || d.u32() != 5 {
		t.Fatalf("fstatvfs reply type %d, want EXTENDED_REPLY 5", typ)
	}
	want := []uint64{4096, 1024, 10, 4, 3, 20, 9, 8, 7, 2, 255}
	for i, v := range want {
		if got := d.u64(); got != v || !d.ok {
			t.Fatalf("fstatvfs field %d = %d, want %d", i, got, v)
		}
	}
}

func TestCopyDataByHandles(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	src := r.open(t, 3, "/a")
	dst := r.open(t, 4, "/b")
	r.send(t, extended(6, "copy-data", strBytes(src), u64Bytes(1), u64Bytes(2), strBytes(dst), u64Bytes(3)))
	if code := r.status(t, 6); code != fxOK {
		t.Fatalf("copy-data status = %d, want OK", code)
	}
	want := copyCall{src: "/a", srcOff: 1, length: 2, dst: "/b", dstOff: 3}
	if got := r.h.copies; len(got) != 1 || got[0] != want {
		t.Fatalf("copy calls = %v, want %v", got, want)
	}
}

func TestClosedHandleIsForgotten(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	h := r.open(t, 3, "/survival/f")
	r.send(t, func(e *encoder) {
		e.byte(fxpClose)
		e.u32(9)
		e.str(h)
	})
	if code := r.status(t, 9); code != fxOK {
		t.Fatalf("close status = %d, want OK", code)
	}
	r.send(t, extended(10, "fsync@openssh.com", strBytes(h)))
	if code := r.status(t, 10); code != fxFailure {
		t.Fatalf("fsync on a closed handle status = %d, want failure", code)
	}
	if n := len(r.h.fsyncs); n != 0 {
		t.Fatalf("fsync reached the handler %d times after close", n)
	}
}

func TestUnknownHandleFails(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	r.send(t, extended(11, "fsync@openssh.com", strBytes("nope")))
	if code := r.status(t, 11); code != fxFailure {
		t.Errorf("fsync unknown handle = %d, want failure", code)
	}
	r.send(t, extended(12, "fstatvfs@openssh.com", strBytes("nope")))
	if code := r.status(t, 12); code != fxFailure {
		t.Errorf("fstatvfs unknown handle = %d, want failure", code)
	}
	r.send(t, extended(13, "copy-data", strBytes("nope"), u64Bytes(0), u64Bytes(0), strBytes("nope"), u64Bytes(0)))
	if code := r.status(t, 13); code != fxFailure {
		t.Errorf("copy-data unknown handle = %d, want failure", code)
	}
}

func TestMalformedExtendedRequestsAreBadMessage(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	// Each request is missing the fields its extension needs.
	bad := []struct {
		id   uint32
		name string
		body [][]byte
	}{
		{20, "fsync@openssh.com", nil},
		{21, "fstatvfs@openssh.com", nil},
		{22, "lsetstat@openssh.com", [][]byte{strBytes("/x")}},
		{23, "expand-path@openssh.com", nil},
		{24, "copy-data", nil},
	}
	for _, b := range bad {
		r.send(t, extended(b.id, b.name, b.body...))
		if code := r.status(t, b.id); code != fxBadMessage {
			t.Errorf("%s: status = %d, want bad message", b.name, code)
		}
	}
}

func TestLsetstatReachesHandler(t *testing.T) {
	h := &fakeHandler{}
	r := newRig(t, h)
	r.handshake(t)
	attrs := u32Bytes(0o640)
	r.send(t, extended(30, "lsetstat@openssh.com", strBytes("/survival/l"), u32Bytes(4), attrs))
	if code := r.status(t, 30); code != fxOK {
		t.Fatalf("lsetstat status = %d, want OK", code)
	}
	if len(h.lsetstat) != 1 || h.lsetstat[0].path != "/survival/l" || h.lsetstat[0].flags != 4 ||
		!bytes.Equal(h.lsetstat[0].attrs, attrs) {
		t.Fatalf("lsetstat calls = %+v", h.lsetstat)
	}
}

func TestHandlerErrorsBecomeStatuses(t *testing.T) {
	h := &fakeHandler{}
	r := newRig(t, h)
	r.handshake(t)
	handle := r.open(t, 3, "/survival/s")
	cases := []struct {
		name string
		err  error
		code uint32
	}{
		{"permission", sftp.ErrSSHFxPermissionDenied, fxPermission},
		{"no such file", sftp.ErrSSHFxNoSuchFile, fxNoSuchFile},
		{"bad message", sftp.ErrSSHFxBadMessage, fxBadMessage},
		{"connection lost", sftp.ErrSSHFxConnectionLost, fxConnLost},
		{"unsupported", sftp.ErrSSHFxOpUnsupported, fxOpUnsupported},
		{"eof", io.EOF, fxEOF},
		{"wrapped failure", fmt.Errorf("file exists: %w", sftp.ErrSSHFxFailure), fxFailure},
		{"plain error", errors.New("boom"), fxFailure},
	}
	for i, c := range cases {
		h.setFsyncErr(c.err)
		id := uint32(40 + i)
		r.send(t, extended(id, "fsync@openssh.com", strBytes(handle)))
		if code := r.status(t, id); code != c.code {
			t.Errorf("%s: status = %d, want %d", c.name, code, c.code)
		}
	}
}

func TestUnknownExtensionPassesToRequestServer(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	r.send(t, extended(50, "vendor@example.com", []byte("x")))
	if code := r.status(t, 50); code != fxOpUnsupported {
		t.Fatalf("unknown extension status = %d, want unsupported from the request server", code)
	}
	// A packet whose extension name is missing is passed on too, not answered here.
	r.send(t, func(e *encoder) {
		e.byte(fxpExtended)
		e.u32(51)
	})
	if code := r.status(t, 51); code != fxOpUnsupported {
		t.Fatalf("nameless extension status = %d, want unsupported from the request server", code)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) < 3 {
		t.Fatalf("request server saw %d packets, want the extensions too", len(r.seen))
	}
}

func TestRunEndsWhenClientCloses(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	r.handshake(t)
	if err := r.toSrv.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := <-r.runErr; err != nil {
		t.Fatalf("Run after the client closed = %v, want nil", err)
	}
}

func TestRunRejectsBadPacketLength(t *testing.T) {
	r := newRig(t, &fakeHandler{})
	if _, err := r.toSrv.Write([]byte{0, 0, 0, 0}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := <-r.runErr; err == nil {
		t.Fatal("Run accepted a zero-length packet")
	}
}

func TestReadPacketBounds(t *testing.T) {
	if _, err := readPacket(bytes.NewReader([]byte{0, 0, 0, 0})); err == nil {
		t.Error("zero length accepted")
	}
	if _, err := readPacket(bytes.NewReader([]byte{0x00, 0x10, 0x00, 0x00})); err == nil {
		t.Error("length above the packet limit accepted")
	}
	if _, err := readPacket(bytes.NewReader([]byte{0, 0, 0, 10, 1, 2, 3})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated body err = %v, want unexpected EOF", err)
	}
	if _, err := readPacket(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Errorf("empty input err = %v, want EOF", err)
	}
	pkt, err := readPacket(bytes.NewReader([]byte{0, 0, 0, 2, 9, 8}))
	if err != nil || !bytes.Equal(pkt, []byte{0, 0, 0, 2, 9, 8}) {
		t.Errorf("good packet = %v, %v", pkt, err)
	}
}

func TestDecoderShortReads(t *testing.T) {
	d := newDecoder([]byte{0, 0, 0})
	if d.u32(); d.ok {
		t.Error("short u32 read ok")
	}
	d = newDecoder(make([]byte, 7))
	if d.u64(); d.ok {
		t.Error("short u64 read ok")
	}
	d = newDecoder([]byte{0, 0, 0, 9, 'a'})
	if s := d.str(); s != "" || d.ok {
		t.Errorf("string longer than the body = %q, ok=%v", s, d.ok)
	}
	d = newDecoder(append(u32Bytes(3), []byte("abc")...))
	if s := d.str(); s != "abc" || !d.ok {
		t.Errorf("good string = %q, ok=%v", s, d.ok)
	}
	d = newDecoder(u64Bytes(1 << 40))
	if v := d.u64(); v != 1<<40 || !d.ok {
		t.Errorf("good u64 = %d, ok=%v", v, d.ok)
	}
}

func TestEncoderLengths(t *testing.T) {
	if wireLen(5) != 5 || wireLen(-1) != 1<<32-1 || wireLen(1<<40) != 1<<32-1 {
		t.Errorf("wireLen: 5=%d, -1=%d, 1<<40=%d", wireLen(5), wireLen(-1), wireLen(1<<40))
	}
	var e encoder
	e.byte(fxpStatus)
	e.u64(1)
	if got := binary.BigEndian.Uint32(e.packet()); got != 9 {
		t.Errorf("packet length prefix = %d, want 9", got)
	}
}

func TestStatusMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code uint32
		msg  string
	}{
		{"nil", nil, fxOK, "OK"},
		{"io EOF", io.EOF, fxEOF, "EOF"},
		{"sftp EOF", sftp.ErrSSHFxEOF, fxEOF, "EOF"},
		{"no such file", sftp.ErrSSHFxNoSuchFile, fxNoSuchFile, "No such file"},
		{"permission", sftp.ErrSSHFxPermissionDenied, fxPermission, "Permission denied"},
		{"bad message", sftp.ErrSSHFxBadMessage, fxBadMessage, "Bad message"},
		{"connection lost", sftp.ErrSSHFxConnectionLost, fxConnLost, "Connection lost"},
		{"unsupported", sftp.ErrSSHFxOpUnsupported, fxOpUnsupported, "Operation unsupported"},
		{"wrapped failure", fmt.Errorf("x: %w", sftp.ErrSSHFxFailure), fxFailure, "x"},
		{"plain", errors.New("plain"), fxFailure, "plain"},
	}
	for _, c := range cases {
		code, msg := statusOf(c.err)
		if code != c.code || msg != c.msg {
			t.Errorf("%s: statusOf = %d %q, want %d %q", c.name, code, msg, c.code, c.msg)
		}
	}
}

func TestCleanPathAndFailure(t *testing.T) {
	if got := cleanPath("a/../../b"); got != "/b" {
		t.Errorf("cleanPath = %q, want /b", got)
	}
	if got := failure("fixed text").Error(); got != "fixed text" {
		t.Errorf("failure text = %q", got)
	}
}
