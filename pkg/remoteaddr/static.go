package remoteaddr

import (
	"github.com/knight42/krelay/pkg/protocol"
)

type staticAddr struct {
	addr protocol.Addr
}

var _ Getter = (*staticAddr)(nil)

func (s *staticAddr) Get() (protocol.Addr, error) {
	return s.addr, nil
}
