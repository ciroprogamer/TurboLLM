// Package meter measures a reply while it streams, from several vantage points at once, so a slow reply can be placed:
//
//   - client: one token per `delta` or `reasoning` frame, counted where the app's web UI counts them for its own live
//     tok/s (chat-session.ts pushGenToken), so "2s" here is the number the app shows;
//   - daemon: status.liveGeneration.outputTokens, the daemon's own per-engine-chunk counter (generation-core.ts
//     setLiveGen), which leaves out the daemon→tdbg hop;
//   - engine: n_decoded from the in-app llama-server's /slots (debug builds, --engine-slots), which leaves out the
//     engine→daemon hop too;
//   - prefill: the `progress` frames (processed/total and the engine's prompt-processing speed);
//   - process: the app process's CPU use, the cores its busy threads ran on, its cpuset (top-app or not) and clocks.
//
// The final numbers come from the engine's own timings (done.message.stats), as the app shows them.
package meter

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// Now is the clock; tests replace it.
var Now = time.Now

// ProcInfo is the app process at one tick.
type ProcInfo struct {
	OK        bool    `json:"ok"`
	CPUPct    float64 `json:"cpuPct"`
	Busy      int     `json:"busyThreads"`
	Cores     string  `json:"cores"`
	Cpuset    string  `json:"cpuset"`
	Oom       string  `json:"oomScoreAdj"`
	FreqMHz   int64   `json:"busyCoreMHz"` // mean clock of the cores the busy threads ran on
	MaxMHz    int64   `json:"busyCoreMaxMHz"`
	TempC     float64 `json:"hottestC"`
	TempZone  string  `json:"hottestZone"`
	TopThread string  `json:"topThread"`
}

// Sample is the meter at one tick (a sample record).
type Sample struct {
	T       float64 `json:"t"`
	Phase   string  `json:"phase"`
	Tokens  int     `json:"tokens"`
	Inst    float64 `json:"instTps"`
	Roll2   float64 `json:"roll2Tps"`
	Avg     float64 `json:"avgTps"`
	TTFT    float64 `json:"ttftS,omitempty"`
	Stalls  int     `json:"stalls"`
	Prefill *struct {
		Processed float64 `json:"processed"`
		Total     float64 `json:"total"`
		Pct       float64 `json:"pct"`
		Tps       float64 `json:"tps"`
	} `json:"prefill,omitempty"`
	Daemon *struct {
		Tokens int     `json:"tokens"`
		Phase  string  `json:"phase"`
		Inst   float64 `json:"instTps"`
		Avg    float64 `json:"avgTps"`
		Rated  bool    `json:"-"` // Inst is a rate (two polls seen)
	} `json:"daemon,omitempty"`
	Engine *struct {
		Decoded int     `json:"nDecoded"`
		Inst    float64 `json:"instTps"`
	} `json:"engine,omitempty"`
	Proc *ProcInfo `json:"proc,omitempty"`
}

// Meter accumulates one reply's measurements. Safe for concurrent use.
type Meter struct {
	mu    sync.Mutex
	start time.Time

	phase        string // waiting, prefill, gen, done
	tokens       int
	reasoning    int
	firstFrameAt time.Time
	firstTokenAt time.Time
	lastTokenAt  time.Time
	stamps       []time.Time

	prefill      Sample
	havePrefill  bool
	prefillStart time.Time

	daemonTokens  int
	daemonPhase   string
	daemonOK      bool
	daemonAt      time.Time
	daemonPrevTok int
	daemonPrevAt  time.Time
	daemonInst    float64
	daemonRated   bool // two polls seen: daemonInst is a rate
	daemonBaseTok int
	daemonBaseAt  time.Time

	engineDecoded int
	engineOK      bool
	enginePrevTok int
	enginePrevAt  time.Time
	engineInst    float64

	proc ProcInfo

	lastTickAt     time.Time
	lastTickTokens int
	stalls         int
	reconnects     int

	samples []Sample
}

// New starts a meter at the moment the turn was sent.
func New() *Meter {
	now := Now()
	return &Meter{start: now, phase: "waiting", lastTickAt: now}
}

// Frame records a chat frame as it arrives.
func (m *Meter) Frame(event string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstFrameAt.IsZero() {
		m.firstFrameAt = at
	}
	switch event {
	case "delta", "reasoning":
		if m.firstTokenAt.IsZero() {
			m.firstTokenAt = at
		}
		m.lastTokenAt = at
		m.tokens++
		if event == "reasoning" {
			m.reasoning++
		}
		m.stamps = append(m.stamps, at)
		m.phase = "gen"
	case "done", "error":
		m.phase = "done"
	}
}

// Reset is the synthetic `reset` frame: the view starts the reply over (a replay from the daemon's oldest frame).
func (m *Meter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens, m.reasoning = 0, 0
	m.stamps = nil
	m.firstTokenAt = time.Time{}
	m.lastTickTokens = 0
}

// Reconnect counts a resumed connection.
func (m *Meter) Reconnect() {
	m.mu.Lock()
	m.reconnects++
	m.mu.Unlock()
}

// Progress records a `progress` frame.
func (m *Meter) Progress(processed, total, pct, tps float64, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.havePrefill {
		m.prefillStart = at
	}
	m.havePrefill = true
	m.prefill.Prefill = &struct {
		Processed float64 `json:"processed"`
		Total     float64 `json:"total"`
		Pct       float64 `json:"pct"`
		Tps       float64 `json:"tps"`
	}{processed, total, pct, tps}
	if m.phase == "waiting" {
		m.phase = "prefill"
	}
}

// Daemon records a status poll: liveGeneration (nil when nothing generates).
func (m *Meter) Daemon(phase string, outputTokens int, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.daemonOK = true
	m.daemonPhase = phase
	if phase == "gen" && m.daemonBaseAt.IsZero() && outputTokens > 0 {
		m.daemonBaseTok, m.daemonBaseAt = outputTokens, at
	}
	if !m.daemonPrevAt.IsZero() {
		if dt := at.Sub(m.daemonPrevAt).Seconds(); dt > 0 && outputTokens >= m.daemonPrevTok {
			m.daemonInst = float64(outputTokens-m.daemonPrevTok) / dt
			m.daemonRated = true
		}
	}
	m.daemonPrevTok, m.daemonPrevAt = outputTokens, at
	if outputTokens > m.daemonTokens || phase == "gen" {
		m.daemonTokens = outputTokens
	}
	m.daemonAt = at
}

// Engine records a /slots poll's n_decoded.
func (m *Meter) Engine(decoded int, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.engineOK = true
	if !m.enginePrevAt.IsZero() {
		if dt := at.Sub(m.enginePrevAt).Seconds(); dt > 0 && decoded >= m.enginePrevTok {
			m.engineInst = float64(decoded-m.enginePrevTok) / dt
		}
	}
	m.enginePrevTok, m.enginePrevAt = decoded, at
	m.engineDecoded = decoded
}

// Proc records the app process at this tick.
func (m *Meter) Proc(p ProcInfo) {
	m.mu.Lock()
	m.proc = p
	m.mu.Unlock()
}

// Tick closes an interval and returns its sample.
func (m *Meter) Tick() Sample {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := Now()
	s := Sample{T: round(now.Sub(m.start).Seconds(), 2), Phase: m.phase, Tokens: m.tokens}
	if dt := now.Sub(m.lastTickAt).Seconds(); dt > 0 {
		s.Inst = round(float64(m.tokens-m.lastTickTokens)/dt, 1)
	}
	// The app's own number: tokens in the last 2 s over 2 (chat-session.ts pushGenToken), at this instant.
	cut := now.Add(-2 * time.Second)
	i := 0
	for i < len(m.stamps) && !m.stamps[i].After(cut) {
		i++
	}
	m.stamps = m.stamps[i:]
	s.Roll2 = round(float64(len(m.stamps))/2, 1)
	if !m.firstTokenAt.IsZero() {
		s.TTFT = round(m.firstTokenAt.Sub(m.start).Seconds(), 3)
		if span := m.lastTokenAt.Sub(m.firstTokenAt).Seconds(); span > 0 && m.tokens > 1 {
			s.Avg = round(float64(m.tokens-1)/span, 1)
		}
	}
	if m.phase == "gen" && m.tokens == m.lastTickTokens {
		m.stalls++
	}
	s.Stalls = m.stalls
	if m.havePrefill && m.prefill.Prefill != nil {
		p := *m.prefill.Prefill
		s.Prefill = &p
	}
	if m.daemonOK {
		s.Daemon = &struct {
			Tokens int     `json:"tokens"`
			Phase  string  `json:"phase"`
			Inst   float64 `json:"instTps"`
			Avg    float64 `json:"avgTps"`
			Rated  bool    `json:"-"`
		}{Tokens: m.daemonTokens, Phase: m.daemonPhase, Inst: round(m.daemonInst, 1), Rated: m.daemonRated}
		if !m.daemonBaseAt.IsZero() {
			if span := m.daemonAt.Sub(m.daemonBaseAt).Seconds(); span > 0 {
				s.Daemon.Avg = round(float64(m.daemonTokens-m.daemonBaseTok)/span, 1)
			}
		}
	}
	if m.engineOK {
		s.Engine = &struct {
			Decoded int     `json:"nDecoded"`
			Inst    float64 `json:"instTps"`
		}{m.engineDecoded, round(m.engineInst, 1)}
	}
	if m.proc.OK {
		p := m.proc
		s.Proc = &p
	}
	m.lastTickAt = now
	m.lastTickTokens = m.tokens
	m.samples = append(m.samples, s)
	return s
}

// Samples is every tick so far.
func (m *Meter) Samples() []Sample {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Sample(nil), m.samples...)
}

// Pairs is the sample as record fields (key, value, …) in a fixed order; a source that has nothing (no prefill yet, no
// daemon poll, no /slots, no /proc) is left out.
func Pairs(s Sample) []any {
	p := []any{"t", s.T, "phase", s.Phase, "tok", s.Tokens, "now_tps", s.Inst, "roll2_tps", s.Roll2, "avg_tps", s.Avg}
	if s.TTFT > 0 {
		p = append(p, "ttft_s", s.TTFT)
	}
	p = append(p, "stalls", s.Stalls)
	if pf := s.Prefill; pf != nil {
		p = append(p, "pp_processed", pf.Processed, "pp_total", pf.Total, "pp_pct", pf.Pct, "pp_tps", pf.Tps)
	}
	if d := s.Daemon; d != nil {
		p = append(p, "daemon_phase", d.Phase, "daemon_tok", d.Tokens)
		if d.Rated {
			p = append(p, "daemon_now_tps", d.Inst)
		}
		if d.Avg > 0 {
			p = append(p, "daemon_avg_tps", d.Avg)
		}
	}
	if en := s.Engine; en != nil {
		p = append(p, "engine_decoded", en.Decoded, "engine_now_tps", en.Inst)
	}
	if pr := s.Proc; pr != nil {
		p = append(p, "cpu_pct", round(pr.CPUPct, 0), "busy_threads", pr.Busy, "cores", pr.Cores, "cpuset", pr.Cpuset, "oom", pr.Oom)
		if pr.FreqMHz > 0 {
			p = append(p, "mhz", pr.FreqMHz, "max_mhz", pr.MaxMHz)
		}
		if pr.TempC > 0 {
			p = append(p, "temp_c", pr.TempC, "temp_zone", pr.TempZone)
		}
		p = append(p, "top_thread", pr.TopThread)
	}
	return p
}

// Dist is a distribution summary.
type Dist struct {
	N              int
	Min, P50, Max  float64
	Mean, P10, P90 float64
}

// Summarize summarizes xs.
func Summarize(xs []float64) Dist {
	if len(xs) == 0 {
		return Dist{}
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	q := func(p float64) float64 {
		idx := p * float64(len(s)-1)
		lo := int(math.Floor(idx))
		hi := int(math.Ceil(idx))
		return s[lo] + (s[hi]-s[lo])*(idx-float64(lo))
	}
	return Dist{N: len(s), Min: s[0], Max: s[len(s)-1], P50: q(0.5), P10: q(0.1), P90: q(0.9), Mean: sum / float64(len(s))}
}

// Pairs is the distribution as record fields: <name>_n, _min, _p10, _p50, _p90, _max, _mean (n, min, … for an empty
// name).
func (d Dist) Pairs(name string) []any {
	k := func(s string) string {
		if name == "" {
			return s
		}
		return name + "_" + s
	}
	if d.N == 0 {
		return []any{k("n"), 0}
	}
	return []any{k("n"), d.N, k("min"), round(d.Min, 2), k("p10"), round(d.P10, 2), k("p50"), round(d.P50, 2),
		k("p90"), round(d.P90, 2), k("max"), round(d.Max, 2), k("mean"), round(d.Mean, 2)}
}

func (d Dist) String() string {
	if d.N == 0 {
		return "-"
	}
	return fmt.Sprintf("min %.1f  p10 %.1f  p50 %.1f  p90 %.1f  max %.1f  mean %.1f  (n=%d)", d.Min, d.P10, d.P50, d.P90, d.Max, d.Mean, d.N)
}

// Report is everything the meter saw, for the final report.
type Report struct {
	ClientTokens    int
	ReasoningTokens int
	FirstFrameS     float64 // first frame (meta) after the send
	TTFTS           float64 // first token after the send, as seen here
	GenSpanS        float64 // first to last token, as seen here
	ClientAvg       float64
	ClientInst      Dist // per-interval rates over full generation intervals
	DaemonInst      Dist
	DaemonAvg       float64
	EngineInst      Dist
	Stalls          int
	Reconnects      int
	CPU             Dist
	Cores           []string
	Cpusets         []string
	MaxTempC        float64
}

// Report summarizes the reply. Intervals that are not wholly generation (the first one, the last one) are left out of
// the rate distributions, which would otherwise be pulled down by the time before the first and after the last token.
func (m *Meter) Report() Report {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := Report{ClientTokens: m.tokens, ReasoningTokens: m.reasoning, Stalls: m.stalls, Reconnects: m.reconnects}
	if !m.firstFrameAt.IsZero() {
		r.FirstFrameS = m.firstFrameAt.Sub(m.start).Seconds()
	}
	if !m.firstTokenAt.IsZero() {
		r.TTFTS = m.firstTokenAt.Sub(m.start).Seconds()
		r.GenSpanS = m.lastTokenAt.Sub(m.firstTokenAt).Seconds()
		if r.GenSpanS > 0 && m.tokens > 1 {
			r.ClientAvg = float64(m.tokens-1) / r.GenSpanS
		}
	}
	var client, daemon, engine, cpu []float64
	cores := map[string]bool{}
	cpusets := map[string]bool{}
	genIdx := []int{}
	for i, s := range m.samples {
		if s.Phase == "gen" {
			genIdx = append(genIdx, i)
		}
	}
	for k, i := range genIdx {
		s := m.samples[i]
		full := k > 0 && i > 0 && m.samples[i-1].Phase == "gen" && s.Tokens > 0
		if full {
			client = append(client, s.Inst)
			if s.Daemon != nil && s.Daemon.Phase == "gen" && s.Daemon.Rated {
				daemon = append(daemon, s.Daemon.Inst)
			}
			if s.Engine != nil {
				engine = append(engine, s.Engine.Inst)
			}
		}
		if s.Proc != nil {
			cpu = append(cpu, s.Proc.CPUPct)
			if s.Proc.Cores != "" && s.Proc.Cores != "-" {
				cores[s.Proc.Cores] = true
			}
			if s.Proc.Cpuset != "" {
				cpusets[s.Proc.Cpuset] = true
			}
			if s.Proc.TempC > r.MaxTempC {
				r.MaxTempC = s.Proc.TempC
			}
		}
	}
	for _, s := range m.samples {
		if s.Daemon != nil && s.Daemon.Avg > 0 {
			r.DaemonAvg = s.Daemon.Avg
		}
	}
	r.ClientInst, r.DaemonInst, r.EngineInst, r.CPU = Summarize(client), Summarize(daemon), Summarize(engine), Summarize(cpu)
	for c := range cores {
		r.Cores = append(r.Cores, c)
	}
	for c := range cpusets {
		r.Cpusets = append(r.Cpusets, c)
	}
	sort.Strings(r.Cores)
	sort.Strings(r.Cpusets)
	return r
}

func round(x float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(x*p) / p
}
