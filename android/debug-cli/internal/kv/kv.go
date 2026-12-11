// Package kv turns `a.b=value` arguments into the nested JSON objects the daemon's PATCH/PUT bodies take.
//
//	ctx=4096                     {"ctx":4096}
//	inAppLlama.mode=gpu          {"inAppLlama":{"mode":"gpu"}}
//	inAppLlama.repack=false      {"inAppLlama":{"repack":false}}
//	extraArgs=["--metrics"]      {"extraArgs":["--metrics"]}
//	extraArgs+=--metrics         appends to an array (starting from base's value, if any)
//	sampling.temp=0.7            {"sampling":{"temp":0.7}}
//	name='"123"'                 a string that would otherwise read as a number
//	key=null                     {"key":null} (clears it where the daemon accepts null)
//
// A value that parses as JSON is that JSON; anything else is a string.
package kv

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Value parses one value: JSON when it is JSON, else the string.
func Value(s string) any {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	return s
}

// Apply sets each assignment into obj (created when nil) and returns it. base, when given, is read for `+=` so an
// append extends what is stored.
func Apply(obj map[string]any, base map[string]any, assigns []string) (map[string]any, error) {
	if obj == nil {
		obj = map[string]any{}
	}
	for _, a := range assigns {
		appendMode := false
		i := strings.Index(a, "=")
		if i <= 0 {
			return nil, fmt.Errorf("%q: expected key=value", a)
		}
		key, raw := a[:i], a[i+1:]
		if strings.HasSuffix(key, "+") {
			appendMode = true
			key = strings.TrimSuffix(key, "+")
		}
		path := strings.Split(key, ".")
		for _, p := range path {
			if p == "" {
				return nil, fmt.Errorf("%q: empty path segment", a)
			}
		}
		val := Value(raw)
		if appendMode {
			cur, ok := lookup(obj, path)
			if !ok && base != nil {
				cur, ok = lookup(base, path)
			}
			var arr []any
			if ok {
				switch c := cur.(type) {
				case []any:
					arr = append(arr, c...)
				case nil:
				default:
					return nil, fmt.Errorf("%q: %s is not a list", a, key)
				}
			}
			if extra, isArr := val.([]any); isArr {
				arr = append(arr, extra...)
			} else {
				arr = append(arr, raw) // flags stay strings: extraArgs+=--threads-batch
			}
			val = arr
		}
		if err := set(obj, path, val); err != nil {
			return nil, fmt.Errorf("%q: %w", a, err)
		}
	}
	return obj, nil
}

func set(obj map[string]any, path []string, val any) error {
	cur := obj
	for _, p := range path[:len(path)-1] {
		next, ok := cur[p]
		if !ok || next == nil {
			m := map[string]any{}
			cur[p] = m
			cur = m
			continue
		}
		m, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("%s is not an object", p)
		}
		cur = m
	}
	cur[path[len(path)-1]] = val
	return nil
}

func lookup(obj map[string]any, path []string) (any, bool) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[p]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// Get reads a dotted path out of a decoded JSON value.
func Get(v any, dotted string) (any, bool) {
	if dotted == "" {
		return v, true
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	return lookup(m, strings.Split(dotted, "."))
}
