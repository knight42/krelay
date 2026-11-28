package protocol

// Protocols a Header can request.
const (
	TCP byte = iota
	UDP
	Keepalive
)

// ServerPort is the port krelay-server listens on in its pod.
const ServerPort = 9527
