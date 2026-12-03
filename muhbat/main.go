// muhbat - battery status and health, read straight from sysfs.
//
// Build:
//
//	CGO_ENABLED=0 go build -o muhbat main.go
//
// Standard library only, no cgo, no external commands, read-only. Every fact
// comes from /sys/class/power_supply; anything that cannot be established from
// those files is reported as "unknown".
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	toolName    = "muhbat"
	toolVersion = "1.0"
	unknown     = "unknown"
	defaultRoot = "/sys/class/power_supply"
)

// ---------------------------------------------------------------------------
// sysfs access
// ---------------------------------------------------------------------------

type supply struct {
	name  string
	props map[string]string
}

// readSupplies reads only regular files; symlinked power_supply directories
// are followed by os.ReadDir on the path itself.
func readSupplies(root string) ([]supply, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []supply
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		dir := filepath.Join(root, name)
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		props := map[string]string{}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err == nil {
				props[f.Name()] = strings.TrimSpace(string(b))
			}
		}
		if len(props) == 0 {
			continue
		}
		out = append(out, supply{name: name, props: props})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func resolveRoot(p string) string {
	if p == "" {
		return defaultRoot
	}
	// Accept either a power_supply directory or the root of a sysfs tree.
	candidate := filepath.Join(p, "class", "power_supply")
	if st, err := os.Stat(candidate); err == nil && st.IsDir() {
		return candidate
	}
	return p
}

func number(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func text(v string) string {
	if strings.TrimSpace(v) == "" {
		return unknown
	}
	return strings.TrimSpace(v)
}

func isBattery(s supply) bool {
	t := strings.ToLower(s.props["type"])
	if t == "battery" {
		return true
	}
	// Some kernels omit "type"; a BAT* name is the conventional fallback.
	return t == "" && strings.HasPrefix(strings.ToUpper(s.name), "BAT")
}

// ---------------------------------------------------------------------------
// Analysis
// ---------------------------------------------------------------------------

type battery struct {
	name         string
	chargePct    float64
	hasCharge    bool
	status       string
	powerW       float64
	hasPower     bool
	voltageV     float64
	hasVoltage   bool
	timeToEmpty  string
	timeToFull   string
	healthPct    float64
	hasHealth    bool
	healthFull   string
	healthDes    string
	cycles       int64
	hasCycles    bool
	cycleNote    string
	manufacturer string
	model        string
	technology   string
}

// Power model (all sysfs values are micro-units):
//
//	energy layout: power_now is µW, energy_now/full are µWh.
//	charge layout: current_now is µA, voltage_now is µV, charge_* are µAh.
//	  power[µW] = current[µA] * voltage[µV] / 1e6
//	  energy[µWh] = charge[µAh] * voltage[µV] / 1e6
//
//	time_to_empty = energy_now * 3600 / power     (seconds)
//	time_to_full = (energy_full - energy_now) * 3600 / power
//
// The charge layout assumes voltage_now applies to the whole capacity range;
// it is the only voltage sysfs exposes. No time_* file is used because its
// unit varies between kernels. If any input is missing or power is zero,
// the time is "unknown" rather than estimated.
func analyze(s supply) battery {
	p := s.props
	b := battery{
		name:         s.name,
		status:       text(p["status"]),
		manufacturer: text(p["manufacturer"]),
		model:        text(first(p["model_name"], p["name"])),
		technology:   text(p["technology"]),
	}

	voltµV, hasVoltµV := number(p["voltage_now"])
	if hasVoltµV {
		b.voltageV = voltµV / 1e6
		b.hasVoltage = true
	}

	var energyNow, energyFull float64
	var hasNow, hasFull bool
	if v, ok := number(p["energy_now"]); ok {
		energyNow, hasNow = v, true
		if f, ok := number(p["energy_full"]); ok {
			energyFull, hasFull = f, true
		}
	} else if v, ok := number(p["charge_now"]); ok && hasVoltµV && voltµV > 0 {
		energyNow, hasNow = v*voltµV/1e6, true
		if f, ok := number(p["charge_full"]); ok {
			energyFull, hasFull = f*voltµV/1e6, true
		}
	}

	if c, ok := number(p["capacity"]); ok && c >= 0 && c <= 100 {
		b.chargePct, b.hasCharge = c, true
	} else if hasNow && hasFull && energyFull > 0 {
		b.chargePct, b.hasCharge = 100*energyNow/energyFull, true
	}

	var powerµW float64
	var hasPowerµW bool
	if v, ok := number(p["power_now"]); ok {
		powerµW, hasPowerµW = v, true
	} else if c, ok := number(p["current_now"]); ok && hasVoltµV {
		powerµW, hasPowerµW = math.Abs(c)*voltµV/1e6, true
	}
	if hasPowerµW {
		b.powerW = powerµW / 1e6
		b.hasPower = true
	}

	if hasNow && hasPowerµW && powerµW > 0 {
		switch strings.ToLower(b.status) {
		case "discharging":
			b.timeToEmpty = duration(energyNow * 3600 / powerµW)
		case "charging":
			if hasFull {
				if remaining := energyFull - energyNow; remaining > 0 {
					b.timeToFull = duration(remaining * 3600 / powerµW)
				}
			}
		}
	}

	if f, ok := number(p["energy_full"]); ok {
		if d, ok := number(p["energy_full_design"]); ok && d > 0 {
			b.healthPct, b.hasHealth = 100*f/d, true
			b.healthFull, b.healthDes = fmtWh(f), fmtWh(d)
		}
	} else if f, ok := number(p["charge_full"]); ok {
		if d, ok := number(p["charge_full_design"]); ok && d > 0 {
			b.healthPct, b.hasHealth = 100*f/d, true
			b.healthFull, b.healthDes = fmtmAh(f), fmtmAh(d)
		}
	}

	if c, ok := number(p["cycle_count"]); ok && c >= 0 && c == math.Trunc(c) {
		b.cycles, b.hasCycles = int64(c), true
		if c == 0 {
			// Many firmware implementations always report zero.
			b.cycleNote = "0 may mean unsupported"
		}
	}

	return b
}

func first(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func fmtWh(µWh float64) string  { return fmt.Sprintf("%.1f Wh", µWh/1e6) }
func fmtmAh(µAh float64) string { return fmt.Sprintf("%.0f mAh", µAh/1000) }

func duration(seconds float64) string {
	if seconds <= 0 || seconds > 1e9 {
		return ""
	}
	total := int64(seconds + 0.5)
	h, m, s := total/3600, (total%3600)/60, total%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %02dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %02ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func acConnected(supplies []supply) any {
	found, connected := false, false
	for _, s := range supplies {
		t := strings.ToLower(s.props["type"])
		if t != "ac" && t != "mains" {
			continue
		}
		if v, ok := number(s.props["online"]); ok {
			found = true
			if v != 0 {
				connected = true
			}
		}
	}
	if !found {
		return unknown
	}
	return connected
}

// ---------------------------------------------------------------------------
// Colors and formatting
// ---------------------------------------------------------------------------

type palette struct{ enabled bool }

func newPalette(noColor bool) palette {
	if noColor {
		return palette{}
	}
	if v, ok := os.LookupEnv("NO_COLOR"); ok && v != "" {
		return palette{}
	}
	st, err := os.Stdout.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return palette{}
	}
	return palette{enabled: true}
}

func (p palette) paint(s, code string) string {
	if !p.enabled || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func known(v float64, ok bool, format string) string {
	if !ok {
		return unknown
	}
	return fmt.Sprintf(format, v)
}

func orUnknown(s string) string {
	if s == "" {
		return unknown
	}
	return s
}

func chargeBar(pct float64, ok bool, p palette) string {
	if !ok {
		return unknown
	}
	const cells = 20
	filled := int(math.Round(pct / 100 * cells))
	if filled < 0 {
		filled = 0
	}
	if filled > cells {
		filled = cells
	}
	code := "0;36"
	if pct < 20 {
		code = "0;33"
	}
	bar := p.paint(strings.Repeat("█", filled), code) +
		p.paint(strings.Repeat("░", cells-filled), "0;90")
	return fmt.Sprintf("%.0f%% [%s]", pct, bar)
}

// ---------------------------------------------------------------------------
// Text output
// ---------------------------------------------------------------------------

type kv struct{ label, value string }

func printKV(rows []kv, p palette) {
	width := 0
	for _, r := range rows {
		if len(r.label) > width {
			width = len(r.label)
		}
	}
	for _, r := range rows {
		label := r.label + strings.Repeat(" ", width-len(r.label))
		fmt.Println(p.paint(label, "1;34") + ": " + p.paint(r.value, "0;37"))
	}
}

func renderText(ac any, bs []battery, p palette) {
	acText := unknown
	if v, ok := ac.(bool); ok {
		if v {
			acText = "yes"
		} else {
			acText = "no"
		}
	}
	printKV([]kv{{"AC connected", acText}}, p)
	if len(bs) == 0 {
		fmt.Println("No battery found")
		return
	}
	for i, b := range bs {
		if i > 0 {
			fmt.Println()
		}
		fmt.Println(p.paint("Battery: "+b.name, "1;36"))
		rows := []kv{
			{"Manufacturer", b.manufacturer},
			{"Model", b.model},
			{"Technology", b.technology},
			{"Status", b.status},
			{"Charge", chargeBar(b.chargePct, b.hasCharge, p)},
			{"Power draw", known(b.powerW, b.hasPower, "%.2f W")},
			{"Voltage", known(b.voltageV, b.hasVoltage, "%.2f V")},
			{"Time to empty", orUnknown(b.timeToEmpty)},
			{"Time to full", orUnknown(b.timeToFull)},
		}
		health := unknown
		if b.hasHealth {
			health = fmt.Sprintf("%.1f%% (full %s / design %s)", b.healthPct, b.healthFull, b.healthDes)
		}
		rows = append(rows, kv{"Health", health})
		cycles := unknown
		if b.hasCycles {
			cycles = strconv.FormatInt(b.cycles, 10)
			if b.cycleNote != "" {
				cycles += " (" + b.cycleNote + ")"
			}
		}
		rows = append(rows, kv{"Cycle count", cycles})
		printKV(rows, p)
	}
}

// ---------------------------------------------------------------------------
// JSON output
// ---------------------------------------------------------------------------

type jsonHealth struct {
	Percent float64 `json:"percent"`
	Full    string  `json:"full"`
	Design  string  `json:"design"`
}

type jsonBattery struct {
	Name          string `json:"name"`
	ChargePercent any    `json:"charge_percent"`
	Status        string `json:"status"`
	PowerDrawW    any    `json:"power_draw_w"`
	VoltageV      any    `json:"voltage_v"`
	TimeToEmpty   any    `json:"time_to_empty"`
	TimeToFull    any    `json:"time_to_full"`
	Health        any    `json:"health"`
	CycleCount    any    `json:"cycle_count"`
	CycleNote     string `json:"cycle_count_note,omitempty"`
	Manufacturer  string `json:"manufacturer"`
	Model         string `json:"model"`
	Technology    string `json:"technology"`
}

type jsonOutput struct {
	Tool        string        `json:"tool"`
	Version     string        `json:"version"`
	Sysfs       string        `json:"sysfs"`
	ACConnected any           `json:"ac_connected"`
	Batteries   []jsonBattery `json:"batteries"`
	Note        string        `json:"note,omitempty"`
}

func jnum(v float64, ok bool) any {
	if !ok {
		return unknown
	}
	return v
}

func renderJSON(root string, ac any, bs []battery) {
	o := jsonOutput{
		Tool: toolName, Version: toolVersion, Sysfs: root,
		ACConnected: ac, Batteries: []jsonBattery{},
	}
	if len(bs) == 0 {
		o.Note = "no battery found"
	}
	for _, b := range bs {
		jb := jsonBattery{
			Name: b.name, ChargePercent: jnum(b.chargePct, b.hasCharge),
			Status: b.status, PowerDrawW: jnum(b.powerW, b.hasPower),
			VoltageV:    jnum(b.voltageV, b.hasVoltage),
			TimeToEmpty: orUnknown(b.timeToEmpty), TimeToFull: orUnknown(b.timeToFull),
			Manufacturer: b.manufacturer, Model: b.model, Technology: b.technology,
		}
		if b.hasHealth {
			jb.Health = jsonHealth{Percent: b.healthPct, Full: b.healthFull, Design: b.healthDes}
		} else {
			jb.Health = unknown
		}
		if b.hasCycles {
			jb.CycleCount = b.cycles
			jb.CycleNote = b.cycleNote
		} else {
			jb.CycleCount = unknown
		}
		o.Batteries = append(o.Batteries, jb)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(o); err != nil {
		fmt.Fprintln(os.Stderr, toolName+": json error:", err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

func main() {
	jsonOut := flag.Bool("json", false, "emit JSON")
	noColor := flag.Bool("no-color", false, "disable ANSI colors")
	sysfs := flag.String("sysfs", "", "path to a power_supply directory or a sysfs root")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "%s %s - battery status and health\n\n", toolName, toolVersion)
		fmt.Fprintf(os.Stderr, "Usage: %s [options]\n\n", toolName)
		fmt.Fprintf(os.Stderr, "Options:\n")
		fmt.Fprintf(os.Stderr, "  --json            emit JSON\n")
		fmt.Fprintf(os.Stderr, "  --no-color        disable ANSI colors\n")
		fmt.Fprintf(os.Stderr, "  --sysfs <path>    read a different power_supply tree\n")
		fmt.Fprintf(os.Stderr, "  -h, --help        show this help\n")
	}
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, toolName+": unexpected arguments:", strings.Join(flag.Args(), " "))
		flag.Usage()
		os.Exit(2)
	}

	root := resolveRoot(*sysfs)
	supplies, err := readSupplies(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: cannot read %s: %v\n", toolName, root, err)
		os.Exit(1)
	}

	ac := acConnected(supplies)
	var bs []battery
	for _, s := range supplies {
		if isBattery(s) {
			bs = append(bs, analyze(s))
		}
	}

	if *jsonOut {
		renderJSON(root, ac, bs)
		return
	}
	renderText(ac, bs, newPalette(*noColor))
}
