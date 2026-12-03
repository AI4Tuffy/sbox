package control

import (
	"sbox/internal/runtime"
	"time"
)

func (c *Core) monitor(id string, b *live, exit <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	previous := map[*runtime.Node]int64{}
	last := time.Now()
	for {
		select {
		case <-exit:
			return
		case <-c.ctx.Done():
			return
		case now := <-ticker.C:
			b.mu.Lock()
			nodes := make(map[string]*runtime.Node, len(b.nodes))
			for k, v := range b.nodes {
				nodes[k] = v
			}
			b.mu.Unlock()
			if len(nodes) == 0 {
				continue
			}
			var delta, memory, limit int64
			measured := true
			cpuReady := true
			pss := map[string]*int64{}
			for k, n := range nodes {
				pss[k] = n.PSS()
				m, ok := n.Usage()
				if !ok {
					measured = false
					continue
				}
				if prev, ok := previous[n]; ok {
					delta += m.CPUMicros - prev
				} else {
					cpuReady = false
				}
				previous[n] = m.CPUMicros
				memory += m.Memory
				limit += m.Limit
			}
			used, maxQ, _ := c.Runtime.Quota(c.workspace(id))
			data := map[string]any{"cpu_percent": nil, "ram_bytes": nil, "ram_limit": nil, "quota_bytes": used, "quota_limit": maxQ, "node_pss_bytes": pss}
			if measured {
				data["ram_bytes"] = memory
				data["ram_limit"] = limit
				if cpuReady {
					data["cpu_percent"] = 100 * float64(delta) / (float64(now.Sub(last).Microseconds()) * float64(len(nodes)))
				}
			}
			last = now
			c.event(id, "telemetry", data)
		}
	}
}
