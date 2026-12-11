package kv

import (
	"encoding/json"
	"testing"
)

func TestApply(t *testing.T) {
	base := map[string]any{"extraArgs": []any{"--metrics"}}
	got, err := Apply(map[string]any{"ctx": 4096.0}, base, []string{
		"threads=4", "inAppLlama.mode=gpu", "inAppLlama.repack=false", "inAppLlama.kvTypeK=q8_0",
		"extraArgs+=--no-warmup", "name=\"123\"", "draftModelPath=", "sampling.temp=0.7", "gone=null",
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	want := `{"ctx":4096,"draftModelPath":"","extraArgs":["--metrics","--no-warmup"],"gone":null,"inAppLlama":{"kvTypeK":"q8_0","mode":"gpu","repack":false},"name":"123","sampling":{"temp":0.7},"threads":4}`
	if string(raw) != want {
		t.Errorf("got  %s\nwant %s", raw, want)
	}
	for _, bad := range []string{"novalue", "=x", "a..b=1"} {
		if _, err := Apply(nil, nil, []string{bad}); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	if _, err := Apply(map[string]any{"ctx": 1.0}, nil, []string{"ctx.x=1"}); err == nil {
		t.Error("setting under a number: no error")
	}
	if _, err := Apply(map[string]any{"ctx": 1.0}, nil, []string{"ctx+=1"}); err == nil {
		t.Error("appending to a number: no error")
	}
}

func TestGet(t *testing.T) {
	var v any
	json.Unmarshal([]byte(`{"a":{"b":{"c":3}}}`), &v)
	if got, ok := Get(v, "a.b.c"); !ok || got != 3.0 {
		t.Errorf("Get = %v %v", got, ok)
	}
	if _, ok := Get(v, "a.x"); ok {
		t.Error("missing path found")
	}
	if got, ok := Get(v, ""); !ok || got == nil {
		t.Error("empty path")
	}
}
