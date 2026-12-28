package charttest

import (
	"net/netip"
	"slices"
	"strconv"
	"testing"
)

// Network answers whether NetworkPolicy objects let one endpoint open a TCP connection to another.
type Network struct {
	namespace string
	objects   Objects
}

// Endpoint is a pod, or an address outside the cluster when Address is set.
type Endpoint struct {
	Namespace string
	Labels    map[string]string
	Address   string
	ports     map[string]int
}

func NewNetwork(namespace string, objects ...Objects) Network {
	return Network{namespace, slices.Concat(objects...)}
}

func (n Network) namespaceOf(object Object) string {
	if namespace := Text(object, "metadata.namespace"); namespace != "" {
		return namespace
	}
	return n.namespace
}

// Pod finds a workload by name and returns the endpoint its pods have.
func (n Network) Pod(t testing.TB, name string) Endpoint {
	t.Helper()
	for _, object := range n.objects {
		template := PodTemplate(object)
		if template == nil || object.Name() != name {
			continue
		}
		pod := Endpoint{Namespace: n.namespaceOf(object), Labels: stringMap(At(template, "metadata.labels")), ports: map[string]int{}}
		for _, container := range Containers(object) {
			for _, port := range List(container, "ports") {
				number, _ := At(port, "containerPort").(int)
				pod.ports[Text(port, "name")] = number
			}
		}
		return pod
	}
	t.Fatalf("no workload named %s", name)
	return Endpoint{}
}

func (n Network) Allows(from, to Endpoint, port int) bool {
	return n.side("Egress", from, to, to, port) && n.side("Ingress", to, from, to, port)
}

// Isolates reports whether some policy governs the given direction of the pod's traffic.
func (n Network) Isolates(direction string, pod Endpoint) bool {
	return len(n.policies(direction, pod)) > 0
}

func (n Network) policies(direction string, pod Endpoint) []Object {
	if pod.Address != "" {
		return nil
	}
	var selecting []Object
	for _, policy := range n.objects.Kind("NetworkPolicy") {
		types, listed := At(policy, "spec.policyTypes").([]any)
		applies := slices.Contains(types, any(direction))
		if !listed {
			applies = direction == "Ingress" || At(policy, "spec.egress") != nil
		}
		if applies && n.namespaceOf(policy) == pod.Namespace && selects(At(policy, "spec.podSelector"), pod.Labels) {
			selecting = append(selecting, policy)
		}
	}
	return selecting
}

func (n Network) side(direction string, governed, peer, destination Endpoint, port int) bool {
	policies := n.policies(direction, governed)
	if len(policies) == 0 {
		return true
	}
	rules, peers := "spec.egress", "to"
	if direction == "Ingress" {
		rules, peers = "spec.ingress", "from"
	}
	for _, policy := range policies {
		for _, rule := range List(policy, rules) {
			if portMatches(List(rule, "ports"), destination, port) && n.peerMatches(List(rule, peers), peer, n.namespaceOf(policy)) {
				return true
			}
		}
	}
	return false
}

func portMatches(ports []Object, destination Endpoint, port int) bool {
	if len(ports) == 0 {
		return true
	}
	for _, candidate := range ports {
		if protocol := Text(candidate, "protocol"); protocol != "" && protocol != "TCP" {
			continue
		}
		switch number := At(candidate, "port").(type) {
		case int:
			end, ranged := At(candidate, "endPort").(int)
			if number == port || ranged && number <= port && port <= end {
				return true
			}
		case string:
			if destination.ports[number] == port {
				return true
			}
		case nil:
			return true
		}
	}
	return false
}

func (n Network) peerMatches(peers []Object, endpoint Endpoint, policyNamespace string) bool {
	if len(peers) == 0 {
		return true
	}
	for _, peer := range peers {
		if block := At(peer, "ipBlock"); block != nil {
			if endpoint.Address != "" && blockContains(block, endpoint.Address) {
				return true
			}
			continue
		}
		if endpoint.Address != "" {
			continue
		}
		namespaces := At(peer, "namespaceSelector")
		if namespaces == nil && endpoint.Namespace != policyNamespace {
			continue
		}
		if namespaces != nil && !selects(namespaces, n.namespaceLabels(endpoint.Namespace)) {
			continue
		}
		if selects(At(peer, "podSelector"), endpoint.Labels) {
			return true
		}
	}
	return false
}

func (n Network) namespaceLabels(name string) map[string]string {
	labels := map[string]string{}
	if namespace := n.objects.Find("Namespace", name); namespace != nil {
		labels = stringMap(At(namespace, "metadata.labels"))
	}
	labels["kubernetes.io/metadata.name"] = name
	return labels
}

func blockContains(block any, address string) bool {
	ip := netip.MustParseAddr(address)
	contains := func(cidr string) bool {
		prefix, err := netip.ParsePrefix(cidr)
		return err == nil && prefix.Contains(ip)
	}
	except, _ := At(block, "except").([]any)
	return contains(Text(block, "cidr")) && !slices.ContainsFunc(except, func(cidr any) bool {
		text, _ := cidr.(string)
		return contains(text)
	})
}

func selects(selector any, labels map[string]string) bool {
	for key, want := range stringMap(At(selector, "matchLabels")) {
		if got, ok := labels[key]; !ok || got != want {
			return false
		}
	}
	for _, expression := range List(selector, "matchExpressions") {
		got, exists := labels[Text(expression, "key")]
		values, _ := At(expression, "values").([]any)
		listed := exists && slices.Contains(values, any(got))
		matched := false
		switch Text(expression, "operator") {
		case "In":
			matched = listed
		case "NotIn":
			matched = !listed
		case "Exists":
			matched = exists
		case "DoesNotExist":
			matched = !exists
		}
		if !matched {
			return false
		}
	}
	return true
}

func stringMap(value any) map[string]string {
	out := map[string]string{}
	source, _ := value.(map[string]any)
	for key, item := range source {
		switch text := item.(type) {
		case string:
			out[key] = text
		case bool:
			out[key] = strconv.FormatBool(text)
		case int:
			out[key] = strconv.Itoa(text)
		}
	}
	return out
}
