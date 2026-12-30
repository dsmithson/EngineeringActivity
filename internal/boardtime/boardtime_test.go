package boardtime

import (
	"strings"
	"testing"
	"time"
)

func TestFromEnv(t *testing.T) {
	for in, want := range map[string]string{"": "UTC", "  ": "UTC", "UTC": "UTC", " America/Denver ": "America/Denver"} {
		t.Setenv(EnvVar, in)
		loc, err := FromEnv()
		if err != nil || loc.String() != want {
			t.Errorf("%q: got %v, %v; want %s", in, loc, err, want)
		}
	}
	for _, in := range []string{"Mars/Olympus", "UTC-7", "Local", "../UTC"} {
		t.Setenv(EnvVar, in)
		if loc, err := FromEnv(); err == nil || !strings.Contains(err.Error(), EnvVar) || !strings.Contains(err.Error(), in) {
			t.Errorf("%q: got %v, %v; want an error naming the setting and the value", in, loc, err)
		}
	}
}

func TestDate(t *testing.T) {
	for _, c := range []struct{ at, zone, want string }{
		{"2026-03-20T02:00:00Z", "", "2026-03-20"},
		{"2026-03-20T02:00:00Z", "America/Phoenix", "2026-03-19"},
		{"2026-03-20T12:00:00Z", "Pacific/Auckland", "2026-03-21"},
		// Denver's midnight moves from 07:00 to 06:00 UTC on 8 March 2026, and back on 1 November.
		{"2026-03-08T06:30:00Z", "America/Denver", "2026-03-07"},
		{"2026-03-09T05:59:59Z", "America/Denver", "2026-03-08"},
		{"2026-03-09T06:00:00Z", "America/Denver", "2026-03-09"},
		{"2026-11-01T06:00:00Z", "America/Denver", "2026-11-01"},
		{"2026-11-02T06:30:00Z", "America/Denver", "2026-11-01"},
		{"2026-11-02T07:00:00Z", "America/Denver", "2026-11-02"},
	} {
		at, err := time.Parse(time.RFC3339, c.at)
		if err != nil {
			t.Fatal(err)
		}
		var loc *time.Location // nil is the default
		if c.zone != "" {
			if loc, err = time.LoadLocation(c.zone); err != nil {
				t.Fatal(err)
			}
		}
		if got := Date(at, loc); got != c.want {
			t.Errorf("%s in %q: %s, want %s", c.at, c.zone, got, c.want)
		}
	}
}
