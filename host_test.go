package katnip

import (
	"testing"
	"time"
)

func TestHostStartupTimeout(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overrides []string
		want      time.Duration
	}{
		{"no overrides", nil, 10 * time.Second},
		{"unrelated overrides", []string{"custom_shaders_extra=demo", "font_size=10"}, 10 * time.Second},
		{"missing pipeline", []string{"custom_shaders", "custom_shaders=  "}, 10 * time.Second},
		{"shader pipeline", []string{"font_size=10", "custom_shaders=/tmp/bar.pipeline"}, 30 * time.Second},
		{"spaces around equal", []string{" custom_shaders = demo "}, 30 * time.Second},
		{"config syntax", []string{"custom_shaders demo"}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostStartupTimeout(tc.overrides); got != tc.want {
				t.Fatalf("timeout = %v, want %v", got, tc.want)
			}
		})
	}
}
