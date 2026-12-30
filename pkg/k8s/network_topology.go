package k8s

import (
	"context"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TopologyNode is a Kubernetes node as the network map needs it.
type TopologyNode struct {
	Name       string   `json:"name"`
	InternalIP string   `json:"internal_ip"`
	PodCIDRs   []string `json:"pod_cidrs"`
	Ready      bool     `json:"ready"`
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
	PolicyCount map[string]int `json:"policy_count"`
}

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
	t := &NetworkTopology{Nodes: []TopologyNode{}, Services: svcs, Ingresses: []TopologyIngress{}, PolicyCount: map[string]int{}}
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
		}
	}
	return t, nil
}
