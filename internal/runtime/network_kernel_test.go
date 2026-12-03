//go:build sbox_hardware

package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Apply the production transactions in a disposable network namespace. This
// catches syntax and kernel-feature mismatches before provisioning any VMs.
func TestKernelBridgePolicy(t *testing.T) {
	if os.Getenv("SBOX_CHECK_NFT") != "1" {
		t.Skip("set SBOX_CHECK_NFT=1 on a host with nft and CAP_SYS_ADMIN")
	}
	task := &taskNetwork{links: map[string]*link{}}
	dir := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("chains", bridgePolicy)
	var devices strings.Builder
	for i := 2; i < 66; i++ {
		dev := fmt.Sprintf("port%d", i)
		fmt.Fprintf(&devices, "link add %s type dummy\n", dev)
		l := &link{dev: dev, slot: i, addr: fmt.Sprintf("10.82.0.%d", i), mac: fmt.Sprintf("02:82:00:00:00:%02x", i)}
		l.policy.Store("lab-mesh")
		task.links[dev] = l
	}
	write("devices", devices.String())
	write("initial", task.rules())
	task.links["port3"].policy.Store("audited")
	task.links["port5"].policy.Store("pull-only")
	task.links["port7"].policy.Store("offline")
	write("updated", task.rules())
	cmd := exec.Command("unshare", "--net", "--", "sh", "-ec",
		`ip -batch devices
nft -f chains
nft -f initial
nft -f updated
nft get element bridge sbox mesh_ports '{ "port65" }'
if nft get element bridge sbox mesh_ports '{ "port7" }' 2>/dev/null; then exit 1; fi
nft -n list table bridge sbox`)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("applying 64-port policy: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "notrack") || !strings.Contains(string(out), "audited_packets") {
		t.Fatalf("incorrect resulting bridge policy: %s", out)
	}
	t.Log("Linux nftables accepted production chains, 64 mesh identities and an atomic live policy change")
}
