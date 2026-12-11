package meter

import (
	"math"
	"testing"
	"time"
)

func TestMeterRates(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	Now = func() time.Time { return now }
	defer func() { Now = time.Now }()
	at := func(d time.Duration) time.Time { return t0.Add(d) }

	m := New()
	m.Frame("meta", at(20*time.Millisecond))
	m.Progress(50, 100, 50, 400, at(100*time.Millisecond))
	now = at(500 * time.Millisecond)
	s := m.Tick()
	if s.Phase != "prefill" || s.Tokens != 0 || s.Prefill == nil || s.Prefill.Tps != 400 {
		t.Fatalf("prefill tick %+v", s)
	}
	// 100 tokens at 10 ms each from t=1.0 s (100 t/s).
	for i := 0; i < 100; i++ {
		m.Frame("delta", at(time.Second+time.Duration(i)*10*time.Millisecond))
	}
	m.Daemon("gen", 50, at(1500*time.Millisecond))
	now = at(1500 * time.Millisecond)
	m.Tick()
	m.Daemon("gen", 100, at(2000*time.Millisecond))
	now = at(2000 * time.Millisecond)
	s = m.Tick()
	if s.Phase != "gen" || s.Tokens != 100 {
		t.Fatalf("gen tick %+v", s)
	}
	if s.Inst != 0 { // every frame was recorded before the 1.5 s tick: this interval saw none
		t.Errorf("inst %v", s.Inst)
	}
	if s.Roll2 != 50 { // 100 frames in the last 2 s, over 2 (the app's own live counter)
		t.Errorf("roll2 %v", s.Roll2)
	}
	if math.Abs(s.Avg-100) > 0.5 || s.TTFT != 1 {
		t.Errorf("avg %v ttft %v", s.Avg, s.TTFT)
	}
	if s.Daemon == nil || s.Daemon.Tokens != 100 || math.Abs(s.Daemon.Inst-100) > 0.1 || math.Abs(s.Daemon.Avg-100) > 0.1 {
		t.Errorf("daemon %+v", s.Daemon)
	}
	if s.Stalls != 1 { // the 2.0 s interval was in gen with no new token
		t.Errorf("stalls %d", s.Stalls)
	}
	m.Frame("done", at(2100*time.Millisecond))
	now = at(2100 * time.Millisecond)
	m.Tick()
	r := m.Report()
	if r.ClientTokens != 100 || math.Abs(r.ClientAvg-100) > 0.5 || math.Abs(r.TTFTS-1) > 1e-9 || math.Abs(r.FirstFrameS-0.02) > 1e-9 {
		t.Errorf("report %+v", r)
	}
	if r.ClientInst.N != 1 { // only the 1.5→2.0 interval was wholly generation
		t.Errorf("client dist %+v", r.ClientInst)
	}
}

func TestReset(t *testing.T) {
	m := New()
	m.Frame("delta", time.Now())
	m.Reset()
	if r := m.Report(); r.ClientTokens != 0 || r.TTFTS != 0 {
		t.Errorf("after reset %+v", r)
	}
}

func TestSummarize(t *testing.T) {
	d := Summarize([]float64{4, 1, 3, 2, 5})
	if d.N != 5 || d.Min != 1 || d.Max != 5 || d.P50 != 3 || d.Mean != 3 || math.Abs(d.P10-1.4) > 1e-9 {
		t.Errorf("%+v", d)
	}
	if Summarize(nil).String() != "-" {
		t.Error("empty")
	}
}
