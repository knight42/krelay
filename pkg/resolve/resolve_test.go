package resolve

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/knight42/krelay/pkg/ports"
)

func TestPodSpecPorts(t *testing.T) {
	testCases := map[string]struct {
		podSpec  corev1.PodSpec
		expected *ports.Declared
	}{
		"no ports": {
			podSpec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Ports: []corev1.ContainerPort{
							{
								Name:          "test",
								ContainerPort: 123,
							},
						},
					},
				},
			},
			expected: &ports.Declared{
				Names:     map[string]ports.NamedPort{},
				Protocols: map[uint16][]string{},
			},
		},
		"same port with different protocols": {
			podSpec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Ports: []corev1.ContainerPort{
							{
								Name:          "tcp-dns",
								ContainerPort: 53,
								Protocol:      corev1.ProtocolTCP,
							},
							{
								Name:          "test",
								ContainerPort: 80,
								Protocol:      corev1.ProtocolTCP,
							},
						},
					},
					{
						Ports: []corev1.ContainerPort{
							{
								Name:          "udp-dns",
								ContainerPort: 53,
								Protocol:      corev1.ProtocolUDP,
							},
						},
					},
				},
			},
			expected: &ports.Declared{
				Names: map[string]ports.NamedPort{
					"tcp-dns": {
						Port:     53,
						Protocol: ports.ProtocolTCP,
					},
					"udp-dns": {
						Port:     53,
						Protocol: ports.ProtocolUDP,
					},
					"test": {
						Port:     80,
						Protocol: ports.ProtocolTCP,
					},
				},
				Protocols: map[uint16][]string{
					53: {ports.ProtocolTCP, ports.ProtocolUDP},
					80: {ports.ProtocolTCP},
				},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			ports := podSpecPorts(&tc.podSpec)
			r.Equal(tc.expected, ports)
		})
	}
}

func TestDeclaredPorts(t *testing.T) {
	testCases := map[string]struct {
		obj      runtime.Object
		expected *ports.Declared
	}{
		"service": {
			obj: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:     "tcp-dns",
							Port:     53,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Name:     "udp-dns",
							Port:     53,
							Protocol: corev1.ProtocolUDP,
						},
					},
				},
			},
			expected: &ports.Declared{
				Names: map[string]ports.NamedPort{
					"tcp-dns": {
						Port:     53,
						Protocol: ports.ProtocolTCP,
					},
					"udp-dns": {
						Port:     53,
						Protocol: ports.ProtocolUDP,
					},
				},
				Protocols: map[uint16][]string{
					53: {ports.ProtocolTCP, ports.ProtocolUDP},
				},
			},
		},
		"deployment": {
			obj: &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Ports: []corev1.ContainerPort{
										{
											Name:          "tcp-dns",
											ContainerPort: 53,
											Protocol:      corev1.ProtocolTCP,
										},
										{
											Name:          "udp-dns",
											ContainerPort: 53,
											Protocol:      corev1.ProtocolUDP,
										},
									},
								},
								{
									Ports: []corev1.ContainerPort{
										{
											Name:          "test",
											ContainerPort: 8080,
											Protocol:      corev1.ProtocolTCP,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &ports.Declared{
				Names: map[string]ports.NamedPort{
					"tcp-dns": {
						Port:     53,
						Protocol: ports.ProtocolTCP,
					},
					"udp-dns": {
						Port:     53,
						Protocol: ports.ProtocolUDP,
					},
					"test": {
						Port:     8080,
						Protocol: ports.ProtocolTCP,
					},
				},
				Protocols: map[uint16][]string{
					53:   {ports.ProtocolTCP, ports.ProtocolUDP},
					8080: {ports.ProtocolTCP},
				},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := declaredPorts(tc.obj)
			r.NoError(err)
			r.Equal(tc.expected, got)
		})
	}
}

func TestParseDeclaredPorts(t *testing.T) {
	testCases := map[string]struct {
		obj         runtime.Object
		args        []string
		expected    []ports.PortPair
		expectedErr error
	}{
		"port name as remote port": {
			args: []string{"udp-dns", ":tcp-dns", "5353:udp-dns"},
			obj: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:     "udp-dns",
							Port:     53,
							Protocol: corev1.ProtocolUDP,
						},
						{
							Name:     "tcp-dns",
							Port:     53,
							Protocol: corev1.ProtocolTCP,
						},
					},
				},
			},
			expected: []ports.PortPair{
				{
					LocalPort:  53,
					RemotePort: 53,
					Protocol:   ports.ProtocolUDP,
				},
				{
					LocalPort:  0,
					RemotePort: 53,
					Protocol:   ports.ProtocolTCP,
				},
				{
					LocalPort:  5353,
					RemotePort: 53,
					Protocol:   ports.ProtocolUDP,
				},
			},
		},
		"automatically determine protocol": {
			args: []string{"5353:53", "8080"},
			obj: &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Ports: []corev1.ContainerPort{
										{
											Name:          "tcp",
											ContainerPort: 8080,
											Protocol:      corev1.ProtocolTCP,
										},
										{
											Name:          "udp",
											ContainerPort: 53,
											Protocol:      corev1.ProtocolUDP,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: []ports.PortPair{
				{
					LocalPort:  5353,
					RemotePort: 53,
					Protocol:   ports.ProtocolUDP,
				},
				{
					LocalPort:  8080,
					RemotePort: 8080,
					Protocol:   ports.ProtocolTCP,
				},
			},
		},
		"override protocol": {
			args: []string{"5353@tcp"},
			obj: &appsv1.DaemonSet{
				Spec: appsv1.DaemonSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Ports: []corev1.ContainerPort{
										{
											Name:          "udp",
											ContainerPort: 53,
											Protocol:      corev1.ProtocolUDP,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: []ports.PortPair{
				{
					LocalPort:  5353,
					RemotePort: 5353,
					Protocol:   ports.ProtocolTCP,
				},
			},
		},
		"ambiguous protocol": {
			args: []string{"8080"},
			obj: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Ports: []corev1.ContainerPort{
								{
									Name:          "tcp",
									ContainerPort: 8080,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "udp",
									ContainerPort: 8080,
									Protocol:      corev1.ProtocolUDP,
								},
							},
						},
					},
				},
			},
			expectedErr: fmt.Errorf("ambiguous protocol of port: 8080: [tcp udp]"),
		},
		"port name not found": {
			args:        []string{"no-such-port"},
			obj:         &appsv1.Deployment{},
			expectedErr: fmt.Errorf(`port name not found: "no-such-port"`),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			declared, err := declaredPorts(tc.obj)
			r.NoError(err)
			got, err := ports.Parse(tc.args, declared)
			if tc.expectedErr != nil {
				r.Equal(tc.expectedErr, err)
				return
			}
			r.NoError(err)
			r.Equal(tc.expected, got)
		})
	}
}
