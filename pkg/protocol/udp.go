package protocol

import (
	"encoding/binary"
	"io"
	"math"
)

// A UDP datagram crosses a stream as a frame: its length as a big-endian
// uint16, then the datagram.
const (
	UDPFrameHeaderLen = 2
	MaxUDPFrameLen    = UDPFrameHeaderLen + math.MaxUint16
)

// UDPFrame prefixes the n-byte datagram at buf[UDPFrameHeaderLen:] with its
// length and returns the frame.
func UDPFrame(buf []byte, n int) []byte {
	binary.BigEndian.PutUint16(buf, uint16(n))
	return buf[:UDPFrameHeaderLen+n]
}

// ReadUDPFrame reads one frame from r into buf, which must hold
// math.MaxUint16 bytes, and returns the datagram length.
func ReadUDPFrame(r io.Reader, buf []byte) (int, error) {
	var hdr [UDPFrameHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, err
	}
	return io.ReadFull(r, buf[:binary.BigEndian.Uint16(hdr[:])])
}
