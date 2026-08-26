package radio

import (
	"path/filepath"
	"time"
)

// Found is a base station discovered on a serial port.
type Found struct {
	Port string
	Info Info
}

// Discover scans candidate serial ports, pings each, and returns the base
// stations that answer — with their memorized identity in Info.Name. Ports that
// don't speak the protocol are skipped. globs defaults to the macOS USB-CDC
// patterns; pass your own for other platforms (e.g. "/dev/ttyACM*").
func Discover(globs ...string) []Found {
	if len(globs) == 0 {
		globs = []string{"/dev/cu.usbmodem*"}
	}
	seen := map[string]bool{}
	var out []Found
	for _, g := range globs {
		ports, _ := filepath.Glob(g)
		for _, p := range ports {
			if seen[p] {
				continue
			}
			seen[p] = true
			conn, err := OpenSerial(p)
			if err != nil {
				continue
			}
			dev := NewDevice(conn)
			time.Sleep(300 * time.Millisecond) // settle after any open-triggered reset
			info, err := dev.Ping()
			dev.Close()
			if err == nil {
				out = append(out, Found{Port: p, Info: info})
			}
		}
	}
	return out
}

// FindByName returns the port of the discovered base whose memorized identity is
// name, or "" if none match.
func FindByName(name string, globs ...string) string {
	for _, f := range Discover(globs...) {
		if f.Info.Name == name {
			return f.Port
		}
	}
	return ""
}
