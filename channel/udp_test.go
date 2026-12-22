package channel

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestUDPRoundTrip(t *testing.T) {
	// The outstation end binds a known port and learns its peer from the
	// first datagram, which is how a real one answers whichever master polls.
	server := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = server.Close() })

	sc, err := server.Connect(t.Context())
	if err != nil {
		t.Fatalf("bind: %v", err)
	}

	addr := ServerAddr(server)
	if addr == nil {
		t.Fatal("the UDP channel did not report its address")
	}

	client := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0", RemoteAddr: addr.String()})
	t.Cleanup(func() { _ = client.Close() })

	cc, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("client bind: %v", err)
	}

	frame := []byte{0x05, 0x64, 0x05, 0xC0, 0x0A, 0x00, 0x01, 0x00, 0xB1, 0xAC}
	if _, err := cc.Write(frame); err != nil {
		t.Fatalf("write: %v", err)
	}

	buf := make([]byte, 64)
	setDeadline(t, sc, 3*time.Second)
	n, err := sc.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != string(frame) {
		t.Errorf("got % x, want % x", buf[:n], frame)
	}

	// Having heard from the client, the server can now answer it without ever
	// having been configured with its address.
	if _, err := sc.Write([]byte{0x05, 0x64}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	setDeadline(t, cc, 3*time.Second)
	if _, err := cc.Read(buf); err != nil {
		t.Fatalf("client read: %v", err)
	}
}

// TestUDPWriteBeforePeerKnown covers an outstation that has never been polled:
// it has nowhere to send, and must say so rather than panic.
func TestUDPWriteBeforePeerKnown(t *testing.T) {
	c := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = c.Close() })

	conn, err := c.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{0x05, 0x64}); err == nil {
		t.Error("writing with no peer known should fail")
	}
}

// TestUDPReconnectReturnsSameSocket covers the fact that a datagram socket has
// no connection to re-establish: a session that reconnects must find its
// binding intact rather than losing the port.
func TestUDPReconnectReturnsSameSocket(t *testing.T) {
	c := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = c.Close() })

	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := ServerAddr(c).String()

	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if second := ServerAddr(c).String(); second != first {
		t.Errorf("reconnecting rebound the socket: %s → %s", first, second)
	}
}

func TestUDPClosed(t *testing.T) {
	c := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	_ = c.Close()
	if _, err := c.Connect(t.Context()); err == nil {
		t.Error("a closed channel should refuse to connect")
	}
}

func TestUDPBadAddress(t *testing.T) {
	c := UDPChannel(UDPConfig{LocalAddr: "not-an-address"})
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Connect(t.Context()); err == nil {
		t.Error("an unparsable address should fail")
	}
}

func setDeadline(t *testing.T, rw io.ReadWriteCloser, d time.Duration) {
	t.Helper()
	u, ok := rw.(*udpConn)
	if !ok {
		return
	}
	u.ch.mu.Lock()
	conn := u.ch.conn
	u.ch.mu.Unlock()
	if conn != nil {
		_ = conn.SetReadDeadline(time.Now().Add(d))
	}
}

var _ net.Addr = (*net.UDPAddr)(nil)

func udpPair(t *testing.T) (server, client io.ReadWriteCloser) {
	t.Helper()
	sch := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = sch.Close() })
	sc, err := sch.Connect(t.Context())
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	cch := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0", RemoteAddr: ServerAddr(sch).String()})
	t.Cleanup(func() { _ = cch.Close() })
	cc, err := cch.Connect(t.Context())
	if err != nil {
		t.Fatalf("client bind: %v", err)
	}
	return sc, cc
}

// A datagram larger than the caller's buffer used to lose everything past it.
// It is now handed out across as many Reads as it takes.
func TestUDPDatagramLargerThanTheReadBufferIsDeliveredWhole(t *testing.T) {
	sc, cc := udpPair(t)

	msg := make([]byte, 1000)
	for i := range msg {
		msg[i] = byte(i)
	}
	if _, err := cc.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}

	setDeadline(t, sc, 3*time.Second)
	var got []byte
	buf := make([]byte, 292) // one link frame, as a session reads
	for len(got) < len(msg) {
		n, err := sc.Read(buf)
		if err != nil {
			t.Fatalf("read after %d octets: %v", len(got), err)
		}
		got = append(got, buf[:n]...)
	}
	if string(got) != string(msg) {
		t.Errorf("the datagram came back altered (%d octets)", len(got))
	}
}

// The frames of one message leave as one datagram, and a write outside a
// message is still a datagram of its own.
func TestUDPMessageFramesShareADatagram(t *testing.T) {
	sc, cc := udpPair(t)

	mw := cc.(interface {
		BeginMessage()
		EndMessage() error
	})
	mw.BeginMessage()
	for _, part := range []string{"aaaa", "bbbb", "cccc"} {
		if _, err := cc.Write([]byte(part)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if err := mw.EndMessage(); err != nil {
		t.Fatalf("end message: %v", err)
	}
	if _, err := cc.Write([]byte("dd")); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Read datagram by datagram with a buffer big enough to see each whole.
	raw := sc.(*udpConn)
	setDeadline(t, sc, 3*time.Second)
	buf := make([]byte, 64)
	n, err := raw.Read(buf)
	if err != nil || string(buf[:n]) != "aaaabbbbcccc" {
		t.Fatalf("first datagram = %q, %v; want the three frames together", buf[:n], err)
	}
	n, err = raw.Read(buf)
	if err != nil || string(buf[:n]) != "dd" {
		t.Fatalf("second datagram = %q, %v; want the write outside the message alone", buf[:n], err)
	}
}

// An outstation without a configured peer answers each request to the
// endpoint it came from, not to whichever master it heard first.
func TestUDPRepliesToTheLatestSender(t *testing.T) {
	server := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = server.Close() })
	sc, err := server.Connect(t.Context())
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	addr := ServerAddr(server).String()

	exchange := func(name string) {
		t.Helper()
		client := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0", RemoteAddr: addr})
		t.Cleanup(func() { _ = client.Close() })
		cc, err := client.Connect(t.Context())
		if err != nil {
			t.Fatalf("%s: bind: %v", name, err)
		}
		if _, err := cc.Write([]byte{0x05, 0x64}); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}
		buf := make([]byte, 64)
		setDeadline(t, sc, 3*time.Second)
		if _, err := sc.Read(buf); err != nil {
			t.Fatalf("%s: server read: %v", name, err)
		}
		if _, err := sc.Write([]byte(name)); err != nil {
			t.Fatalf("%s: reply: %v", name, err)
		}
		setDeadline(t, cc, time.Second)
		n, err := cc.Read(buf)
		if err != nil {
			t.Fatalf("%s: the reply did not come back to the sender: %v", name, err)
		}
		if string(buf[:n]) != name {
			t.Fatalf("%s: got %q", name, buf[:n])
		}
	}

	exchange("first")
	exchange("second")
}

// A configured peer is not replaced by a datagram from somewhere else.
func TestUDPConfiguredPeerIsKept(t *testing.T) {
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	c := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0", RemoteAddr: peer.LocalAddr().String()})
	t.Cleanup(func() { _ = c.Close() })
	conn, err := c.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	stranger, err := net.DialUDP("udp", nil, ServerAddr(c).(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Close() })
	if _, err := stranger.Write([]byte{0x05, 0x64}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	setDeadline(t, conn, 3*time.Second)
	if _, err := conn.Read(buf); err != nil {
		t.Fatal(err)
	}

	if _, err := conn.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, _, err := peer.ReadFromUDP(buf); err != nil || string(buf[:n]) != "hi" {
		t.Fatalf("the configured peer did not get the reply: %q %v", buf[:n], err)
	}
}

// A sender the session's check refuses is neither delivered nor made the
// peer: replies keep going to the last one accepted. With PinPeer the first
// sender stays the peer whatever the check would say.
func TestUDPNewSenderIsCheckedBeforeItIsFollowed(t *testing.T) {
	for _, pin := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "pinned"}[pin], func(t *testing.T) {
			ch := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0", PinPeer: pin})
			t.Cleanup(func() { _ = ch.Close() })
			conn, err := ch.Connect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			local := ServerAddr(ch).(*net.UDPAddr)
			var peers [2]*net.UDPConn
			for i := range peers {
				if peers[i], err = net.DialUDP("udp", nil, local); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = peers[i].Close() })
			}
			first := unmap(peers[0].LocalAddr().(*net.UDPAddr).AddrPort())
			var checked []netip.AddrPort
			conn.(*udpConn).SetPeerCheck(func(ap netip.AddrPort) bool {
				checked = append(checked, ap)
				return pin || ap == first
			})

			for _, m := range []struct {
				from int
				data string
			}{{0, "one"}, {1, "intruder"}, {1, ""}, {0, "two"}} {
				if _, err := peers[m.from].Write([]byte(m.data)); err != nil {
					t.Fatal(err)
				}
			}
			setDeadline(t, conn, 3*time.Second)
			buf := make([]byte, 64)
			for _, want := range []string{"one", "two"} {
				n, err := conn.Read(buf)
				if err != nil || string(buf[:n]) != want {
					t.Fatalf("read %q, %v; want %q", buf[:n], err, want)
				}
			}
			if want := map[bool]int{false: 2, true: 1}[pin]; len(checked) != want {
				t.Errorf("checked %v, want %d senders", checked, want)
			}
			if _, err := conn.Write([]byte("reply")); err != nil {
				t.Fatal(err)
			}
			_ = peers[0].SetReadDeadline(time.Now().Add(3 * time.Second))
			if n, err := peers[0].Read(buf); err != nil || string(buf[:n]) != "reply" {
				t.Fatalf("the accepted peer got %q, %v", buf[:n], err)
			}
		})
	}
}

// A closed connection stops reading the shared socket, so what arrives next
// goes to the connection that replaces it.
func TestUDPCloseEndsTheReader(t *testing.T) {
	server := UDPChannel(UDPConfig{LocalAddr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = server.Close() })
	old, err := server.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := old.Read(make([]byte, 64))
		ended <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the reader block on the socket
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("Read: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return")
	}

	next, err := server.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("udp", ServerAddr(server).String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	setDeadline(t, next, 2*time.Second)
	n, err := next.Read(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Errorf("Read = %q, %v", buf[:n], err)
	}
}
