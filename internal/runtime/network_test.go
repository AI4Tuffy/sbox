package runtime

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNetworkRulesRestrictEachPort(t *testing.T) {
	net := &taskNetwork{links: map[string]*link{}}
	for i, mode := range []string{"offline", "lab-mesh", "pull-only", "audited"} {
		dev := []string{"port2", "port3", "port4", "port5"}[i]
		l := &link{dev: dev, slot: i + 2, addr: "10.82.0.5", mac: "02:82:00:00:00:05"}
		l.policy.Store(mode)
		net.links[dev] = l
	}
	rules := net.rules()
	for _, required := range []string{`meta iif . ether saddr . ip saddr vmap @members_v4`, `arp saddr ip . arp saddr ether vmap @members_arp`, `meta iif @mesh_ports meta oif @mesh_ports counter name mesh_forward accept`, `tcp dport @proxy_tcp accept`, `limit rate over 2000/second`, `limit rate over 2 mbytes/second`} {
		if !strings.Contains(bridgePolicy, required) {
			t.Fatal("missing rule", required)
		}
	}
	for _, required := range []string{`mesh_ports { "port3" }`, `proxy_ports { "port4", "port5" }`, `proxy_tcp { "port4" . 8104, "port5" . 8105 }`, `"port5" . 02:82:00:00:00:05 . 10.82.0.5 : goto audit_ipv4`, `"port5" . 02:82:00:00:00:05 . 10.82.0.5 . 02:82:00:00:00:05 : goto audit_arp`, `"port3" . 02:82:00:00:00:05 . 10.82.0.5 . 02:82:00:00:00:05`} {
		if !strings.Contains(rules, required) {
			t.Fatal("missing set member", required)
		}
	}
	if strings.Contains(rules, "port2") {
		t.Fatal("offline port admitted")
	}
}

func TestSetNetworkRejectsRemovedLink(t *testing.T) {
	manager := New(Config{})
	task := &taskNetwork{links: map[string]*link{}}
	l := &link{manager: manager, task: task, dev: "port2"}
	l.policy.Store("offline")
	if err := (&Node{network: l}).SetNetwork(t.Context(), "pull-only"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unexpected error for retired link: %v", err)
	}
}

func TestParallelBootKeepsDeclaredNodeAddresses(t *testing.T) {
	topology := &taskNetwork{links: map[string]*link{}}
	for _, requested := range []int{6, 2, 4, 3} {
		slot, err := topology.allocateSlot(requested)
		if err != nil || slot != requested {
			t.Fatal(slot, err)
		}
		topology.links[fmt.Sprint(slot)] = &link{slot: slot}
	}
	if _, err := topology.allocateSlot(4); err == nil {
		t.Fatal("admitted duplicate address")
	}
	if slot, err := topology.allocateSlot(0); err != nil || slot != 5 {
		t.Fatal(slot, err)
	}
}

func TestNetworkSlotLifetimeAndIndependentTasks(t *testing.T) {
	m := New(Config{})
	a := m.lockNetwork("a")
	other := make(chan struct{})
	go func() {
		b := m.lockNetwork("b")
		m.unlockNetwork("b", b)
		close(other)
	}()
	select {
	case <-other:
	case <-time.After(time.Second):
		t.Fatal("independent task blocked on a network transition")
	}
	a.network = &taskNetwork{}
	m.unlockNetwork("a", a)
	again := m.lockNetwork("a")
	if a != again {
		t.Fatal("live task changed lock identity")
	}
	again.network = nil
	m.unlockNetwork("a", again)
	if len(m.networks) != 0 {
		t.Fatal("retired network slots retained")
	}
}

func TestIncrementalMembershipKeepsExistingRules(t *testing.T) {
	l := &link{dev: "port7", slot: 7, mac: "02:82:00:00:00:07", addr: "10.82.0.7"}
	l.policy.Store("lab-mesh")
	script := membershipRules([]*link{l}, false)
	if strings.Contains(script, "flush") || strings.Contains(script, "proxy_ports") || strings.Count(script, "add element") != 3 {
		t.Fatal(script)
	}
}
