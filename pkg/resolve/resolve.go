// Package resolve finds where the traffic for a target goes and which ports the
// target declares.
package resolve

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/knight42/krelay/pkg/kube"
	"github.com/knight42/krelay/pkg/ports"
	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/remoteaddr"
)

// Target resolves resource, which is "ip/ADDR", "host/NAME" or the TYPE/NAME
// of a Kubernetes object in namespace. It returns where the traffic for
// resource goes and the ports the object declares, or no ports for ip/ and
// host/.
func Target(kf *kube.Flags, cs kubernetes.Interface, namespace, resource string) (remoteaddr.Getter, ports.Declared, error) {
	addr, ok, err := StaticAddr(resource)
	if err != nil {
		return nil, ports.Declared{}, err
	}
	if ok {
		return remoteaddr.NewStaticAddr(addr), ports.Declared{}, nil
	}

	obj, err := kf.ToResourceBuilder().
		WithScheme(scheme.Scheme, scheme.Scheme.PrioritizedVersionsAllGroups()...).
		NamespaceParam(namespace).DefaultNamespace().
		ResourceNames("pods", resource).
		Do().Object()
	if err != nil {
		return nil, ports.Declared{}, err
	}
	getter, err := addrGetter(obj, cs, namespace)
	if err != nil {
		return nil, ports.Declared{}, err
	}
	declared, err := declaredPorts(obj)
	if err != nil {
		return nil, ports.Declared{}, err
	}
	return getter, declared, nil
}

// StaticAddr returns the address of an "ip/ADDR" or "host/NAME" resource. ok is
// false for any other resource.
func StaticAddr(resource string) (addr protocol.Addr, ok bool, err error) {
	kind, name, _ := strings.Cut(resource, "/")
	switch kind {
	case "ip":
		addr, err := protocol.AddrFromIP(name)
		if err != nil {
			return protocol.Addr{}, false, fmt.Errorf("invalid IP address: %q", name)
		}
		return addr, true, nil
	case "host":
		if name == "" {
			return protocol.Addr{}, false, fmt.Errorf("invalid host: %q", name)
		}
		return protocol.AddrFromHost(name), true, nil
	}
	return protocol.Addr{}, false, nil
}

func addrGetter(obj runtime.Object, cs kubernetes.Interface, ns string) (remoteaddr.Getter, error) {
	switch o := obj.(type) {
	case *corev1.Pod:
		addr, err := protocol.AddrFromIP(o.Status.PodIP)
		if err != nil {
			return nil, err
		}
		return remoteaddr.NewStaticAddr(addr), nil
	case *corev1.Service:
		return serviceAddrGetter(o, cs, ns)
	}

	ls, _, err := workload(obj)
	if err != nil {
		return nil, err
	}
	selector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return nil, err
	}
	return remoteaddr.NewDynamicAddr(cs, ns, selector.String())
}

func serviceAddrGetter(svc *corev1.Service, cs kubernetes.Interface, ns string) (remoteaddr.Getter, error) {
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return remoteaddr.NewStaticAddr(protocol.AddrFromHost(svc.Spec.ExternalName)), nil
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		addr, err := protocol.AddrFromIP(svc.Spec.ClusterIP)
		if err != nil {
			return nil, err
		}
		return remoteaddr.NewStaticAddr(addr), nil
	}
	if len(svc.Spec.Selector) == 0 {
		return nil, fmt.Errorf("service selector is empty")
	}
	return remoteaddr.NewDynamicAddr(cs, ns, labels.SelectorFromSet(svc.Spec.Selector).String())
}

func declaredPorts(obj runtime.Object) (ports.Declared, error) {
	switch o := obj.(type) {
	case *corev1.Pod:
		return podSpecPorts(&o.Spec), nil
	case *corev1.Service:
		d := newDeclared()
		for _, port := range o.Spec.Ports {
			addPort(d, port.Name, port.Port, port.Protocol)
		}
		return d, nil
	}

	_, spec, err := workload(obj)
	if err != nil {
		return ports.Declared{}, err
	}
	return podSpecPorts(spec), nil
}

// workload returns the pod selector and pod spec of a workload object.
func workload(obj runtime.Object) (*metav1.LabelSelector, *corev1.PodSpec, error) {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return o.Spec.Selector, &o.Spec.Template.Spec, nil
	case *appsv1.StatefulSet:
		return o.Spec.Selector, &o.Spec.Template.Spec, nil
	case *appsv1.ReplicaSet:
		return o.Spec.Selector, &o.Spec.Template.Spec, nil
	case *appsv1.DaemonSet:
		return o.Spec.Selector, &o.Spec.Template.Spec, nil
	}
	return nil, nil, fmt.Errorf("unknown object: %T", obj)
}

func podSpecPorts(spec *corev1.PodSpec) ports.Declared {
	d := newDeclared()
	for _, ct := range spec.Containers {
		for _, port := range ct.Ports {
			addPort(d, port.Name, port.ContainerPort, port.Protocol)
		}
	}
	return d
}

func newDeclared() ports.Declared {
	return ports.Declared{
		Names:     map[string]ports.NamedPort{},
		Protocols: map[uint16][]string{},
	}
}

func addPort(d ports.Declared, name string, port int32, proto corev1.Protocol) {
	po := uint16(port)
	p := strings.ToLower(string(proto))
	d.Names[name] = ports.NamedPort{Port: po, Protocol: p}
	d.Protocols[po] = append(d.Protocols[po], p)
}
