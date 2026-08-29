// Command radioctl exercises the radio driver directly over a base's USB
// serial link (§7 of the RFC). It bypasses the broadcast layer, the backend
// config, and the HTTP side channel: stop the backend, run radioctl, restart
// the backend.
//
// Target selection: --port gives a direct serial path; --base discovers the
// base by its memorized identity name. Exactly one is required.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"arclamp/internal/radio"
)

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("radioctl", flag.ExitOnError)
	port := fs.String("port", "", "direct serial path (bypass discovery)")
	base := fs.String("base", "", "discover base by memorized identity name")
	var globs multiFlag
	fs.Var(&globs, "globs", "serial glob(s) for --base (default /dev/ttyACM*)")
	fs.Parse(args)
	rest := fs.Args()
	if len(rest) == 0 {
		usage()
		return 2
	}
	if (*port == "") == (*base == "") {
		fmt.Fprintln(os.Stderr, "radioctl: exactly one of --port / --base is required")
		usage()
		return 2
	}
	if len(globs) == 0 {
		globs = []string{"/dev/ttyACM*"}
	}

	cmd, cmdArgs := rest[0], rest[1:]
	known := map[string]bool{
		"ping": true, "set-channel": true, "set-rate": true, "set-bandwidth": true,
		"set-txpower": true, "stop": true, "identify": true, "keepalive": true,
		"status": true, "light": true, "precise": true, "dfu": true,
		"scan":       true,
		"legacy-dfu": true, "reboot": true, "config": true, "send": true,
	}
	if !known[cmd] {
		fmt.Fprintf(os.Stderr, "radioctl: unknown command %q\n", cmd)
		usage()
		return 2
	}

	d, err := openDevice(*port, *base, globs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "radioctl:", err)
		return 1
	}
	defer d.Close()

	return runCmd(d, cmd, cmdArgs)
}

// runCmd builds the per-command flag set and dispatches.
func runCmd(d *radio.Device, cmd string, args []string) int {
	cs := flag.NewFlagSet(cmd, flag.ExitOnError)
	switch cmd {
	case "ping":
		cs.Parse(args)
		info, err := d.Ping()
		if err != nil {
			return fail(err)
		}
		fmt.Printf("FW=%d Proto=%d MaxIEPayload=%d Name=%q\n", info.FW, info.Proto, info.MaxIEPayload, info.Name)
		return 0

	case "set-channel":
		n := cs.Uint("num", 0, "channel number")
		cs.Parse(args)
		return report(d.SetChannel(uint8(*n)))

	case "set-rate":
		r := cs.String("rate", "", "symbolic (6m/11m/...) or numeric code")
		cs.Parse(args)
		rate, err := resolveRate(*r)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		return report(d.SetRate(rate))

	case "set-bandwidth":
		bw := cs.Uint("bw", 0, "0=default, 1=HT20, 2=HT40")
		cs.Parse(args)
		return report(d.SetBandwidth(uint8(*bw)))

	case "set-txpower":
		q := cs.Uint("qdbm", 0, "tx power in 0.25 dBm units")
		cs.Parse(args)
		return report(d.SetTxPower(uint8(*q)))

	case "stop":
		cs.Parse(args)
		return report(d.Stop())

	case "identify":
		name := cs.String("name", "", "new memorized identity (<=31 bytes)")
		cs.Parse(args)
		if *name == "" {
			fmt.Fprintln(os.Stderr, "radioctl: --name required")
			return 2
		}
		return report(d.SetIdentity(*name))

	case "keepalive":
		ms := cs.Uint("ms", 0, "keepalive interval ms")
		payload := cs.String("payload", "", "hex IE payload (AA:BB or AABB)")
		cs.Parse(args)
		ie, err := parseHex(*payload)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		return report(d.SetKeepalive(ie, uint16(*ms)))

	case "status":
		cs.Parse(args)
		st, err := d.Status()
		if err != nil {
			return fail(err)
		}
		fmt.Printf("Channel=%d Rate=%d QDepth=%d TxTotal=%d TxErr=%d TxFail=%d Dropped=%d LatAvgUS=%d LatMaxUS=%d\n",
			st.Channel, st.Rate, st.QDepth, st.TxTotal, st.TxErr, st.TxFail, st.Dropped, st.LatAvg, st.LatMax)
		return 0

	case "light":
		id := cs.Uint("id", 0, "bulb id")
		r := cs.Uint("r", 0, "red")
		g := cs.Uint("g", 0, "green")
		b := cs.Uint("b", 0, "blue")
		ww := cs.Uint("ww", 0, "warm white")
		cw := cs.Uint("cw", 0, "cold white")
		cs.Parse(args)
		c, err := colorUint8(r, g, b, ww, cw)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		if *id > 255 {
			fmt.Fprintln(os.Stderr, "radioctl: bulb id out of range (0-255)")
			return 2
		}
		return report(d.Send(radio.BuildLightUpdateV2([]radio.Entry{{ID: uint8(*id), Color: c}}), 1))

	case "precise":
		id := cs.Uint("id", 0, "bulb id")
		r := cs.Float64("r", 0, "red")
		g := cs.Float64("g", 0, "green")
		b := cs.Float64("b", 0, "blue")
		ww := cs.Float64("ww", 0, "warm white")
		cw := cs.Float64("cw", 0, "cold white")
		cs.Parse(args)
		if *id > 255 {
			fmt.Fprintln(os.Stderr, "radioctl: bulb id out of range (0-255)")
			return 2
		}
		return report(d.Send(radio.BuildPreciseLightUpdate(uint8(*id), radio.PreciseColor{
			R: float32(*r), G: float32(*g), B: float32(*b), WW: float32(*ww), CW: float32(*cw),
		}), 1))

	case "dfu", "reboot":
		id := cs.Uint("id", 0, "bulb id")
		repeat := cs.Uint("repeat", 1, "repeat count")
		cs.Parse(args)
		if *id > 255 {
			fmt.Fprintln(os.Stderr, "radioctl: bulb id out of range (0-255)")
			return 2
		}
		id8 := uint8(*id)
		seq := uint32(time.Now().Unix())
		var pkt []byte
		if cmd == "dfu" {
			pkt = radio.BuildEnterDFU(seq, id8, 0)
		} else {
			pkt = radio.BuildReboot(seq, id8, 0)
		}
		return report(d.Send(pkt, uint16(*repeat)))

	case "legacy-dfu":
		id := cs.Uint("id", 0, "bulb id")
		repeat := cs.Uint("repeat", 1, "repeat count")
		cs.Parse(args)
		if *id > 255 {
			fmt.Fprintln(os.Stderr, "radioctl: bulb id out of range (0-255)")
			return 2
		}
		pkt := radio.BuildLightUpdate(nil, 1, uint8(*id)) // legacy packet has no seq
		return report(d.Send(pkt, uint16(*repeat)))

	case "config":
		id := cs.Uint("id", 0, "bulb id")
		key := cs.Uint("key", 0, "config key (uint16)")
		value := cs.String("value", "", "config value hex (AA:BB or AABB)")
		repeat := cs.Uint("repeat", 1, "repeat count")
		cs.Parse(args)
		if *id > 255 {
			fmt.Fprintln(os.Stderr, "radioctl: bulb id out of range (0-255)")
			return 2
		}
		vbytes, err := parseHex(*value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		seq := uint32(time.Now().Unix())
		pkt, err := radio.BuildSetConfig(seq, uint8(*id), 0, uint16(*key), vbytes)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		return report(d.Send(pkt, uint16(*repeat)))

	case "scan":
		start := cs.Uint("start", 1, "first channel (clamped 1..14)")
		end := cs.Uint("end", 11, "last channel (clamped 1..14)")
		dwell := cs.Uint("dwell", 200, "dwell per channel ms (100..5000)")
		cs.Parse(args)
		res, err := d.Scan(uint8(*start), uint8(*end), uint16(*dwell))
		if err != nil {
			return fail(err)
		}
		// Effective dwell after firmware-side clamping — the airtime column's
		// denominator. Mirrors the device's own clamp.
		effDwell := uint32(radio.ClampScanDwell(uint16(*dwell)))
		printScanTable(res, effDwell)
		return 0

	case "send":
		payload := cs.String("payload", "", "raw hex IE payload")
		repeat := cs.Uint("repeat", 1, "repeat count")
		cs.Parse(args)
		hexStr := *payload
		if hexStr == "" && len(cs.Args()) > 0 {
			hexStr = cs.Args()[0]
		}
		ie, err := parseHex(hexStr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "radioctl:", err)
			return 2
		}
		return report(d.Send(ie, uint16(*repeat)))
	}
	return 2
}

// openDevice resolves the target base and opens its serial link.
func openDevice(port, base string, globs []string) (*radio.Device, error) {
	if port != "" {
		conn, err := radio.OpenSerial(port)
		if err != nil {
			return nil, err
		}
		return radio.NewDevice(conn), nil
	}
	p := radio.FindByName(base, globs...)
	if p == "" {
		return nil, fmt.Errorf("no base named %q found on %v", base, globs)
	}
	conn, err := radio.OpenSerial(p)
	if err != nil {
		return nil, err
	}
	return radio.NewDevice(conn), nil
}

func resolveRate(s string) (radio.Rate, error) {
	if r, ok := radio.ParseRate(s); ok {
		return r, nil
	}
	if n, err := strconv.ParseUint(s, 0, 8); err == nil {
		return radio.Rate(n), nil
	}
	return 0, fmt.Errorf("unknown rate %q (use symbolic 1m/2m/5.5m/11m/6m/12m/24m/54m or a numeric code)", s)
}

func colorUint8(r, g, b, ww, cw *uint) (radio.Color, error) {
	max := func(v *uint) (uint8, error) {
		if *v > 255 {
			return 0, fmt.Errorf("channel value %d out of range (0-255)", *v)
		}
		return uint8(*v), nil
	}
	var c radio.Color
	var err error
	if c.R, err = max(r); err != nil {
		return c, err
	}
	if c.G, err = max(g); err != nil {
		return c, err
	}
	if c.B, err = max(b); err != nil {
		return c, err
	}
	if c.WW, err = max(ww); err != nil {
		return c, err
	}
	if c.CW, err = max(cw); err != nil {
		return c, err
	}
	return c, nil
}

func parseHex(s string) ([]byte, error) {
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return nil, fmt.Errorf("empty hex")
	}
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("hex must have even length: %q", s)
	}
	out := make([]byte, 0, len(s)/2)
	for i := 0; i < len(s); i += 2 {
		b, err := strconv.ParseUint(s[i:i+2], 16, 8)
		if err != nil {
			return nil, fmt.Errorf("bad hex %q: %w", s[i:i+2], err)
		}
		out = append(out, byte(b))
	}
	return out, nil
}

// Channel-clearness thresholds, decided host-side (§3.1 of the channel-scan
// RFC): the firmware reports raw tallies only; "clear" is an operator display
// concern, so the heuristics live here, not in firmware.
const (
	scanStrongAPRSSI    = -70 // a competing AP at/above this dBm marks a channel busy
	scanQuietFramesPS   = 10  // frames/sec below this counts as quiet
	scanQuietAirtimePct = 0.5 // airtime below this % of the dwell counts as quiet
)

// scanVerdict labels one channel from its survey line.
func scanVerdict(s radio.ChannelScan, dwellMs uint32) string {
	if !s.Settable {
		return "unsettable"
	}
	if s.APCount > 0 && s.RSSIMax >= scanStrongAPRSSI {
		return "BUSY (strong AP)"
	}
	seconds := float64(dwellMs) / 1000.0
	framesPS := float64(s.Frames) / seconds
	airtimePct := 100.0 * float64(s.AirtimeUS) / (float64(dwellMs) * 1000.0)
	if framesPS < scanQuietFramesPS && airtimePct < scanQuietAirtimePct {
		return "CLEAR"
	}
	return "BUSY"
}

// printScanTable renders the survey as an aligned table plus a one-line
// recommendation: the quietest CLEAR channel in range, or none.
func printScanTable(res []radio.ChannelScan, dwellMs uint32) {
	fmt.Printf("%3s  %-9s  %8s  %8s  %7s  %8s  %8s  %3s  %s\n",
		"ch", "settable", "frames", "bytes", "airtime%", "rssi_avg", "rssi_max", "aps", "verdict")
	best := -1
	var bestAirtime float64
	for _, s := range res {
		airtimePct := 0.0
		if s.Settable {
			airtimePct = 100.0 * float64(s.AirtimeUS) / (float64(dwellMs) * 1000.0)
		}
		verdict := scanVerdict(s, dwellMs)
		set := "no"
		if s.Settable {
			set = "yes"
		}
		avg, max := "-", "-"
		aps := "-"
		frames, bytes := "-", "-"
		at := "-"
		if s.Settable {
			frames = fmt.Sprintf("%d", s.Frames)
			bytes = fmt.Sprintf("%d", s.Bytes)
			at = fmt.Sprintf("%.2f", airtimePct)
			avg = fmt.Sprintf("%d", s.RSSIAvg)
			max = fmt.Sprintf("%d", s.RSSIMax)
			aps = fmt.Sprintf("%d", s.APCount)
		}
		fmt.Printf("%3d  %-9s  %8s  %8s  %7s  %8s  %8s  %3s  %s\n",
			s.Channel, set, frames, bytes, at, avg, max, aps, verdict)
		if verdict == "CLEAR" && (best == -1 || airtimePct < bestAirtime) {
			best = int(s.Channel)
			bestAirtime = airtimePct
		}
	}
	if best != -1 {
		fmt.Printf("recommend: channel %d (quietest clear channel in range)\n", best)
	} else {
		fmt.Println("recommend: no clear channel in range")
	}
}

func report(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, "radioctl:", err)
		return 1
	}
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "radioctl:", err)
	return 1
}

func usage() {
	fmt.Fprint(os.Stderr, `radioctl — exercise a base station over serial (§7)

usage: radioctl (--port <path> | --base <name>) <cmd> [flags]
       radioctl --port /dev/ttyACM0 set-channel --num 3
       radioctl --base living-room light --id 5 --r 255 --g 0 --b 0

commands:
  ping          print FW/Proto/MaxIEPayload/Name
  set-channel   --num
  set-rate      --rate (symbolic or numeric code)
  set-bandwidth --bw (0=default 1=HT20 2=HT40)
  set-txpower   --qdbm (0.25 dBm units)
  stop
  identify      --name
  keepalive     --ms --payload <hex>
  status
  scan          --start [--end] [--dwell ms] (survey channels; default 1..11)
  light         --id --r --g --b --ww --cw (uint8)
  precise       --id --r --g --b --ww --cw (float32)
  dfu           --id [--repeat]
  legacy-dfu    --id [--repeat]
  reboot        --id [--repeat]
  config        --id --key <u16> --value <hex> [--repeat]
  send          <hex> [--repeat]
`)
}
