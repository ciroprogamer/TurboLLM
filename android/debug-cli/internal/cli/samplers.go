package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"turbollm.dev/tdbg/internal/android"
	"turbollm.dev/tdbg/internal/meter"
)

// procSampler samples the app process between ticks.
type procSampler struct {
	app  android.App
	pid  int
	prev *android.ProcSnapshot
	// prevEngine is the EnginePid the previous snapshot merged.
	prevEngine int
	Err        error
	// EnginePid is a spawned engine's process (llama-server-android runs as the app's child; the in-app engine runs in
	// the app's own process): its threads are counted with the app's.
	EnginePid int
}

func newProcSampler(ctx context.Context, app android.App) *procSampler {
	return &procSampler{app: app, pid: app.Pid(ctx)}
}

// Sample reads the process now and returns its load since the previous call (OK false on the first call or when the
// process cannot be read).
func (p *procSampler) Sample(ctx context.Context) (meter.ProcInfo, android.ProcDelta, *android.ProcSnapshot) {
	if p.pid == 0 {
		p.pid = p.app.Pid(ctx)
		if p.pid == 0 {
			p.Err = fmt.Errorf("%s is not running", p.app.Package)
			return meter.ProcInfo{}, android.ProcDelta{}, nil
		}
	}
	cur, err := android.ReadProc(p.pid)
	if err != nil {
		p.Err = err
		p.pid = 0 // the process may have restarted: look it up again next time
		p.prev = nil
		return meter.ProcInfo{}, android.ProcDelta{}, nil
	}
	if p.EnginePid > 0 && p.EnginePid != p.pid {
		if eng, err := android.ReadProc(p.EnginePid); err == nil {
			for tid, t := range eng.Tasks {
				t.Name = "engine:" + t.Name
				cur.Tasks[tid] = t
			}
			cur.Threads += eng.Threads
			cur.RSSKB += eng.RSSKB
		}
	}
	p.Err = nil
	prev := p.prev
	if p.prevEngine != p.EnginePid {
		// A different engine process than the previous snapshot's: its threads would count from zero.
		prev = nil
	}
	p.prev, p.prevEngine = cur, p.EnginePid
	if prev == nil {
		return meter.ProcInfo{}, android.ProcDelta{}, cur
	}
	d := android.Delta(prev, cur)
	busy := d.Busy(15)
	info := meter.ProcInfo{OK: true, CPUPct: d.CPUPct, Busy: len(busy), Cpuset: cur.Cpuset, Oom: cur.OomScoreAdj}
	cores := android.Cores(busy)
	info.Cores = android.FormatCores(cores)
	if len(d.Threads) > 0 && d.Threads[0].CPUPct > 0 {
		info.TopThread = fmt.Sprintf("%s(%d) %.0f%%", d.Threads[0].Name, d.Threads[0].Tid, d.Threads[0].CPUPct)
	}
	freqs := android.ReadCPUFreqs()
	var sum, max int64
	n := 0
	for _, c := range cores {
		if c < len(freqs) && freqs[c].CurKHz > 0 {
			sum += freqs[c].CurKHz
			if freqs[c].MaxKHz > max {
				max = freqs[c].MaxKHz
			}
			n++
		}
	}
	if n > 0 {
		info.FreqMHz = sum / int64(n) / 1000
		info.MaxMHz = max / 1000
	}
	for _, z := range android.ReadThermal() {
		c := float64(z.MilliC) / 1000
		if c > 5 && c < 150 { // skip zones that report nonsense
			info.TempC, info.TempZone = c, z.Type
			break
		}
	}
	return info, d, cur
}

// liveGen is status.liveGeneration.
type liveGen struct {
	Phase        string  `json:"phase"`
	Pct          float64 `json:"pct"`
	OutputTokens int     `json:"outputTokens"`
}

// pollDaemon polls GET /api/v1/status every interval until ctx ends, feeding the meter the daemon's own count of
// generated tokens. One request at a time: a slow answer delays the next poll instead of stacking them.
func (e *Env) pollDaemon(ctx context.Context, m *meter.Meter) {
	t := time.NewTicker(e.Interval)
	defer t.Stop()
	for {
		var st struct {
			LiveGeneration *liveGen `json:"liveGeneration"`
		}
		if err := e.Client().Get(ctx, "/api/v1/status", &st); err == nil {
			if lg := st.LiveGeneration; lg != nil {
				m.Daemon(lg.Phase, lg.OutputTokens, time.Now())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sdkGet GETs a path on the in-app SDK server (the in-app llama-server, via its relay) with its bearer token.
func sdkGet(ctx context.Context, srv android.SDKServer, path string, timeout time.Duration) (int, []byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(srv.URL, "/")+path, nil)
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Accept", "application/json")
	if srv.Token != "" {
		req.Header.Set("Authorization", "Bearer "+srv.Token)
	}
	tr := &http.Transport{Proxy: nil}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, raw, resp.Header.Get("Content-Type"), err
}

// slotsDecoded reads llama-server's /slots: the n_decoded of the slot that is processing (the highest, if several).
func slotsDecoded(raw []byte) (int, bool) {
	var slots []map[string]any
	if json.Unmarshal(raw, &slots) != nil {
		return 0, false
	}
	best, found := 0, false
	for _, s := range slots {
		if p, ok := s["is_processing"].(bool); ok && !p {
			continue
		}
		var nt []any
		switch v := s["next_token"].(type) {
		case []any:
			nt = v
		case map[string]any:
			nt = []any{v}
		}
		for _, t := range nt {
			if m, ok := t.(map[string]any); ok {
				if n, ok := m["n_decoded"].(float64); ok {
					found = true
					if int(n) > best {
						best = int(n)
					}
				}
			}
		}
	}
	return best, found
}

// pollSlots polls the engine's /slots every interval.
func pollSlots(ctx context.Context, srv android.SDKServer, every time.Duration, m *meter.Meter) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if code, raw, _, err := sdkGet(ctx, srv, "/slots", 2*time.Second); err == nil && code == 200 {
			if n, ok := slotsDecoded(raw); ok {
				m.Engine(n, time.Now())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
