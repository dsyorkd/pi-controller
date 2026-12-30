package k8s

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TopologyNode is a Kubernetes node as the network map needs it.
type TopologyNode struct {
	Name       string   `json:"name"`
	InternalIP string   `json:"internal_ip"`
	PodCIDRs   []string `json:"pod_cidrs"`
	Ready      bool     `json:"ready"`
	Pods       int      `json:"pods"` // pods scheduled on this node
}

// TopologyPolicy is a NetworkPolicy reduced to what the map shows.
type TopologyPolicy struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// AllPods is true when the policy selects every pod in its namespace.
	AllPods bool `json:"all_pods"`
	// Ingress and Egress say which directions the policy restricts.
	Ingress bool `json:"ingress"`
	Egress  bool `json:"egress"`
	// DenyAll is true for a policy that selects every pod and allows nothing in
	// a restricted direction: a default-deny.
	DenyAll bool `json:"deny_all"`
}

// TopologyIngress is an Ingress and where it answers.
type TopologyIngress struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Class     string   `json:"class,omitempty"`
	Hosts     []string `json:"hosts"`
	Addresses []string `json:"addresses"`
	Services  []string `json:"services"` // backing services in the same namespace
}

// NetworkTopology is the virtual network a cluster builds on top of its nodes.
type NetworkTopology struct {
	Nodes     []TopologyNode    `json:"nodes"`
	Services  []ServiceInfo     `json:"services"`
	Ingresses []TopologyIngress `json:"ingresses"`
	// PolicyCount is the number of NetworkPolicies, by namespace.
	PolicyCount map[string]int   `json:"policy_count"`
	Policies    []TopologyPolicy `json:"policies"`
}

// maxTopologyPods bounds the pod count: pods are listed in pages of this size
// and counted, never kept, so a big cluster costs time but not memory.
const maxTopologyPods = 500

// NetworkTopology reads the nodes, services, ingresses and network policies of
// the whole cluster with one list call each. Ingresses and policies are
// optional: a cluster that denies or lacks them still returns the rest.
func (c *Client) NetworkTopology(ctx context.Context) (*NetworkTopology, error) {
	nodes, err := c.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	svcs, err := c.ListServices(ctx, "")
	if err != nil {
		return nil, err
	}
	t := &NetworkTopology{Nodes: []TopologyNode{}, Services: svcs, Ingresses: []TopologyIngress{}, PolicyCount: map[string]int{}, Policies: []TopologyPolicy{}}
	podsOn := c.countPodsByNode(ctx)
	for _, n := range nodes.Items {
		tn := TopologyNode{Name: n.Name, PodCIDRs: append([]string{}, n.Spec.PodCIDRs...)}
		for _, a := range n.Status.Addresses {
			if a.Type == "InternalIP" && tn.InternalIP == "" {
				tn.InternalIP = a.Address
			}
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == "Ready" {
				tn.Ready = cond.Status == "True"
			}
		}
		tn.Pods = podsOn[n.Name]
		t.Nodes = append(t.Nodes, tn)
	}
	sort.Slice(t.Nodes, func(i, j int) bool { return t.Nodes[i].Name < t.Nodes[j].Name })

	if ings, err := c.clientset.NetworkingV1().Ingresses("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, ing := range ings.Items {
			ti := TopologyIngress{Name: ing.Name, Namespace: ing.Namespace, Hosts: []string{}, Addresses: []string{}, Services: []string{}}
			if ing.Spec.IngressClassName != nil {
				ti.Class = *ing.Spec.IngressClassName
			}
			seen := map[string]bool{}
			addSvc := func(name string) {
				if name != "" && !seen[name] {
					seen[name] = true
					ti.Services = append(ti.Services, name)
				}
			}
			if ing.Spec.DefaultBackend != nil && ing.Spec.DefaultBackend.Service != nil {
				addSvc(ing.Spec.DefaultBackend.Service.Name)
			}
			for _, r := range ing.Spec.Rules {
				if r.Host != "" {
					ti.Hosts = append(ti.Hosts, r.Host)
				}
				if r.HTTP != nil {
					for _, p := range r.HTTP.Paths {
						if p.Backend.Service != nil {
							addSvc(p.Backend.Service.Name)
						}
					}
				}
			}
			for _, lb := range ing.Status.LoadBalancer.Ingress {
				if lb.IP != "" {
					ti.Addresses = append(ti.Addresses, lb.IP)
				} else if lb.Hostname != "" {
					ti.Addresses = append(ti.Addresses, lb.Hostname)
				}
			}
			t.Ingresses = append(t.Ingresses, ti)
		}
		sort.Slice(t.Ingresses, func(i, j int) bool {
			if t.Ingresses[i].Namespace != t.Ingresses[j].Namespace {
				return t.Ingresses[i].Namespace < t.Ingresses[j].Namespace
			}
			return t.Ingresses[i].Name < t.Ingresses[j].Name
		})
	}
	if pols, err := c.clientset.NetworkingV1().NetworkPolicies("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pols.Items {
			t.PolicyCount[p.Namespace]++
			t.Policies = append(t.Policies, summarisePolicy(p))
		}
		sort.Slice(t.Policies, func(i, j int) bool {
			if t.Policies[i].Namespace != t.Policies[j].Namespace {
				return t.Policies[i].Namespace < t.Policies[j].Namespace
			}
			return t.Policies[i].Name < t.Policies[j].Name
		})
	}
	return t, nil
}

// countPodsByNode counts pods per node name, page by page. A failure gives an
// empty count: the rest of the topology is still useful.
func (c *Client) countPodsByNode(ctx context.Context) map[string]int {
	out := map[string]int{}
	opts := metav1.ListOptions{Limit: maxTopologyPods}
	for {
		list, err := c.clientset.CoreV1().Pods("").List(ctx, opts)
		if err != nil {
			return out
		}
		for _, p := range list.Items {
			if p.Spec.NodeName != "" && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				out[p.Spec.NodeName]++
			}
		}
		if list.Continue == "" {
			return out
		}
		opts.Continue = list.Continue
	}
}

func summarisePolicy(p netv1.NetworkPolicy) TopologyPolicy {
	tp := TopologyPolicy{Namespace: p.Namespace, Name: p.Name}
	sel := p.Spec.PodSelector
	tp.AllPods = len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0
	types := p.Spec.PolicyTypes
	if len(types) == 0 { // Kubernetes defaults: ingress always, egress only when egress rules exist
		types = []netv1.PolicyType{netv1.PolicyTypeIngress}
		if len(p.Spec.Egress) > 0 {
			types = append(types, netv1.PolicyTypeEgress)
		}
	}
	for _, t := range types {
		switch t {
		case netv1.PolicyTypeIngress:
			tp.Ingress = true
		case netv1.PolicyTypeEgress:
			tp.Egress = true
		}
	}
	tp.DenyAll = tp.AllPods && ((tp.Ingress && len(p.Spec.Ingress) == 0) || (tp.Egress && len(p.Spec.Egress) == 0))
	return tp
}
