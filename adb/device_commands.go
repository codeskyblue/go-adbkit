package adb

import (
	"bufio"
	"io"
	"net"
)

// ReadAllFromConn reads all data from a connection until closed
func ReadAllFromConn(conn net.Conn) ([]byte, error) {
	defer conn.Close()
	return io.ReadAll(bufio.NewReader(conn))
}
