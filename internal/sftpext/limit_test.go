package sftpext

import (
	"context"
	"io"
	"testing"
	"time"
)

// gatedHandler blocks every Lsetstat until its gate opens, and reports each
// call that starts.
type gatedHandler struct {
	fakeHandler
	started chan struct{}
	gate    chan struct{}
}

func (h *gatedHandler) Lsetstat(context.Context, string, uint32, []byte) error {
	h.started <- struct{}{}
	<-h.gate
	return nil
}

// sendLsetstats writes n lsetstat requests with ids 1..n in the background.
// The channel closes once all of them were read by the session.
func sendLsetstats(w io.Writer, n uint32) <-chan struct{} {
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for id := uint32(1); id <= n; id++ {
			var e encoder
			extended(id, "lsetstat@openssh.com", strBytes("/a"), u32Bytes(0))(&e)
			if _, err := w.Write(e.packet()); err != nil {
				return
			}
		}
	}()
	return sent
}

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestExtendedRequestsAreCapped(t *testing.T) {
	const total = 3 * maxExtended
	h := &gatedHandler{started: make(chan struct{}, total), gate: make(chan struct{})}
	s, toSrv, fromSrv := newSession(t, h)
	go func() { _ = s.Run() }()
	sent := sendLsetstats(toSrv, total)

	for range maxExtended {
		waitFor(t, "a request to start", h.started)
	}
	// With every slot taken the session reads one more packet and stops, so
	// the client can neither start another request nor finish sending.
	select {
	case <-h.started:
		t.Fatalf("more than %d extended requests ran at once", maxExtended)
	case <-sent:
		t.Fatal("the session kept reading requests past the cap")
	case <-time.After(200 * time.Millisecond):
	}

	close(h.gate)
	seen := map[uint32]bool{}
	for range total {
		pkt, err := readPacket(fromSrv)
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		d := newDecoder(pkt[5:])
		id, code := d.u32(), d.u32()
		if pkt[4] != fxpStatus || code != fxOK || seen[id] {
			t.Fatalf("reply type %d id %d code %d, want one STATUS OK per request", pkt[4], id, code)
		}
		seen[id] = true
	}
	waitFor(t, "the client to finish sending", sent)
}

// A reply the client does not read keeps its slot, so unread replies cannot
// pile up either.
func TestUnreadRepliesHoldTheirSlots(t *testing.T) {
	const total = 3 * maxExtended
	h := &gatedHandler{started: make(chan struct{}, total), gate: make(chan struct{})}
	close(h.gate)
	s, toSrv, _ := newSession(t, h)
	go func() { _ = s.Run() }()
	sent := sendLsetstats(toSrv, total)

	for range maxExtended {
		waitFor(t, "a request to start", h.started)
	}
	select {
	case <-h.started:
		t.Fatalf("a request started while %d replies were unread", maxExtended)
	case <-sent:
		t.Fatal("the session kept reading requests while no reply was read")
	case <-time.After(200 * time.Millisecond):
	}
}
