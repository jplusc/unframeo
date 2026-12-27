// SPDX-License-Identifier: GPL-3.0-or-later

package sdg_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/borje/unframeo/internal/sdg"
	"github.com/borje/unframeo/internal/sdg/sdgtest"
)

func testOptions() *sdg.Options {
	return &sdg.Options{
		PingInterval: 50 * time.Millisecond,
		StepTimeout:  5 * time.Second,
	}
}

// startGrid brings up an in-process grid and fails the test if any of its
// server-side checks were violated.
func startGrid(t *testing.T) *sdgtest.Grid {
	t.Helper()
	g, err := sdgtest.NewGrid()
	if err != nil {
		t.Fatalf("start fake grid: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Errorf("fake grid reported: %v", err)
		}
	})
	return g
}

func endpoints(g *sdgtest.Grid) []sdg.Endpoint {
	return []sdg.Endpoint{{Host: g.Host(), Port: g.Port()}}
}

func dial(t *testing.T, fake *sdgtest.Grid) *sdg.Grid {
	t.Helper()
	id, err := sdg.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g, err := sdg.Dial(ctx, endpoints(fake), id, testOptions())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestDial(t *testing.T) {
	fake := startGrid(t)
	g := dial(t, fake)

	// Reaching this point means the version exchange and the first ping both
	// completed, which is what the reference client treats as connected.
	select {
	case <-g.Done():
		t.Fatalf("grid closed immediately: %v", g.Err())
	default:
	}
}

func TestDialKeepsPinging(t *testing.T) {
	fake := startGrid(t)
	g := dial(t, fake)

	deadline := time.After(3 * time.Second)
	for g.RTT() == 0 {
		select {
		case <-deadline:
			t.Fatal("no ping round trip was measured")
		case <-g.Done():
			t.Fatalf("grid closed: %v", g.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestDialRejectsEmptyServerList(t *testing.T) {
	id, _ := sdg.NewIdentity()
	if _, err := sdg.Dial(context.Background(), nil, id, nil); err == nil {
		t.Error("want an error with no servers")
	}
}

func TestDialTriesEveryServer(t *testing.T) {
	fake := startGrid(t)
	id, _ := sdg.NewIdentity()

	servers := []sdg.Endpoint{
		{Host: "127.0.0.1", Port: 1}, // nothing listens here
		{Host: fake.Host(), Port: fake.Port()},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g, err := sdg.Dial(ctx, servers, id, testOptions())
	if err != nil {
		t.Fatalf("Dial should have fallen through to the working server: %v", err)
	}
	_ = g.Close()
}

func TestDialCancelled(t *testing.T) {
	fake := startGrid(t)
	id, _ := sdg.NewIdentity()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sdg.Dial(ctx, endpoints(fake), id, testOptions()); err == nil {
		t.Error("want an error from a cancelled context")
	}
}

func TestConnectEcho(t *testing.T) {
	fake := startGrid(t)
	peerID, err := fake.AddDevice(sdgtest.EchoDevice())
	if err != nil {
		t.Fatal(err)
	}
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer p.Close()

	if got := p.ID(); got != sdg.PeerID(peerID) {
		t.Errorf("peer id = %s, want %s", got, sdg.PeerID(peerID))
	}

	for _, size := range []int{1, 100, 16416} {
		msg := bytes.Repeat([]byte{byte(size)}, size)
		if err := p.Send(ctx, msg); err != nil {
			t.Fatalf("Send %d bytes: %v", size, err)
		}
		got, err := p.Recv(ctx)
		if err != nil {
			t.Fatalf("Recv %d bytes: %v", size, err)
		}
		if !bytes.Equal(got, msg) {
			t.Errorf("echo of %d bytes came back changed", size)
		}
	}
}

func TestSendRejectsOversizeMessage(t *testing.T) {
	fake := startGrid(t)
	peerID, _ := fake.AddDevice(sdgtest.EchoDevice())
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	err = p.Send(ctx, make([]byte, sdg.FrameoMaxMessage+1))
	if !errors.Is(err, sdg.ErrMessageTooLarge) {
		t.Errorf("err = %v, want ErrMessageTooLarge", err)
	}
}

func TestConnectUnknownPeerRefused(t *testing.T) {
	fake := startGrid(t)
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var unknown sdg.PeerID
	unknown[0] = 0xaa
	if _, err := g.Connect(ctx, unknown, "framedump"); !errors.Is(err, sdg.ErrRefused) {
		t.Errorf("err = %v, want ErrRefused", err)
	}
}

func TestConnectRelayError(t *testing.T) {
	fake := startGrid(t)
	fake.ForwardErrorCode = 4 // the peer never answered
	peerID, _ := fake.AddDevice(sdgtest.EchoDevice())
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump"); !errors.Is(err, sdg.ErrPeerTimeout) {
		t.Errorf("err = %v, want ErrPeerTimeout", err)
	}
}

func TestConnectToleratesRelayHoldFrames(t *testing.T) {
	fake := startGrid(t)
	fake.HoldFrames = 3
	peerID, _ := fake.AddDevice(sdgtest.EchoDevice())
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer p.Close()

	if err := p.Send(ctx, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Recv(ctx); err != nil || string(got) != "hi" {
		t.Errorf("Recv = %q, %v", got, err)
	}
}

// TestConnectWrongKey covers a grid that joins us to a device other than the
// one we asked for. The client must notice, because the peer id is the only
// thing that says this is our frame.
func TestConnectWrongKey(t *testing.T) {
	fake := startGrid(t)
	wanted, err := fake.AddDevice(sdgtest.EchoDevice())
	if err != nil {
		t.Fatal(err)
	}
	other, err := fake.AddDevice(sdgtest.EchoDevice())
	if err != nil {
		t.Fatal(err)
	}
	fake.MisrouteTo = &other
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := g.Connect(ctx, sdg.PeerID(wanted), "framedump"); !errors.Is(err, sdg.ErrKeyMismatch) {
		t.Errorf("err = %v, want ErrKeyMismatch", err)
	}
}

func TestGridCloseFailsPendingWork(t *testing.T) {
	fake := startGrid(t)
	g := dial(t, fake)

	_ = g.Close()
	select {
	case <-g.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done was not closed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var id sdg.PeerID
	if _, err := g.Connect(ctx, id, "framedump"); !errors.Is(err, sdg.ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
}

func TestPeerOutlivesGrid(t *testing.T) {
	fake := startGrid(t)
	peerID, _ := fake.AddDevice(sdgtest.EchoDevice())
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// The grid arranges connections; it does not carry them. Closing it must
	// leave an established peer connection working.
	_ = g.Close()

	if err := p.Send(ctx, []byte("still here")); err != nil {
		t.Fatalf("Send after closing the grid: %v", err)
	}
	got, err := p.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv after closing the grid: %v", err)
	}
	if string(got) != "still here" {
		t.Errorf("Recv = %q", got)
	}
}

func TestConcurrentConnects(t *testing.T) {
	fake := startGrid(t)
	var ids []sdg.PeerID
	for range 4 {
		id, err := fake.AddDevice(sdgtest.EchoDevice())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sdg.PeerID(id))
	}
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := g.Connect(ctx, id, "framedump")
			if err != nil {
				t.Errorf("Connect %s: %v", id, err)
				return
			}
			defer p.Close()
			if err := p.Send(ctx, []byte(id.String())); err != nil {
				t.Errorf("Send: %v", err)
				return
			}
			got, err := p.Recv(ctx)
			if err != nil {
				t.Errorf("Recv: %v", err)
				return
			}
			if string(got) != id.String() {
				t.Errorf("wrong echo for %s", id)
			}
		}()
	}
	wg.Wait()
}

// TestRecvDeliversMessagesSentBeforeClose covers the race between a message
// arriving and the connection ending: both become ready at once, and the
// message must still be delivered rather than replaced by a closed error.
func TestRecvDeliversMessagesSentBeforeClose(t *testing.T) {
	fake := startGrid(t)
	peerID, err := fake.AddDevice(func(tun *sdgtest.Tunnel) {
		if _, err := tun.Recv(); err != nil {
			return
		}
		// Answer and hang up immediately.
		_ = tun.Send([]byte("last words"))
	})
	if err != nil {
		t.Fatal(err)
	}
	g := dial(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := g.Connect(ctx, sdg.PeerID(peerID), "framedump")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if err := p.Send(ctx, []byte("anything")); err != nil {
		t.Fatal(err)
	}
	got, err := p.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if string(got) != "last words" {
		t.Errorf("Recv = %q, want the message sent before the connection ended", got)
	}
}

// TestDialAuthenticatesOnlyOneServer checks that racing multiple grid servers
// sends our client identity (VOCH) to only one server. Frameo's grid drops an
// earlier session when another server authenticates the same client key, so
// racing past TELL/WELC would let a slower server evict the winner.
func TestDialAuthenticatesOnlyOneServer(t *testing.T) {
	var (
		mu       sync.Mutex
		active   = map[sdgtest.Key]func(){}
		auths    atomic.Int32
		servers  []sdg.Endpoint
		allFakes []*sdgtest.Grid
	)
	for range 5 {
		fake := startGrid(t)
		fake.OnGridAuth = func(clientPK sdgtest.Key, closeConn func()) {
			auths.Add(1)
			mu.Lock()
			if prev := active[clientPK]; prev != nil {
				prev()
			}
			active[clientPK] = closeConn
			mu.Unlock()
		}
		allFakes = append(allFakes, fake)
		servers = append(servers, sdg.Endpoint{Host: fake.Host(), Port: fake.Port()})
	}

	id, err := sdg.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	g, err := sdg.Dial(ctx, servers, id, testOptions())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer g.Close()

	// Give any losing probes time to settle if they were still running.
	time.Sleep(100 * time.Millisecond)

	if n := auths.Load(); n != 1 {
		t.Errorf("%d grid servers received VOCH, want 1", n)
	}
	select {
	case <-g.Done():
		t.Fatalf("winning grid connection was closed: %v", g.Err())
	default:
	}
	_ = allFakes
}

// TestDialFallsBackIfFirstCandidateFailsAfterIdentify checks that a server
// answering TELL/WELC and then dropping the connection before completing
// VOCH/negotiate does not prevent Dial from falling back to another server.
func TestDialFallsBackIfFirstCandidateFailsAfterIdentify(t *testing.T) {
	fake := startGrid(t)

	// A half-broken listener that answers TELL with a valid WELC and hangs up.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		var hdr [2]byte
		if _, err := io.ReadFull(nc, hdr[:]); err != nil {
			return
		}
		buf := make([]byte, binary.BigEndian.Uint16(hdr[:]))
		if _, err := io.ReadFull(nc, buf); err != nil {
			return
		}
		// Reply with WELC carrying fake's public key, then close on the next read.
		welc := make([]byte, 2+8+32)
		binary.BigEndian.PutUint16(welc[0:2], 40)
		copy(welc[2:6], []byte{0xf0, 0x9f, 0x90, 0x9f})
		copy(welc[6:10], "WELC")
		copy(welc[10:42], fake.Long.Public[:])
		_, _ = nc.Write(welc)
		// Wait briefly for client to start HELO, then hang up.
		_, _ = nc.Read(make([]byte, 1))
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var brokenPort int
	for _, r := range portStr {
		brokenPort = brokenPort*10 + int(r-'0')
	}

	id, err := sdg.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	opt := testOptions()
	opt.ServerKeys = []sdg.Key{sdg.Key(fake.Long.Public)}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g, err := sdg.Dial(ctx, []sdg.Endpoint{
		{Host: host, Port: brokenPort},
		{Host: fake.Host(), Port: fake.Port()},
	}, id, opt)
	if err != nil {
		t.Fatalf("Dial should have fallen back after post-WELC failure: %v", err)
	}
	_ = g.Close()
}

// TestGridCallReportsDisconnectCause checks that calling Connect on a grid
// connection that died with an error reports that underlying error instead of
// hiding it behind ErrClosed.
func TestGridCallReportsDisconnectCause(t *testing.T) {
	fake := startGrid(t)
	closeCh := make(chan func(), 1)
	fake.OnGridAuth = func(_ sdgtest.Key, closeConn func()) {
		closeCh <- closeConn
	}

	g := dial(t, fake)
	closeServerConn := <-closeCh
	closeServerConn()

	select {
	case <-g.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("grid did not notice server closing")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var peer sdg.PeerID
	_, err := g.Connect(ctx, peer, "framedump")
	if err == nil {
		t.Fatal("Connect succeeded on a dead grid")
	}
	if errors.Is(err, sdg.ErrClosed) {
		t.Errorf("err = %v, want underlying disconnect error rather than ErrClosed", err)
	}
}
