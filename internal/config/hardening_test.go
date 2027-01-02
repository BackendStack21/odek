package config

import "testing"

func TestExpandEnv_NestedDollarNoPanic(t *testing.T) {
	t.Setenv("Y", "val")
	for _, in := range []string{"${$Y}", "${$}", "${A$B}", "$${Y}", "$Y"} {
		_ = expandEnv(in)
	}
}

func TestClampProjectBackground_InvalidNotifyBlockedUnderGlobalOff(t *testing.T) {
	off := backgroundNotifyOff
	invalid := "bogus"
	global := &BackgroundFileConfig{Notify: &off}
	project := &BackgroundFileConfig{Notify: &invalid}
	clampProjectBackground(global, project)
	if project.Notify != nil {
		t.Fatalf("expected invalid project.Notify to be dropped, got %q", *project.Notify)
	}
}
