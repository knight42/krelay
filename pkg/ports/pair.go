package ports

// Protocols a port can forward.
const (
	ProtocolTCP = "tcp"
	ProtocolUDP = "udp"
)

// PortPair consists of localPort, remotePort and the protocol.
type PortPair struct {
	LocalPort  uint16
	RemotePort uint16
	Protocol   string
}
