package tcpusb

import (
	"sync"
	"testing"
)

func TestSocketEndConcurrent(t *testing.T) {
	socket := newSocket(nil, &bufferConn{}, nil, newKeyStore())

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
