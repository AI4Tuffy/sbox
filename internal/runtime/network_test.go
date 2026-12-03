package runtime

import (
	"errors"
	"strings"
	"testing"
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
	for _, required := range []string{`policy drop;`, `notrack accept`, `iifname { "port3" } oifname { "port3" } accept`, `iifname "port4" ip daddr 10.82.0.1 tcp dport 8104 accept`, `iifname "port5" ether saddr 02:82:00:00:00:05 limit rate over 2000/second`} {
		if !strings.Contains(rules, required) {
			t.Fatal("missing rule", required)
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
