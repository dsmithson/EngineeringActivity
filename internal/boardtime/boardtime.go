// Package boardtime decides what "today" is for the work item pages. The web server (current
// iteration) and the collector (data-quality rules) both use it, so they agree on the date.
package boardtime

import (
	"fmt"
	"os"
	"path"
	"strings"
	"time"
	_ "time/tzdata" // zone rules for images and hosts without a zoneinfo directory
)

// EnvVar names the setting. It must have the same value for the web server and the collector.
const EnvVar = "BOARD_TIME_ZONE"

// FromEnv loads the zone named by EnvVar; unset or blank means UTC.
func FromEnv() (*time.Location, error) {
	name := strings.TrimSpace(os.Getenv(EnvVar))
	if name == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(name)
	// "Local" (in Go) and "localtime" (a link in zoneinfo directories, whose file names can be
	// case-insensitive) load, but mean something different on each host.
	base := path.Base(name)
	if err != nil || strings.EqualFold(base, "Local") || strings.EqualFold(base, "localtime") {
		return nil, fmt.Errorf("%s: %q is not an IANA time zone name such as America/Denver or UTC", EnvVar, name)
	}
	return loc, nil
}

// Date is the calendar date (YYYY-MM-DD) at the instant t in loc; a nil loc means UTC.
func Date(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format(time.DateOnly)
}
