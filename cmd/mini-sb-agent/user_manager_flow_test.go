//go:build with_vless || !minimal

package main

import (
	"testing"

	"mini-sb-agent/panelapi"
)

func TestVLESSInboundFlows(t *testing.T) {
	user := panelapi.User{ID: 1, UUID: "65ef6ea4-e719-497f-9fd1-e1fab9c0384d"}
	m := NewUserManager(0)
	defer m.Close()
	flows := map[string]FlowOverride{"plain": {Set: true}, "vision": {Set: true, Flow: "xtls-rprx-vision"}}
	m.SetInboundFlows(flows)
	clear(flows)
	for tag, want := range map[string]string{"plain": "", "vision": "xtls-rprx-vision", "legacy": "xtls-rprx-vision"} {
		got := vlessUserFromPanelUser(user, m.flows[tag])
		if got.Name != user.UUID || got.UUID != user.UUID || got.Flow != want {
			t.Errorf("%s: incorrect identity or flow, flow=%q want %q", tag, got.Flow, want)
		}
	}
}
