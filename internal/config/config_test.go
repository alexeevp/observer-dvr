package config

import (
	"testing"

	"github.com/alexeevp/observer-dvr/internal/motion"
)

func TestNormalizeMotion(t *testing.T) {
	// A config from before zones: the pixel threshold becomes a percentage.
	c := Camera{MotionPixels: 300}
	c.Normalize()
	if c.MotionPixels != 0 || c.MotionPercent != 1.6 {
		t.Fatalf("legacy threshold: pixels=%d percent=%v", c.MotionPixels, c.MotionPercent)
	}

	c = Camera{MotionPercent: 250, Zones: []motion.Zone{
		{X: -0.5, Y: 0.5, W: 1, H: 1},      // clipped to x 0..0.5, y 0.5..1
		{X: 0.2, Y: 0.2, W: 0.001, H: 0.5}, // too thin, dropped
	}}
	c.Normalize()
	if c.MotionPercent != MaxMotionPercent {
		t.Fatalf("percent not clamped: %v", c.MotionPercent)
	}
	if len(c.Zones) != 1 || c.Zones[0] != (motion.Zone{X: 0, Y: 0.5, W: 0.5, H: 0.5}) {
		t.Fatalf("zones: %+v", c.Zones)
	}

	c = Camera{Zones: make([]motion.Zone, MaxZones+5)}
	for i := range c.Zones {
		c.Zones[i] = motion.Zone{W: 0.1, H: 0.1}
	}
	c.Normalize()
	if len(c.Zones) != MaxZones {
		t.Fatalf("%d zones kept, want %d", len(c.Zones), MaxZones)
	}
}
