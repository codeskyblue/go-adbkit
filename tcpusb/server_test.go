package tcpusb

import (
	"crypto/rsa"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// dialAndAuthenticate performs a full CNXN/AUTH handshake against addr and
// expects to end up authorized.
func dialAndAuthenticate(addr string, key *rsa.PrivateKey) error {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	reader := NewPacketReader(conn)
	if _, err := conn.Write(Assemble(A_CNXN, Swap32(1), 4096, []byte("host::test\x00"))); err != nil {
		return err
	}

	challenge, err := reader.ReadPacket()
	if err != nil {
		return err
	}
	if challenge.Command != A_AUTH || challenge.Arg0 != AUTH_TOKEN {
		return fmt.Errorf("want AUTH token, got %s", challenge)
	}

	signature, err := signToken(key, challenge.Data)
	if err != nil {
		return err
	}
	if _, err := conn.Write(Assemble(A_AUTH, AUTH_SIGNATURE, 0, signature)); err != nil {
		return err
	}

	response, err := reader.ReadPacket()
	if err != nil {
		return err
	}
	if response.Command != A_CNXN {
		return fmt.Errorf("want CNXN, got %s", response)
	}
	return nil
}

func waitForServerAddr(t *testing.T, server *Server) string {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if addr := server.Addr(); addr != nil {
			return addr.String()
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("server did not start listening")
	return ""
}

// startTestServer starts server on a random loopback port and closes it when
// the test finishes.
func startTestServer(t *testing.T, server *Server) string {
	t.Helper()

	listenErr := make(chan error, 1)
	go func() { listenErr <- server.Listen("127.0.0.1:0") }()
	addr := waitForServerAddr(t, server)

	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		select {
		case err := <-listenErr:
			if err != nil {
				t.Errorf("Listen() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Listen() did not return after Close()")
		}
	})

	return addr
}

func TestServerSetKnownPublicKeys(t *testing.T) {
	server := NewServer(nil, nil)
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E))

	if err := server.SetKnownPublicKeys([]string{encoded}); err != nil {
		t.Fatalf("SetKnownPublicKeys() error = %v", err)
	}
	if err := server.SetKnownPublicKeys([]string{"not a key"}); err == nil {
		t.Fatal("SetKnownPublicKeys() error = nil, want an error")
	}
}

func TestServerConcurrentHandshakes(t *testing.T) {
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E))

	server := NewServer(nil, nil)
	if err := server.SetKnownPublicKeys([]string{encoded}); err != nil {
		t.Fatalf("SetKnownPublicKeys() error = %v", err)
	}
	addr := startTestServer(t, server)

	const count = 12
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := dialAndAuthenticate(addr, privateKey); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

func TestServerSetKnownKeysWhileHandshaking(t *testing.T) {
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E))

	server := NewServer(nil, nil) // permissive, so clients are accepted either way
	addr := startTestServer(t, server)

	setterErr := make(chan error, 1)
	go func() {
		for i := 0; i < 50; i++ {
			if err := server.SetKnownPublicKeys([]string{encoded}); err != nil {
				setterErr <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
		setterErr <- nil
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := dialAndAuthenticate(addr, privateKey); err != nil {
				t.Errorf("handshake: %v", err)
			}
		}()
	}
	wg.Wait()

	if err := <-setterErr; err != nil {
		t.Errorf("SetKnownPublicKeys() error = %v", err)
	}
}

func TestServerCloseWithActiveConnections(t *testing.T) {
	server := NewServer(nil, nil)
	addr := startTestServer(t, server)

	const count = 8
	for i := 0; i < count; i++ {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { conn.Close() })

		// Leave the socket in the middle of authentication.
		if _, err := conn.Write(Assemble(A_CNXN, Swap32(1), 4096, nil)); err != nil {
			t.Fatalf("write CNXN: %v", err)
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() did not return with active connections")
	}
}
