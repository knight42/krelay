package ports

import (
	"fmt"
	"strconv"
	"strings"
)

// Declared lists the ports a target declares.
type Declared struct {
	Names     map[string]NamedPort
	Protocols map[uint16][]string
}

// NamedPort is a port a target declares under a name.
type NamedPort struct {
	Port     uint16
	Protocol string
}

// Parse parses port arguments such as "8080:http@tcp". A remote port may be
// a name, and a missing protocol is inferred, from the ports in declared, which
// is nil for a target that declares none.
func Parse(args []string, declared *Declared) ([]PortPair, error) {
	ret := make([]PortPair, 0, len(args))
	for _, arg := range args {
		var (
			proto    string
			portPair PortPair
		)

		protoIdx := strings.IndexRune(arg, '@')
		if protoIdx > 0 {
			if protoIdx < len(arg)-1 {
				proto = arg[protoIdx+1:]
				switch proto {
				case ProtocolTCP, ProtocolUDP:
				default:
					return nil, fmt.Errorf("unknown protocol: %q", proto)
				}
			}
			arg = arg[:protoIdx]
		}
		portPair.Protocol = proto
		enforceProtocol := len(proto) > 0

		var (
			localStr, remoteStr string
		)
		parts := strings.Split(arg, ":")
		switch len(parts) {
		case 1:
			remoteStr = parts[0]
		case 2:
			localStr, remoteStr = parts[0], parts[1]
			if len(localStr) == 0 {
				localStr = "0"
			}
		default:
			return nil, fmt.Errorf("invalid port format: %q", arg)
		}

		// determine the remote port and protocol
		remotePort, err := parsePort(remoteStr)
		if err != nil {
			if declared == nil {
				return nil, err
			}
			// assume it's a name of port
			port, ok := declared.Names[remoteStr]
			if !ok {
				return nil, fmt.Errorf("port name not found: %q", remoteStr)
			}
			portPair.RemotePort = port.Port
			if !enforceProtocol {
				portPair.Protocol = port.Protocol
			}
		} else {
			portPair.RemotePort = remotePort
			if !enforceProtocol && declared != nil {
				if protos, ok := declared.Protocols[remotePort]; ok {
					if len(protos) > 1 {
						return nil, fmt.Errorf("ambiguous protocol of port: %d: %v", remotePort, protos)
					}
					portPair.Protocol = protos[0]
				}
			}
		}
		if len(portPair.Protocol) == 0 {
			// fallback to TCP
			portPair.Protocol = ProtocolTCP
		}

		// determine the local port
		if len(localStr) == 0 {
			portPair.LocalPort = portPair.RemotePort
		} else {
			portPair.LocalPort, err = parsePort(localStr)
			if err != nil {
				return nil, err
			}
		}

		ret = append(ret, portPair)
	}
	return ret, nil
}

func parsePort(s string) (uint16, error) {
	port, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid port: %q", s)
	}
	return uint16(port), nil
}
