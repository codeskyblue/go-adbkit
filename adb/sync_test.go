package adb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
)

// readSyncCommand reads a sync command plus its length-prefixed argument.
func readSyncCommand(r io.Reader) (string, []byte, error) {
	cmd := make([]byte, 4)
	if _, err := io.ReadFull(r, cmd); err != nil {
		return "", nil, err
	}
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return "", nil, err
	}
	length := binary.LittleEndian.Uint32(lenBuf)
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return "", nil, err
	}
	return string(cmd), data, nil
}

// readSyncCommandWithValue reads a sync command followed by a 4-byte value
// (the payload length for DATA, the mtime for DONE).
func readSyncCommandWithValue(r io.Reader) (string, uint32, error) {
	cmd := make([]byte, 4)
	if _, err := io.ReadFull(r, cmd); err != nil {
		return "", 0, err
	}
	valueBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, valueBuf); err != nil {
		return "", 0, err
	}
	return string(cmd), binary.LittleEndian.Uint32(valueBuf), nil
}

// TestSyncServicePushStreamsChunks verifies that Push does not need the whole
// input in memory and splits it at DATA_MAX_LENGTH boundaries.
func TestSyncServicePushStreamsChunks(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	payload := bytes.Repeat([]byte("x"), DATA_MAX_LENGTH*2+10)

	type pushResult struct {
		chunks   []int
		received int
		err      error
	}
	resultCh := make(chan pushResult, 1)

	go func() {
		var result pushResult

		cmd, _, err := readSyncCommand(server)
		if err != nil || cmd != SYNC_SEND {
			result.err = fmt.Errorf("SEND: cmd=%q err=%w", cmd, err)
			resultCh <- result
			return
		}

		for {
			cmd, value, err := readSyncCommandWithValue(server)
			if err != nil {
				result.err = err
				resultCh <- result
				return
			}
			switch cmd {
			case SYNC_DATA:
				data := make([]byte, value)
				if _, err := io.ReadFull(server, data); err != nil {
					result.err = err
					resultCh <- result
					return
				}
				result.chunks = append(result.chunks, len(data))
				result.received += len(data)
			case SYNC_DONE:
				_, err := server.Write([]byte(StatusOkay + "0000"))
				result.err = err
				resultCh <- result
				return
			default:
				result.err = fmt.Errorf("unexpected sync command %q", cmd)
				resultCh <- result
				return
			}
		}
	}()

	service := &SyncService{conn: client}
	if err := service.Push(bytes.NewReader(payload), "/data/local/tmp/big.bin", SyncPushOptions{}); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	result := <-resultCh
	if result.err != nil {
		t.Fatalf("server error = %v", result.err)
	}
	if result.received != len(payload) {
		t.Fatalf("received %d bytes, want %d", result.received, len(payload))
	}
	wantChunks := []int{DATA_MAX_LENGTH, DATA_MAX_LENGTH, 10}
	if len(result.chunks) != len(wantChunks) {
		t.Fatalf("chunks = %v, want %v", result.chunks, wantChunks)
	}
	for i := range wantChunks {
		if result.chunks[i] != wantChunks[i] {
			t.Fatalf("chunks = %v, want %v", result.chunks, wantChunks)
		}
	}
}
