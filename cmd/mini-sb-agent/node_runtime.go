package main

import (
	"fmt"

	"mini-sb-agent/panelapi"

	"github.com/sagernet/sing-box/adapter"
)

// Prefer the generated V1 tags. Custom configs must have one unambiguous
// inbound for each node so credentials and traffic share the same mapping.
func dualNodeSpecs(inbounds map[string]adapter.Inbound, primaryID, primaryType, hy2ID, hy2Type string) ([]panelapi.NodeSpec, error) {
	nodes := []panelapi.NodeSpec{{NodeID: primaryID, NodeType: primaryType}, {NodeID: hy2ID, NodeType: hy2Type}}
	if nodes[0].Key() == nodes[1].Key() {
		return nil, fmt.Errorf("dual-node mode requires distinct node identities")
	}
	for i := len(nodes) - 1; i >= 0; i-- {
		n := &nodes[i]
		mode := normalizeNodeMode(n.NodeType)
		matches := 0
		for tag, in := range inbounds {
			if (i == 0 && tag == nodes[1].Tag) || in == nil || normalizeNodeMode(in.Type()) != mode {
				continue
			}
			n.Tag = tag
			matches++
			if tag == mode+"-in" {
				matches = 1
				break
			}
		}
		if matches != 1 || n.InboundTag() != n.Tag {
			return nil, fmt.Errorf("dual-node mode needs distinct, unambiguous inbound tags for %s", n.Key())
		}
	}
	return nodes, nil
}

// groupNodeUsers translates panel node identities into stable inbound tags.
// Keeping the lists separate is essential when multiple nodes use the same
// protocol: users from node A must never authenticate on node B.
func groupNodeUsers(nodes []panelapi.NodeSpec, usersByNode map[string][]panelapi.User) map[string][]panelapi.User {
	out := make(map[string][]panelapi.User, len(nodes))
	for _, node := range nodes {
		out[node.InboundTag()] = usersByNode[node.Key()]
	}
	return out
}
