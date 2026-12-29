package events

import (
	"strings"
	"testing"
)

func TestRedactValueRedactsStringSlicesAndMapKeys(t *testing.T) {
	secret := "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz123456"
	in := map[string]any{
		"key-" + secret: []string{"ok", "Bearer " + secret},
	}
	out, ok := redactValue(in).(map[string]any)
	if !ok {
		t.Fatalf("unexpected type %T", out)
	}
	for k, v := range out {
		if strings.Contains(k, secret) {
			t.Fatalf("map key leaked secret: %q", k)
		}
		ss, ok := v.([]string)
		if !ok || len(ss) != 2 {
			t.Fatalf("unexpected slice value %#v", v)
		}
		if strings.Contains(ss[1], secret) {
			t.Fatalf("[]string element leaked secret: %q", ss[1])
		}
	}

	ev := Event{
		Data: map[string]any{
			"top-" + secret: map[string]string{
				"inner-" + secret: "Bearer " + secret,
			},
		},
	}
	redactEvent(&ev)
	for k, v := range ev.Data {
		if strings.Contains(k, secret) {
			t.Fatalf("top-level ev.Data key leaked secret: %q", k)
		}
		m, ok := v.(map[string]string)
		if !ok {
			t.Fatalf("unexpected inner map type %T", v)
		}
		for ik, iv := range m {
			if strings.Contains(ik, secret) || strings.Contains(iv, secret) {
				t.Fatalf("map[string]string leaked secret: %q=%q", ik, iv)
			}
		}
	}
}
