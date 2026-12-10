package tcpusb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const packetHeaderSize = 24

// maxPacketDataSize caps the declared size of an ADB packet. Real ADB payloads
// never exceed 1 MiB, and bounding it avoids huge allocations from bad input.
const maxPacketDataSize = 1 << 20

// PacketReader reads ADB packets from a stream.
type PacketReader struct {
	stream io.Reader
}

// NewPacketReader creates a new packet reader.
func NewPacketReader(stream io.Reader) *PacketReader {
	return &PacketReader{stream: stream}
}

// ReadPacket reads the next packet from the stream.
func (pr *PacketReader) ReadPacket() (*Packet, error) {
	var header [packetHeaderSize]byte
	if _, err := io.ReadFull(pr.stream, header[:]); err != nil {
		return nil, err
	}

	packet := &Packet{
		Command: binary.LittleEndian.Uint32(header[0:4]),
		Arg0:    binary.LittleEndian.Uint32(header[4:8]),
		Arg1:    binary.LittleEndian.Uint32(header[8:12]),
		Length:  binary.LittleEndian.Uint32(header[12:16]),
		Check:   binary.LittleEndian.Uint32(header[16:20]),
		Magic:   binary.LittleEndian.Uint32(header[20:24]),
	}

	if !packet.VerifyMagic() {
		return nil, errors.New("magic value mismatch")
	}

	// Bound the declared size before allocating the body. A malicious or
	// broken peer must not be able to force a huge allocation.
	if packet.Length > maxPacketDataSize {
		return nil, fmt.Errorf("packet too large: %d", packet.Length)
	}

	if packet.Length == 0 {
		return packet, nil
	}

	packet.Data = make([]byte, packet.Length)
	if _, err := io.ReadFull(pr.stream, packet.Data); err != nil {
		return nil, err
	}

	if !packet.VerifyChecksum() {
		return nil, errors.New("checksum mismatch")
	}

	return packet, nil
}
