package protocol

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUDPFrame(t *testing.T) {
	r := require.New(t)
	buf := make([]byte, MaxUDPFrameLen)
	n := copy(buf[UDPFrameHeaderLen:], "012")
	frame := UDPFrame(buf, n)
	r.Equal([]byte{0x00, 0x03, 0x30, 0x31, 0x32}, frame)

	out := make([]byte, MaxUDPFrameLen)
	n, err := ReadUDPFrame(bytes.NewReader(frame), out)
	r.NoError(err)
	r.Equal("012", string(out[:n]))
}
