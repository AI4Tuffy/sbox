package control

import (
	"encoding/json"
	"maps"
	"time"

	"sbox/internal/runtime"
	"sbox/internal/state"
)

type telemetrySample struct {
	CPU        *float64          `json:"cpu_percent"`
	RAM        *int64            `json:"ram_bytes"`
	RAMLimit   *int64            `json:"ram_limit"`
	Quota      *int64            `json:"quota_bytes"`
	QuotaLimit *int64            `json:"quota_limit"`
	PSS        map[string]*int64 `json:"node_pss_bytes"`
}

func (b *live) subscribeSamples() (<-chan []byte, func()) {
	ch := make(chan []byte, 1)
	b.mu.Lock()
	if b.samples == nil {
		b.samples = make(map[chan []byte]struct{})
	}
	b.samples[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.samples, ch)
		b.mu.Unlock()
	}
}

func (b *live) publishSample(id string, sample telemetrySample) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.samples) == 0 {
		return nil
	}
	frame, err := json.Marshal(struct {
		Seq  int64           `json:"seq"`
		Task string          `json:"task_id"`
		Kind string          `json:"kind"`
		At   string          `json:"at"`
		Data telemetrySample `json:"data"`
	}{0, id, "telemetry", state.Now(), sample})
	if err != nil {
		return err
	}
	for ch := range b.samples {
		select {
		case <-ch:
		default:
		}
		ch <- frame
	}
	return nil
}

func (c *Core) monitor(id string, b *live, exit <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	type cpuSample struct {
		node   *runtime.Node
		micros int64
	}
	previous := map[string]cpuSample{}
	nodes := map[string]*runtime.Node{}
	pss := map[string]*int64{}
	workspace := c.workspace(id)
	var quotaError string
	last := time.Now()
	for {
		select {
		case <-exit:
			return
		case <-c.ctx.Done():
			return
		case now := <-ticker.C:
			b.mu.Lock()
			clear(nodes)
			maps.Copy(nodes, b.nodes)
			b.mu.Unlock()
			for name := range previous {
				if nodes[name] == nil {
					delete(previous, name)
				}
			}
			if len(nodes) == 0 {
				last = now
				continue
			}
			var delta, memory, limit int64
			measured := true
			cpuReady := true
			clear(pss)
			for k, n := range nodes {
				pss[k] = n.PSS()
				m, ok := n.Usage()
				if !ok {
					measured = false
					delete(previous, k)
					continue
				}
				if prev := previous[k]; prev.node == n {
					delta += m.CPUMicros - prev.micros
				} else {
					cpuReady = false
				}
				previous[k] = cpuSample{n, m.CPUMicros}
				memory += m.Memory
				limit += m.Limit
			}
			used, maxQ, quotaErr := c.Runtime.Quota(workspace)
			if quotaErr != nil {
				if msg := quotaErr.Error(); msg != quotaError {
					c.event(id, "runtime.error", textData("read workspace quota: "+msg))
					quotaError = msg
				}
			} else {
				quotaError = ""
			}
			data := telemetrySample{Quota: used, QuotaLimit: maxQ, PSS: pss}
			if measured {
				data.RAM = &memory
				data.RAMLimit = &limit
				if cpuReady {
					cpu := 100 * float64(delta) / (float64(now.Sub(last).Microseconds()) * float64(len(nodes)))
					data.CPU = &cpu
				}
			}
			last = now
			if err := b.publishSample(id, data); err != nil {
				c.event(id, "runtime.error", textData(err.Error()))
			}
		}
	}
}
