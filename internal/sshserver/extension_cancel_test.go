package sshserver

import (
	"context"
	"encoding/binary"
	"io"
	"testing"

	"github.com/GameplanePanel/gameplane/sftp/internal/apiclient"
	"github.com/GameplanePanel/gameplane/sftp/internal/sftpext"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// stuckExt is an extension handler whose Lsetstat runs until its context
// ends. The other methods are never called.
type stuckExt struct {
	sftpext.Handler
	started, ended chan struct{}
}

func (x stuckExt) Lsetstat(ctx context.Context, _ string, _ uint32, _ []byte) error {
	x.started <- struct{}{}
	<-ctx.Done()
	x.ended <- struct{}{}
	return ctx.Err()
}

type stuckFS struct {
	testFS
	ext stuckExt
}

func (f stuckFS) Ext() sftpext.Handler { return f.ext }

// lsetstatPacket is a raw lsetstat@openssh.com request for "/a".
func lsetstatPacket(id uint32) []byte {
	str := func(b []byte, s string) []byte {
		b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
		return append(b, s...)
	}
	body := binary.BigEndian.AppendUint32([]byte{200}, id)
	body = str(body, "lsetstat@openssh.com")
	body = str(body, "/a")
	body = binary.BigEndian.AppendUint32(body, 0)
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
}

// A client that leaves while every extension slot is busy must not keep its
// calls running: the session cannot read the end of the channel then.
func TestDisconnectCancelsBusyExtensions(t *testing.T) {
	const requests = 32 // more than one session runs at once
	ext := stuckExt{started: make(chan struct{}, requests), ended: make(chan struct{}, requests)}
	h := newHarnessWith(t, nil, &fakeAPI{}, func(apiclient.Session, string) sftp.Handlers {
		fs := stuckFS{ext: ext}
		return sftp.Handlers{FileGet: fs, FilePut: fs, FileCmd: fs, FileList: fs}
	})
	c := h.mustDial("alice", ssh.Password("pw"))
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	in, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("stdin: %v", err)
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		t.Fatalf("sftp subsystem: %v", err)
	}
	for id := range uint32(requests) {
		if _, err := in.Write(lsetstatPacket(id)); err != nil && err != io.EOF {
			t.Fatalf("send: %v", err)
		}
	}
	eventually(t, "the extension slots to fill", func() bool { return len(ext.started) >= 4 })
	_ = c.Close()
	eventually(t, "the running calls to be cancelled", func() bool { return len(ext.ended) == len(ext.started) })
	if n := len(ext.started); n >= requests {
		t.Fatalf("%d of %d requests started, want the cap to hold most of them back", n, requests)
	}
}
