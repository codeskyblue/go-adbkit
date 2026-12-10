package tcpusb

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPacketReaderRejectsOversizedPacket(t *testing.T) {
	header := Assemble(A_OPEN, 1, 0, nil)
	binary.LittleEndian.PutUint32(header[12:16], 0x7fffffff)

	_, err := NewPacketReader(bytes.NewReader(header)).ReadPacket()
	if err == nil {
		t.Fatal("expected oversized packet to be rejected")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSocketWriteHonorsWriteTimeout(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()

	s := newSocket(nil, client, nil, ServerOptions{
		WriteTimeout: 100 * time.Millisecond,
	}, buildDeviceID("test-serial"), nil)
	defer s.End()

	start := time.Now()
	err := s.Write(bytes.Repeat([]byte{'x'}, 4096))
	if err == nil {
		t.Fatal("expected write timeout")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("write blocked for %v despite write timeout", elapsed)
	}
}

func TestSocketEndConcurrent(t *testing.T) {
	socket := newSocket(nil, &bufferConn{}, nil, ServerOptions{}, nil, newKeyStore())

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			socket.End()
		}()
	}
	wg.Wait()

	if !socket.ended {
		t.Error("socket was not marked as ended")
	}
	if err := socket.Write([]byte("x")); err == nil {
		t.Error("Write() after End() succeeded")
	}
}
