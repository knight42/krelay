package ports

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParsePorts(t *testing.T) {
	testCases := map[string]struct {
		args        []string
		expected    []PortPair
		expectedErr error
	}{
		"simple": {
			args: []string{"5353@udp", ":8080", "8443:443@tcp"},
			expected: []PortPair{
				{
					LocalPort:  5353,
					RemotePort: 5353,
					Protocol:   ProtocolUDP,
				},
				{
					LocalPort:  0,
					RemotePort: 8080,
					Protocol:   ProtocolTCP,
				},
				{
					LocalPort:  8443,
					RemotePort: 443,
					Protocol:   ProtocolTCP,
				},
			},
		},
		"unknown protocol": {
			args:        []string{"8080@sctp"},
			expectedErr: fmt.Errorf(`unknown protocol: "sctp"`),
		},
		"invalid port format": {
			args:        []string{"1:2:3"},
			expectedErr: fmt.Errorf(`invalid port format: "1:2:3"`),
		},
		"invalid remote port": {
			args:        []string{"foo"},
			expectedErr: fmt.Errorf(`invalid port: "foo"`),
		},
		"invalid local port": {
			args:        []string{"foo:123"},
			expectedErr: fmt.Errorf(`invalid port: "foo"`),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := Parse(tc.args, nil)
			if tc.expectedErr != nil {
				r.Equal(tc.expectedErr, err)
				return
			}
			r.NoError(err)
			r.Equal(tc.expected, got)
		})
	}
}
