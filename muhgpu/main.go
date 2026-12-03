// muhgpu prints GPU information beside original per-vendor artwork.
//
// Build:
//
//	CGO_ENABLED=0 go build -o muhgpu main.go
//
// Run:
//
//	./muhgpu --live
//
// It is deliberately self-contained: only the Go standard library is used.
// Detection reads sysfs and, in --live mode only, nvidia-smi.  A small
// built-in spec table covers a few devices for which the author has verified
// the data; anything else is reported as "unknown" rather than guessed.
package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	programName   = "muhgpu"
	programVer    = "1.0.0"
	defaultSysfs  = "/sys"
	defaultPCIIDs = "/usr/share/hwdata/pci.ids"
)

// ---------------------------------------------------------------------------
// CLI
// ---------------------------------------------------------------------------

type options struct {
	live     bool
	noColor  bool
	json     bool
	sysfs    string
	pciIDs   string
	showHelp bool
	showVer  bool
}

func usage(out io.Writer) {
	fmt.Fprintf(out, `%s %s - GPU information beside original ASCII/Unicode art

Usage:
  %s [flags]

Flags:
      --live            read live sensors (nvidia-smi for NVIDIA)
      --no-color        disable ANSI color
      --json            emit machine-readable JSON instead of art
      --sysfs PATH      sysfs root (default %s)
      --pci-ids PATH    pci.ids path (default %s)
  -h, --help            show this help
  -V, --version         show version

Environment:
  NO_COLOR              disable color when set
  COLORTERM             "truecolor" or "24bit" selects 24-bit color
  COLUMNS               terminal width override
`, programName, programVer, programName, defaultSysfs, defaultPCIIDs)
}

func parseOptions(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet(programName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&o.live, "live", false, "read live sensors")
	fs.BoolVar(&o.noColor, "no-color", false, "disable ANSI color")
	fs.BoolVar(&o.json, "json", false, "emit JSON")
	fs.StringVar(&o.sysfs, "sysfs", defaultSysfs, "sysfs root")
	fs.StringVar(&o.pciIDs, "pci-ids", defaultPCIIDs, "pci.ids path")
	fs.BoolVar(&o.showHelp, "help", false, "show help")
	fs.BoolVar(&o.showHelp, "h", false, "show help")
	fs.BoolVar(&o.showVer, "version", false, "show version")
	fs.BoolVar(&o.showVer, "V", false, "show version")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() != 0 {
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return o, nil
}

func main() {
	opts, err := parseOptions(os.Args[1:])
	if err != nil {
		if err == flag.ErrHelp {
			usage(os.Stdout)
			return
		}
		fmt.Fprintf(os.Stderr, "%s: %v\n\n", programName, err)
		usage(os.Stderr)
		os.Exit(2)
	}
	if opts.showHelp {
		usage(os.Stdout)
		return
	}
	if opts.showVer {
		fmt.Printf("%s %s\n", programName, programVer)
		return
	}

	gpus, err := detectGPUs(opts.sysfs, loadPCIIDs(opts.pciIDs))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", programName, err)
		os.Exit(1)
	}

	if opts.live {
		collectLive(gpus)
	}
	for _, g := range gpus {
		finalizeGPU(g)
	}

	if opts.json {
		if err := writeJSON(os.Stdout, gpus); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", programName, err)
			os.Exit(1)
		}
		return
	}

	if len(gpus) == 0 {
		fmt.Fprintf(os.Stderr, "%s: no PCI display devices found under %s\n",
			programName, filepath.Join(opts.sysfs, "bus", "pci", "devices"))
		return
	}
	renderGPUs(os.Stdout, gpus, opts)
}

// ---------------------------------------------------------------------------
// Detection
// ---------------------------------------------------------------------------

type pciDB struct {
	vendors map[string]string
	devices map[string]string
}

func loadPCIIDs(path string) *pciDB {
	db := &pciDB{
		vendors: make(map[string]string),
		devices: make(map[string]string),
	}
	f, err := os.Open(path)
	if err != nil && path == defaultPCIIDs {
		// Some distributions keep the same file in /usr/share/misc.
		f, err = os.Open("/usr/share/misc/pci.ids")
	}
	if err != nil {
		return db
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	vendor := ""
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line[0] != '\t' {
			if len(line) >= 4 && isHex4(line[:4]) {
				vendor = strings.ToLower(line[:4])
				name := strings.TrimSpace(line[4:])
				if name != "" {
					db.vendors[vendor] = name
				}
			}
			continue
		}
		tabs := 0
		for tabs < len(line) && line[tabs] == '\t' {
			tabs++
		}
		if tabs != 1 || vendor == "" || len(line) < 5 {
			continue
		}
		rest := line[1:]
		if len(rest) < 5 || !isHex4(rest[:4]) {
			continue
		}
		id := strings.ToLower(rest[:4])
		name := strings.TrimSpace(rest[4:])
		if name != "" {
			db.devices[vendor+":"+id] = name
		}
	}
	return db
}

func (db *pciDB) vendorName(id string) string {
	if id == "" {
		return ""
	}
	return db.vendors[strings.ToLower(id)]
}

func (db *pciDB) deviceName(vendor, device string) string {
	if vendor == "" || device == "" {
		return ""
	}
	return db.devices[strings.ToLower(vendor)+":"+strings.ToLower(device)]
}

type GPU struct {
	Index         int      `json:"index"`
	Vendor        string   `json:"vendor"`
	VendorID      string   `json:"vendor_id"`
	DeviceID      string   `json:"device_id"`
	Name          string   `json:"name"`
	PCIID         string   `json:"pci_id"`
	BusAddress    string   `json:"bus_address"`
	Class         string   `json:"class"`
	Driver        string   `json:"driver"`
	PowerState    string   `json:"power_state"`
	RuntimeStatus string   `json:"runtime_status"`
	Suspended     bool     `json:"suspended"`
	PCIe          PCIeInfo `json:"pcie"`

	Architecture  string     `json:"architecture"`
	ProcessNode   string     `json:"process_node"`
	ComputeUnits  *UnitsInfo `json:"compute_units"`
	ShaderUnits   *int       `json:"shader_units"`
	Memory        MemoryInfo `json:"memory"`
	MaxClockMHz   *int       `json:"max_clock_mhz"`
	PeakFP32FLOPs *float64   `json:"peak_fp32_flops"`

	Notes []string  `json:"notes,omitempty"`
	Live  *LiveInfo `json:"live,omitempty"`

	sysfsDir    string
	maxClockMHz int
}

type UnitsInfo struct {
	Count *int   `json:"count"`
	Kind  string `json:"kind"`
	Note  string `json:"note,omitempty"`
}

type MemoryInfo struct {
	SizeBytes    *uint64 `json:"size_bytes"`
	Type         string  `json:"type"`
	BusWidthBits *int    `json:"bus_width_bits"`
	Shared       bool    `json:"shared"`
}

type PCIeInfo struct {
	CurrentSpeed string `json:"current_speed"`
	CurrentWidth string `json:"current_width"`
	MaxSpeed     string `json:"max_speed"`
	MaxWidth     string `json:"max_width"`
}

type LiveInfo struct {
	Source              string   `json:"source,omitempty"`
	VRAMUsedBytes       *uint64  `json:"vram_used_bytes,omitempty"`
	VRAMTotalBytes      *uint64  `json:"vram_total_bytes,omitempty"`
	TemperatureC        *float64 `json:"temperature_c,omitempty"`
	GraphicsClockMHz    *int     `json:"graphics_clock_mhz,omitempty"`
	MemoryClockMHz      *int     `json:"memory_clock_mhz,omitempty"`
	MaxGraphicsClockMHz *int     `json:"max_graphics_clock_mhz,omitempty"`
	PowerWatts          *float64 `json:"power_watts,omitempty"`
	UtilizationPercent  *int     `json:"utilization_percent,omitempty"`
	Skipped             string   `json:"skipped,omitempty"`
}

// gpuSpec is a deliberately small, verified table.  Every entry carries its
// own source comment.  Unknown devices are not guessed.
type gpuSpec struct {
	architecture  string
	processNode   string
	computeUnits  int
	unitKind      string
	unitNote      string
	shaderUnits   int
	memoryType    string
	busWidthBits  int
	sharedMemory  bool
	boostClockMHz int
}

var gpuSpecs = map[string]gpuSpec{
	// Source: TechPowerUp GPU Database, "NVIDIA GeForce MX550" (TU117, 12 nm,
	// 1024 shading units, 16 SMs, 64-bit GDDR6, 1320 MHz boost).
	"10de:1f9f": {architecture: "Turing", processNode: "12 nm", computeUnits: 16, unitKind: "SM", shaderUnits: 1024, memoryType: "GDDR6", busWidthBits: 64, boostClockMHz: 1320},
	// Source: TechPowerUp GPU Database, "NVIDIA GeForce MX550" (alternate ID).
	"10de:1fa0": {architecture: "Turing", processNode: "12 nm", computeUnits: 16, unitKind: "SM", shaderUnits: 1024, memoryType: "GDDR6", busWidthBits: 64, boostClockMHz: 1320},

	// Source: TechPowerUp GPU Database, "AMD Radeon RX 7900 XTX" (Navi 31,
	// RDNA 3, 96 CUs, 12288 shaders, 384-bit GDDR6, 2500 MHz boost).
	"1002:744c": {architecture: "RDNA 3", processNode: "5 nm (GCD) / 6 nm (MCD)", computeUnits: 96, unitKind: "CU", shaderUnits: 12288, memoryType: "GDDR6", busWidthBits: 384, boostClockMHz: 2500},
	// Source: TechPowerUp GPU Database, "AMD Radeon RX 6700 XT" (Navi 22,
	// RDNA 2, 40 CUs, 2560 shaders, 192-bit GDDR6, 2581 MHz boost).
	"1002:73df": {architecture: "RDNA 2", processNode: "7 nm", computeUnits: 40, unitKind: "CU", shaderUnits: 2560, memoryType: "GDDR6", busWidthBits: 192, boostClockMHz: 2581},
	// Source: TechPowerUp GPU Database, "AMD Radeon 680M" (Rembrandt, RDNA 2,
	// 12 CUs, 768 shaders, shared system memory, 2200 MHz boost).
	"1002:1681": {architecture: "RDNA 2", processNode: "6 nm", computeUnits: 12, unitKind: "CU", shaderUnits: 768, memoryType: "system RAM (shared)", sharedMemory: true, boostClockMHz: 2200},

	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 96 EUs,
	// Xe-LP/Gen12.2, Intel 7.
	"8086:46a0": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 96, unitKind: "EU", shaderUnits: 768, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 96 EUs.
	"8086:46b0": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 96, unitKind: "EU", shaderUnits: 768, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 96 EUs.
	"8086:46c0": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 96, unitKind: "EU", shaderUnits: 768, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 80 EUs.
	"8086:46a1": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 80, unitKind: "EU", shaderUnits: 640, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 80 EUs.
	"8086:46b1": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 80, unitKind: "EU", shaderUnits: 640, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe, 80 EUs.
	"8086:46c1": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 80, unitKind: "EU", shaderUnits: 640, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:46a6": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:46a8": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:46aa": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:4626": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:4628": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P Iris Xe; EU count
	// depends on the CPU SKU (96 or 80).
	"8086:462a": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "96/80, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics,
	// 64 EUs.
	"8086:46a2": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 64, unitKind: "EU", shaderUnits: 512, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics,
	// 64 EUs.
	"8086:46b3": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 64, unitKind: "EU", shaderUnits: 512, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics,
	// 64 EUs.
	"8086:46c2": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", computeUnits: 64, unitKind: "EU", shaderUnits: 512, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics; EU
	// count depends on the CPU SKU (64 or 48).
	"8086:46a3": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "64/48, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics; EU
	// count depends on the CPU SKU (64 or 48).
	"8086:46b2": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "64/48, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-P UHD Graphics; EU
	// count depends on the CPU SKU (64 or 48).
	"8086:46c3": {architecture: "Xe-LP (Gen12.2)", processNode: "Intel 7", unitKind: "EU", unitNote: "64/48, SKU-dependent", memoryType: "system RAM (shared)", sharedMemory: true},

	// Source: Intel "Supported Hardware" table, Alder Lake-S UHD Graphics 770,
	// 32 EUs.
	"8086:4680": {architecture: "Xe (Gen12.2)", processNode: "Intel 7", computeUnits: 32, unitKind: "EU", shaderUnits: 256, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-S UHD Graphics 770,
	// 32 EUs.
	"8086:4690": {architecture: "Xe (Gen12.2)", processNode: "Intel 7", computeUnits: 32, unitKind: "EU", shaderUnits: 256, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-S UHD Graphics 730,
	// 24 EUs.
	"8086:4682": {architecture: "Xe (Gen12.2)", processNode: "Intel 7", computeUnits: 24, unitKind: "EU", shaderUnits: 192, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-S UHD Graphics 730,
	// 24 EUs.
	"8086:4692": {architecture: "Xe (Gen12.2)", processNode: "Intel 7", computeUnits: 24, unitKind: "EU", shaderUnits: 192, memoryType: "system RAM (shared)", sharedMemory: true},
	// Source: Intel "Supported Hardware" table, Alder Lake-S UHD Graphics 710,
	// 16 EUs.
	"8086:4693": {architecture: "Xe (Gen12.2)", processNode: "Intel 7", computeUnits: 16, unitKind: "EU", shaderUnits: 128, memoryType: "system RAM (shared)", sharedMemory: true},
}

func detectGPUs(sysfsRoot string, db *pciDB) ([]*GPU, error) {
	dir := filepath.Join(sysfsRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	var gpus []*GPU
	for _, entry := range entries {
		devPath := filepath.Join(dir, entry.Name())
		if g, ok := detectGPU(devPath, entry.Name(), db); ok {
			gpus = append(gpus, g)
		}
	}
	sort.Slice(gpus, func(i, j int) bool {
		return gpus[i].BusAddress < gpus[j].BusAddress
	})
	for i, g := range gpus {
		g.Index = i
	}
	return gpus, nil
}

func detectGPU(devPath, dirName string, db *pciDB) (*GPU, bool) {
	// Read runtime_status before anything that could touch the device.  The
	// cached vendor/device/class attributes and uevent are safe, but PCIe
	// link, hwmon, clocks and VRAM are not read while suspended.
	runtimeStatus := strings.ToLower(readTrim(filepath.Join(devPath, "power", "runtime_status")))
	suspended := runtimeStatus == "suspended" || runtimeStatus == "suspending"

	uevent := readUevent(filepath.Join(devPath, "uevent"))
	class := normalizeClass(firstNonEmpty(uevent["PCI_CLASS"], readTrim(filepath.Join(devPath, "class"))))
	if class == "" || !strings.HasPrefix(class, "03") {
		return nil, false
	}

	vendor, device := splitPCIID(uevent["PCI_ID"])
	if vendor == "" {
		vendor = normalizeHex4(readTrim(filepath.Join(devPath, "vendor")))
	}
	if device == "" {
		device = normalizeHex4(readTrim(filepath.Join(devPath, "device")))
	}
	if vendor == "" || device == "" {
		return nil, false
	}

	g := &GPU{
		VendorID:      vendor,
		DeviceID:      device,
		PCIID:         vendor + ":" + device,
		BusAddress:    firstNonEmpty(normalizeBusID(uevent["PCI_SLOT_NAME"]), normalizeBusID(dirName)),
		Class:         "0x" + class,
		sysfsDir:      devPath,
		Driver:        firstNonEmpty(uevent["DRIVER"], driverName(devPath)),
		PowerState:    firstNonEmpty(readTrim(filepath.Join(devPath, "power_state")), "unknown"),
		RuntimeStatus: firstNonEmpty(runtimeStatus, "unknown"),
		Suspended:     suspended,
		Architecture:  "unknown",
		ProcessNode:   "unknown",
		Memory:        MemoryInfo{Type: "unknown"},
		PCIe: PCIeInfo{
			CurrentSpeed: "unknown",
			CurrentWidth: "unknown",
			MaxSpeed:     "unknown",
			MaxWidth:     "unknown",
		},
	}

	g.Vendor = vendorDisplay(vendor, db)
	g.Name = firstNonEmpty(db.deviceName(vendor, device), g.PCIID)
	if g.BusAddress == "" {
		g.BusAddress = "unknown"
	}

	if spec, ok := gpuSpecs[g.PCIID]; ok {
		g.Architecture = spec.architecture
		g.ProcessNode = spec.processNode
		if spec.computeUnits > 0 {
			n := spec.computeUnits
			g.ComputeUnits = &UnitsInfo{Count: &n, Kind: spec.unitKind}
		} else if spec.unitKind != "" {
			g.ComputeUnits = &UnitsInfo{Kind: spec.unitKind, Note: spec.unitNote}
		}
		if spec.shaderUnits > 0 {
			n := spec.shaderUnits
			g.ShaderUnits = &n
		}
		if spec.memoryType != "" {
			g.Memory.Type = spec.memoryType
		}
		if spec.busWidthBits > 0 {
			n := spec.busWidthBits
			g.Memory.BusWidthBits = &n
		}
		g.Memory.Shared = spec.sharedMemory
		if spec.boostClockMHz > 0 {
			g.maxClockMHz = spec.boostClockMHz
		}
	}

	if !suspended {
		readPCIe(devPath, g)
		readStaticVRAM(devPath, g)
		if g.maxClockMHz == 0 {
			g.maxClockMHz = readMaxClockMHz(devPath)
		}
	}

	return g, true
}

func vendorDisplay(id string, db *pciDB) string {
	switch id {
	case "10de":
		return "NVIDIA"
	case "1002":
		return "AMD"
	case "8086":
		return "Intel"
	}
	if name := db.vendorName(id); name != "" {
		return name
	}
	return id
}

func readPCIe(devPath string, g *GPU) {
	g.PCIe.CurrentSpeed = normalizeLinkSpeed(readTrim(filepath.Join(devPath, "current_link_speed")))
	g.PCIe.CurrentWidth = normalizeLinkWidth(readTrim(filepath.Join(devPath, "current_link_width")))
	g.PCIe.MaxSpeed = normalizeLinkSpeed(readTrim(filepath.Join(devPath, "max_link_speed")))
	g.PCIe.MaxWidth = normalizeLinkWidth(readTrim(filepath.Join(devPath, "max_link_width")))

	// Older kernels/drivers may use these names.
	if g.PCIe.CurrentSpeed == "unknown" {
		g.PCIe.CurrentSpeed = normalizeLinkSpeed(readTrim(filepath.Join(devPath, "link_speed")))
	}
	if g.PCIe.CurrentWidth == "unknown" {
		g.PCIe.CurrentWidth = normalizeLinkWidth(readTrim(filepath.Join(devPath, "link_width")))
	}
}

func readStaticVRAM(devPath string, g *GPU) {
	if v, ok := readUintFile(filepath.Join(devPath, "mem_info_vram_total")); ok {
		g.Memory.SizeBytes = &v
	}
}

func readUevent(path string) map[string]string {
	out := make(map[string]string)
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func driverName(devPath string) string {
	target, err := os.Readlink(filepath.Join(devPath, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

func readTrim(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func readUintFile(path string) (uint64, bool) {
	s := readTrim(path)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readIntFile(path string) (int, bool) {
	s := readTrim(path)
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readFloatFile(path string) (float64, bool) {
	s := readTrim(path)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isHex4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func normalizeHex4(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "0x")
	if s == "" {
		return ""
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%04x", v)
}

func splitPCIID(s string) (string, string) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return "", ""
	}
	return normalizeHex4(parts[0]), normalizeHex4(parts[1])
}

func normalizeClass(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "0x")
	if len(s) == 5 {
		s = "0" + s
	}
	if len(s) >= 4 && isHex4(s[:4]) {
		return s
	}
	return ""
}

func normalizeBusID(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return ""
	}
	d := strings.TrimLeft(parts[0], "0")
	if d == "" {
		d = "0"
	}
	domain, err := strconv.ParseUint(d, 16, 32)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%04x:%s:%s", domain, parts[1], parts[2])
}

func normalizeLinkSpeed(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, " PCIe")
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "unknown", "n/a", "[n/a]":
		return "unknown"
	}
	return s
}

func normalizeLinkWidth(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "x")
	if s == "" {
		return "unknown"
	}
	v, err := strconv.Atoi(s)
	// 255 is the kernel's "unknown/unsupported" sentinel; anything above a
	// real PCIe width is not a width either.
	if err != nil || v <= 0 || v > 64 {
		return "unknown"
	}
	return fmt.Sprintf("x%d", v)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func readMaxClockMHz(devPath string) int {
	candidates := []string{
		"gt_max_freq_mhz",
		"gt_RP0_freq_mhz",
		"gt_boost_freq_mhz",
		"gt/gt0/rps_max_freq_mhz",
		"gt/gt0/rps_RP0_freq_mhz",
		"tile0/gt0/freq0/max_freq",
		"tile0/gt0/freq0/rp0_freq",
	}
	for _, dir := range clockDirs(devPath) {
		for _, c := range candidates {
			if v, ok := readIntFile(filepath.Join(dir, c)); ok && v > 0 {
				return v
			}
		}
	}
	return 0
}

// clockDirs returns the PCI device directory and any DRM card directories
// below it.  i915 exposes its gt frequency files under the DRM card, not at
// the top of the PCI device directory.
func clockDirs(devPath string) []string {
	dirs := []string{devPath}
	base := filepath.Join(devPath, "drm")
	entries, err := os.ReadDir(base)
	if err != nil {
		return dirs
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}
		dirs = append(dirs, filepath.Join(base, name))
	}
	return dirs
}

// ---------------------------------------------------------------------------
// Live sensors
// ---------------------------------------------------------------------------

func collectLive(gpus []*GPU) {
	for _, g := range gpus {
		collectSysfsLive(g)
	}
	collectNvidiaSMI(gpus)
}

func collectSysfsLive(g *GPU) {
	if g.Live == nil {
		g.Live = &LiveInfo{}
	}
	if g.Suspended || g.RuntimeStatus == "suspending" {
		g.Live.Skipped = "runtime-suspended; no live reads performed"
		return
	}

	devPath := g.sysfsDir
	live := &LiveInfo{}
	got := false

	hwmons := hwmonDirs(devPath)
	if v, ok := readHwmonFloat(hwmons, "temp1_input"); ok {
		c := v / 1000
		live.TemperatureC = &c
		got = true
	} else if v, ok := readHwmonFloat(hwmons, "temp2_input"); ok {
		c := v / 1000
		live.TemperatureC = &c
		got = true
	}
	if v, ok := readHwmonFloat(hwmons, "power1_average"); ok {
		w := v / 1e6
		live.PowerWatts = &w
		got = true
	} else if v, ok := readHwmonFloat(hwmons, "power1_input"); ok {
		w := v / 1e6
		live.PowerWatts = &w
		got = true
	}

	if v, ok := readUintFile(filepath.Join(devPath, "mem_info_vram_total")); ok {
		live.VRAMTotalBytes = &v
		got = true
	}
	if v, ok := readUintFile(filepath.Join(devPath, "mem_info_vram_used")); ok {
		live.VRAMUsedBytes = &v
		got = true
	}

	// AMDGPU exposes gfx and memory clocks through hwmon in hertz.
	if v, ok := readHwmonFloat(hwmons, "freq1_input"); ok {
		mhz := int(v / 1e6)
		live.GraphicsClockMHz = &mhz
		got = true
	}
	if v, ok := readHwmonFloat(hwmons, "freq2_input"); ok {
		mhz := int(v / 1e6)
		live.MemoryClockMHz = &mhz
		got = true
	}

	// Intel i915/xe expose current and maximum frequencies in MHz.
	if live.GraphicsClockMHz == nil {
		for _, dir := range clockDirs(devPath) {
			found := false
			for _, rel := range []string{
				"gt_cur_freq_mhz", "gt_act_freq_mhz",
				"gt/gt0/rps_cur_freq_mhz", "gt/gt0/rps_act_freq_mhz",
				"tile0/gt0/freq0/cur_freq", "tile0/gt0/freq0/act_freq",
			} {
				if v, ok := readIntFile(filepath.Join(dir, rel)); ok && v > 0 {
					live.GraphicsClockMHz = &v
					got = true
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}

	// AMDGPU's pp_dpm files are a fallback when hwmon is absent.
	if live.GraphicsClockMHz == nil {
		if cur, max, ok := readDPMClock(filepath.Join(devPath, "pp_dpm_sclk")); ok {
			if cur > 0 {
				live.GraphicsClockMHz = &cur
			}
			if max > 0 && g.maxClockMHz == 0 {
				g.maxClockMHz = max
			}
			got = true
		}
	}
	if live.MemoryClockMHz == nil {
		if cur, _, ok := readDPMClock(filepath.Join(devPath, "pp_dpm_mclk")); ok && cur > 0 {
			live.MemoryClockMHz = &cur
			got = true
		}
	}
	if v, ok := readIntFile(filepath.Join(devPath, "gpu_busy_percent")); ok {
		live.UtilizationPercent = &v
		got = true
	}

	if g.maxClockMHz == 0 {
		g.maxClockMHz = readMaxClockMHz(devPath)
	}
	if g.maxClockMHz > 0 {
		v := g.maxClockMHz
		live.MaxGraphicsClockMHz = &v
	}

	if got {
		live.Source = "sysfs"
		mergeLive(g.Live, live)
	}
}

func hwmonDirs(devPath string) []string {
	base := filepath.Join(devPath, "hwmon")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "hwmon") {
			out = append(out, filepath.Join(base, e.Name()))
		}
	}
	return out
}

func readHwmonFloat(dirs []string, name string) (float64, bool) {
	for _, dir := range dirs {
		if v, ok := readFloatFile(filepath.Join(dir, name)); ok {
			return v, true
		}
	}
	return 0, false
}

func readDPMClock(path string) (current, maximum int, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		mhz, valid := parseClockMHz(line)
		if !valid {
			continue
		}
		ok = true
		if mhz > maximum {
			maximum = mhz
		}
		if strings.HasSuffix(line, "*") {
			current = mhz
		}
	}
	return current, maximum, ok
}

func parseClockMHz(line string) (int, bool) {
	lower := strings.ToLower(line)
	if i := strings.IndexByte(lower, ':'); i >= 0 {
		lower = lower[i+1:]
	}
	start := -1
	for i, r := range lower {
		if (r >= '0' && r <= '9') || r == '.' {
			start = i
			break
		}
	}
	if start < 0 {
		return 0, false
	}
	end := start
	for end < len(lower) {
		r := lower[end]
		if (r >= '0' && r <= '9') || r == '.' {
			end++
			continue
		}
		break
	}
	if end == start {
		return 0, false
	}
	value, err := strconv.ParseFloat(lower[start:end], 64)
	if err != nil {
		return 0, false
	}
	if strings.Contains(lower[end:], "ghz") {
		value *= 1000
	}
	return int(math.Round(value)), true
}

func collectNvidiaSMI(gpus []*GPU) {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return
	}
	for _, g := range gpus {
		if g.VendorID != "10de" || g.Suspended || g.BusAddress == "unknown" {
			continue
		}
		info := queryNvidiaSMI(path, g.BusAddress)
		if info == nil {
			continue
		}
		if g.Live == nil {
			g.Live = &LiveInfo{}
		}
		mergeLive(g.Live, info)
	}
}

func queryNvidiaSMI(path, bus string) *LiveInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	args := []string{
		"-i", bus,
		"--query-gpu=index,pci.bus_id,name,memory.total,memory.used,temperature.gpu,clocks.current.graphics,clocks.current.memory,clocks.max.graphics,power.draw,utilization.gpu",
		"--format=csv,noheader,nounits",
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}

	r := csv.NewReader(strings.NewReader(string(out)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	row, err := r.Read()
	if err != nil || len(row) < 11 {
		return nil
	}
	if busID := normalizeBusID(row[1]); busID != "" && busID != normalizeBusID(bus) {
		return nil
	}

	info := &LiveInfo{Source: "nvidia-smi"}
	if v, ok := parseUintField(row[3]); ok {
		b := v * 1024 * 1024
		info.VRAMTotalBytes = &b
	}
	if v, ok := parseUintField(row[4]); ok {
		b := v * 1024 * 1024
		info.VRAMUsedBytes = &b
	}
	if v, ok := parseFloatField(row[5]); ok {
		info.TemperatureC = &v
	}
	if v, ok := parseIntField(row[6]); ok {
		info.GraphicsClockMHz = &v
	}
	if v, ok := parseIntField(row[7]); ok {
		info.MemoryClockMHz = &v
	}
	if v, ok := parseIntField(row[8]); ok {
		info.MaxGraphicsClockMHz = &v
	}
	if v, ok := parseFloatField(row[9]); ok {
		info.PowerWatts = &v
	}
	if v, ok := parseIntField(row[10]); ok {
		info.UtilizationPercent = &v
	}
	return info
}

func mergeLive(dst, src *LiveInfo) {
	if src.Source != "" {
		if dst.Source == "" {
			dst.Source = src.Source
		} else if !strings.Contains(dst.Source, src.Source) {
			dst.Source += "+" + src.Source
		}
	}
	if src.VRAMTotalBytes != nil {
		dst.VRAMTotalBytes = src.VRAMTotalBytes
	}
	if src.VRAMUsedBytes != nil {
		dst.VRAMUsedBytes = src.VRAMUsedBytes
	}
	if src.TemperatureC != nil {
		dst.TemperatureC = src.TemperatureC
	}
	if src.GraphicsClockMHz != nil {
		dst.GraphicsClockMHz = src.GraphicsClockMHz
	}
	if src.MemoryClockMHz != nil {
		dst.MemoryClockMHz = src.MemoryClockMHz
	}
	if src.MaxGraphicsClockMHz != nil {
		dst.MaxGraphicsClockMHz = src.MaxGraphicsClockMHz
	}
	if src.PowerWatts != nil {
		dst.PowerWatts = src.PowerWatts
	}
	if src.UtilizationPercent != nil {
		dst.UtilizationPercent = src.UtilizationPercent
	}
}

func parseUintField(s string) (uint64, bool) {
	s = cleanSMIValue(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil
}

func parseIntField(s string) (int, bool) {
	s = cleanSMIValue(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	return v, err == nil
}

func parseFloatField(s string) (float64, bool) {
	s = cleanSMIValue(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

func cleanSMIValue(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"`)
	if s == "" || s == "[N/A]" || s == "[Not Supported]" || s == "N/A" ||
		s == "Not Supported" || s == "Unknown" {
		return ""
	}
	// nounits should remove units, but be tolerant of a few versions.
	s = strings.TrimSuffix(s, " MiB")
	s = strings.TrimSuffix(s, " MHz")
	s = strings.TrimSuffix(s, " W")
	s = strings.TrimSuffix(s, " %")
	s = strings.TrimSuffix(s, " C")
	return strings.TrimSpace(s)
}

func finalizeGPU(g *GPU) {
	if g.Live != nil {
		if g.Live.VRAMTotalBytes != nil {
			g.Memory.SizeBytes = g.Live.VRAMTotalBytes
		}
		if g.Live.MaxGraphicsClockMHz != nil && *g.Live.MaxGraphicsClockMHz > 0 {
			g.maxClockMHz = *g.Live.MaxGraphicsClockMHz
		}
	}

	if g.maxClockMHz > 0 {
		v := g.maxClockMHz
		g.MaxClockMHz = &v
	}

	spec, ok := gpuSpecs[g.PCIID]
	if !ok || spec.shaderUnits <= 0 || g.maxClockMHz <= 0 {
		return
	}
	// FP32 throughput: shader units x 2 FLOP x clock.  This matches the
	// common vendor convention (CUDA cores, stream processors, and 8 ALUs
	// per Intel EU).  It is only computed when both values are known.
	flops := float64(spec.shaderUnits) * 2.0 * float64(g.maxClockMHz) * 1e6
	g.PeakFP32FLOPs = &flops
}

func writeJSON(w io.Writer, gpus []*GPU) error {
	payload := struct {
		GPUs []*GPU `json:"gpus"`
	}{GPUs: gpus}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(payload)
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

type colorMode int

const (
	colorNone colorMode = iota
	color256
	colorTrue
)

type rgb struct{ r, g, b int }

type palette struct {
	a rgb
	b rgb
}

var palettes = map[string]palette{
	"NVIDIA":  {a: rgb{118, 185, 0}, b: rgb{208, 255, 92}},
	"AMD":     {a: rgb{237, 28, 36}, b: rgb{255, 139, 92}},
	"Intel":   {a: rgb{0, 113, 197}, b: rgb{111, 211, 255}},
	"generic": {a: rgb{126, 139, 154}, b: rgb{213, 223, 232}},
}

var artNVIDIA = []string{
	"   ▄▄▄▄▄▄▄▄▄▄▄▄▄   ",
	"  ███████████████  ",
	"  ██▀▀▀▀▀▀▀▀▀██  ",
	"  ██  ██   ██  ██  ",
	"  ██  ███ ███  ██  ",
	"  ██  ██ █ ██  ██  ",
	"  ██  ██   ██  ██  ",
	"  ██▄▄▄▄▄▄▄▄▄██  ",
	"  ███████████████  ",
	"   ▀▀▀▀▀▀▀▀▀▀▀▀▀   ",
}

var artAMD = []string{
	"      ▄▄▄▄▄▄▄      ",
	"    ▄█████████▄    ",
	"   ███▀     ▀███   ",
	"  ███   ▄▄▄   ███  ",
	" ███   █████   ███ ",
	" ██   ███ ███   ██ ",
	" ██  ███   ███  ██ ",
	" ██  █████████  ██ ",
	" ███▄▄▄▄▄▄▄▄▄▄▄███ ",
	"  ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀  ",
}

var artIntel = []string{
	"   ┌───┬───┬───┬───┐   ",
	"   │▄▄▄│▄▄▄│▄▄▄│▄▄▄│   ",
	"   ├───┼───┼───┼───┤   ",
	"   │▄▄▄│▄▄▄│▄▄▄│▄▄▄│   ",
	"   ├───┼───┼───┼───┤   ",
	"   │▄▄▄│▄▄▄│▄▄▄│▄▄▄│   ",
	"   └───┴───┴───┴───┘   ",
	"     ╲ ╲ ╲ ╲ ╲ ╲ ╲     ",
	"      ╲ ╲ ╲ ╲ ╲ ╲      ",
}

var artGeneric = []string{
	"      ┌───────────┐      ",
	"     ╱           ╱│      ",
	"    ┌───────────┐ │      ",
	"    │   ▄▄▄▄▄   │ │      ",
	"    │   █   █   │ │      ",
	"    │   █▄▄▄█   │╱       ",
	"    └───────────┘       ",
	"      ╱ ╱ ╱ ╱ ╱          ",
}

func artFor(vendor string) []string {
	switch vendor {
	case "NVIDIA":
		return artNVIDIA
	case "AMD":
		return artAMD
	case "Intel":
		return artIntel
	default:
		return artGeneric
	}
}

func paletteFor(vendor string) palette {
	if p, ok := palettes[vendor]; ok {
		return p
	}
	return palettes["generic"]
}

type field struct {
	label string
	value string
}

func renderGPUs(w io.Writer, gpus []*GPU, opts options) {
	mode := colorModeFor(opts)
	width := terminalWidth()
	for i, g := range gpus {
		if i > 0 {
			fmt.Fprintln(w)
		}
		renderGPU(w, g, mode, width)
	}
}

func renderGPU(w io.Writer, g *GPU, mode colorMode, termWidth int) {
	art := artFor(g.Vendor)
	artWidth := 0
	for _, line := range art {
		if n := runeLen(line); n > artWidth {
			artWidth = n
		}
	}
	for i, line := range art {
		art[i] = line + strings.Repeat(" ", artWidth-runeLen(line))
	}

	fields := infoFields(g, mode)
	infoWidth := 0
	for _, f := range fields {
		n := len(f.label) + 2 + visibleLen(f.value)
		if n > infoWidth {
			infoWidth = n
		}
	}

	pal := paletteFor(g.Vendor)
	narrow := termWidth > 0 && termWidth < artWidth+2+infoWidth

	if narrow {
		for row, line := range art {
			fmt.Fprintln(w, colorArtLine(line, row, len(art), mode, pal))
		}
		for i, f := range fields {
			if i == 0 {
				fmt.Fprintln(w, colorize(f.value, mode, pal.b, true))
				continue
			}
			fmt.Fprintln(w, renderField(f, fields, mode, pal))
		}
		return
	}

	infoLines := make([]string, 0, len(fields))
	for i, f := range fields {
		if i == 0 {
			infoLines = append(infoLines, colorize(f.value, mode, pal.b, true))
			continue
		}
		infoLines = append(infoLines, renderField(f, fields, mode, pal))
	}

	total := len(infoLines)
	if len(art) > total {
		total = len(art)
	}
	for i := 0; i < total; i++ {
		if i < len(art) {
			fmt.Fprintf(w, "%s  ", colorArtLine(art[i], i, len(art), mode, pal))
		} else {
			fmt.Fprintf(w, "%s  ", strings.Repeat(" ", artWidth))
		}
		if i < len(infoLines) {
			fmt.Fprint(w, infoLines[i])
		}
		fmt.Fprintln(w)
	}
}

func infoFields(g *GPU, mode colorMode) []field {
	fields := []field{
		{label: "", value: g.Name},
		{label: "Vendor", value: g.Vendor},
		{label: "PCI ID", value: g.PCIID},
		{label: "Bus", value: g.BusAddress},
		{label: "Driver", value: orUnknown(g.Driver)},
		{label: "Power", value: powerText(g)},
		{label: "PCIe", value: pcieText(g.PCIe)},
		{label: "Architecture", value: g.Architecture},
		{label: "Process", value: g.ProcessNode},
		{label: "Compute units", value: unitsText(g.ComputeUnits)},
		{label: "Shader units", value: intText(g.ShaderUnits)},
		{label: "Memory", value: memoryText(g.Memory)},
		{label: "Bus width", value: busWidthText(g.Memory.BusWidthBits)},
		{label: "Max clock", value: maxClockText(g)},
		{label: "Peak FP32", value: flopsText(g.PeakFP32FLOPs)},
	}

	if g.Live != nil {
		if g.Live.Skipped != "" {
			fields = append(fields, field{label: "Live", value: "skipped (" + g.Live.Skipped + ")"})
		} else {
			liveAny := false
			if g.Live.GraphicsClockMHz != nil {
				fields = append(fields, field{label: "GPU clock", value: fmt.Sprintf("%d MHz", *g.Live.GraphicsClockMHz)})
				liveAny = true
			}
			if g.Live.MemoryClockMHz != nil {
				fields = append(fields, field{label: "Memory clock", value: fmt.Sprintf("%d MHz", *g.Live.MemoryClockMHz)})
				liveAny = true
			}
			if g.Live.TemperatureC != nil {
				fields = append(fields, field{
					label: "Temperature",
					value: bar(*g.Live.TemperatureC, 100, 10, mode, paletteFor(g.Vendor)) +
						fmt.Sprintf(" %.1f °C", *g.Live.TemperatureC),
				})
				liveAny = true
			}
			if g.Live.VRAMTotalBytes != nil && *g.Live.VRAMTotalBytes > 0 {
				used := uint64(0)
				if g.Live.VRAMUsedBytes != nil {
					used = *g.Live.VRAMUsedBytes
				}
				pct := float64(used) / float64(*g.Live.VRAMTotalBytes) * 100
				fields = append(fields, field{
					label: "VRAM",
					value: bar(pct, 100, 10, mode, paletteFor(g.Vendor)) +
						fmt.Sprintf(" %s / %s", formatBytes(used), formatBytes(*g.Live.VRAMTotalBytes)),
				})
				liveAny = true
			}
			if g.Live.PowerWatts != nil {
				fields = append(fields, field{label: "Power draw", value: fmt.Sprintf("%.1f W", *g.Live.PowerWatts)})
				liveAny = true
			}
			if g.Live.UtilizationPercent != nil {
				fields = append(fields, field{label: "Utilization", value: fmt.Sprintf("%d%%", *g.Live.UtilizationPercent)})
				liveAny = true
			}
			if !liveAny {
				fields = append(fields, field{label: "Live", value: "unknown (no supported sysfs sensors)"})
			}
		}
	}
	return fields
}

func renderField(f field, all []field, mode colorMode, pal palette) string {
	labelWidth := 0
	for _, x := range all {
		if len(x.label) > labelWidth {
			labelWidth = len(x.label)
		}
	}
	if f.label == "" {
		return colorize(f.value, mode, pal.b, true)
	}
	pad := strings.Repeat(" ", labelWidth-len(f.label)+1)
	return colorize(f.label+":", mode, pal.a, true) + pad + f.value
}

func powerText(g *GPU) string {
	state := orUnknown(g.PowerState)
	runtime := orUnknown(g.RuntimeStatus)
	if state == "unknown" && runtime == "unknown" {
		return "unknown"
	}
	if runtime == "unknown" {
		return state
	}
	if state == "unknown" {
		return runtime
	}
	return state + " (" + runtime + ")"
}

func pcieText(p PCIeInfo) string {
	cur := joinLink(p.CurrentSpeed, p.CurrentWidth)
	max := joinLink(p.MaxSpeed, p.MaxWidth)
	if cur == "unknown" && max == "unknown" {
		return "unknown"
	}
	if cur == "unknown" {
		return "unknown (max " + max + ")"
	}
	if max != "unknown" && max != cur {
		return cur + " (max " + max + ")"
	}
	return cur
}

func joinLink(speed, width string) string {
	if speed == "unknown" && width == "unknown" {
		return "unknown"
	}
	if speed == "unknown" {
		return width
	}
	if width == "unknown" {
		return speed
	}
	return speed + " " + width
}

func unitsText(u *UnitsInfo) string {
	if u == nil {
		return "unknown"
	}
	if u.Count != nil {
		s := fmt.Sprintf("%d %s", *u.Count, u.Kind)
		if u.Note != "" {
			s += " (" + u.Note + ")"
		}
		return strings.TrimSpace(s)
	}
	if u.Note != "" {
		return "unknown (" + u.Note + ")"
	}
	if u.Kind != "" {
		return "unknown " + u.Kind
	}
	return "unknown"
}

func intText(v *int) string {
	if v == nil {
		return "unknown"
	}
	return strconv.Itoa(*v)
}

func maxClockText(g *GPU) string {
	if g.MaxClockMHz == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d MHz", *g.MaxClockMHz)
}

func memoryText(m MemoryInfo) string {
	if m.Shared {
		return "shared system RAM"
	}
	size := "unknown"
	if m.SizeBytes != nil {
		size = formatBytes(*m.SizeBytes)
	}
	if m.Type == "" || m.Type == "unknown" {
		return size
	}
	if size == "unknown" {
		return "unknown (" + m.Type + ")"
	}
	return size + " " + m.Type
}

func busWidthText(v *int) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d bit", *v)
}

func flopsText(v *float64) string {
	if v == nil || *v <= 0 {
		return "unknown"
	}
	f := *v
	switch {
	case f >= 1e12:
		return fmt.Sprintf("%.2f TFLOP/s", f/1e12)
	case f >= 1e9:
		return fmt.Sprintf("%.2f GFLOP/s", f/1e9)
	default:
		return fmt.Sprintf("%.2f MFLOP/s", f/1e6)
	}
}

func formatBytes(v uint64) string {
	switch {
	case v >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(v)/float64(1<<30))
	case v >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(v)/float64(1<<20))
	case v >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(v)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", v)
	}
}

func bar(value, max float64, width int, mode colorMode, pal palette) string {
	if width <= 0 {
		width = 10
	}
	ratio := 0.0
	if max > 0 {
		ratio = value / max
	}
	ratio = math.Max(0, math.Min(1, ratio))
	filled := int(math.Round(ratio * float64(width)))
	if filled > width {
		filled = width
	}
	s := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	if mode == colorNone {
		return "[" + s + "]"
	}
	return colorize("[", mode, pal.a, false) + colorize(s, mode, pal.a, false) + colorize("]", mode, pal.a, false)
}

func colorModeFor(opts options) colorMode {
	if opts.noColor {
		return colorNone
	}
	// Never emit color into a pipe, file or CI log by default.
	if !stdoutIsTTY() {
		return colorNone
	}
	if v, ok := os.LookupEnv("NO_COLOR"); ok && v != "" {
		return colorNone
	}
	ct := strings.ToLower(os.Getenv("COLORTERM"))
	if strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit") {
		return colorTrue
	}
	if strings.Contains(os.Getenv("TERM"), "256color") {
		return color256
	}
	return colorNone
}

type winsize struct {
	row, col, xpixel, ypixel uint16
}

func stdoutIsTTY() bool {
	ws := winsize{}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		os.Stdout.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	return errno == 0
}

func terminalWidth() int {
	if v, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && v > 0 {
		return v
	}
	ws := winsize{}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		os.Stdout.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno == 0 && ws.col > 0 {
		return int(ws.col)
	}
	return 100
}

func colorArtLine(line string, row, rows int, mode colorMode, pal palette) string {
	if mode == colorNone {
		return line
	}
	var b strings.Builder
	n := runeLen(line)
	for x, r := range []rune(line) {
		if r == ' ' {
			b.WriteRune(r)
			continue
		}
		t := 0.0
		if n > 1 {
			t = float64(x) / float64(n-1)
		}
		shade := 0.70
		if rows > 1 {
			shade += 0.30 * float64(row) / float64(rows-1)
		}
		c := lerpColor(pal.a, pal.b, t)
		c = rgb{int(float64(c.r) * shade), int(float64(c.g) * shade), int(float64(c.b) * shade)}
		b.WriteString(colorCode(c, mode))
		b.WriteRune(r)
	}
	b.WriteString("\x1b[0m")
	return b.String()
}

func colorize(s string, mode colorMode, c rgb, bold bool) string {
	if mode == colorNone || s == "" {
		return s
	}
	prefix := ""
	if bold {
		prefix = "\x1b[1m"
	}
	return prefix + colorCode(c, mode) + s + "\x1b[0m"
}

func colorCode(c rgb, mode colorMode) string {
	switch mode {
	case colorTrue:
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.r, c.g, c.b)
	case color256:
		return fmt.Sprintf("\x1b[38;5;%dm", rgbTo256(c))
	default:
		return ""
	}
}

func lerpColor(a, b rgb, t float64) rgb {
	t = math.Max(0, math.Min(1, t))
	return rgb{
		r: int(math.Round(float64(a.r) + (float64(b.r)-float64(a.r))*t)),
		g: int(math.Round(float64(a.g) + (float64(b.g)-float64(a.g))*t)),
		b: int(math.Round(float64(a.b) + (float64(b.b)-float64(a.b))*t)),
	}
}

func rgbTo256(c rgb) int {
	r := clampByte(c.r)
	g := clampByte(c.g)
	b := clampByte(c.b)
	if r == g && g == b {
		if r < 8 {
			return 16
		}
		if r > 248 {
			return 231
		}
		return 232 + ((r - 8) * 24 / 247)
	}
	ri := int(math.Round(float64(r) / 255 * 5))
	gi := int(math.Round(float64(g) / 255 * 5))
	bi := int(math.Round(float64(b) / 255 * 5))
	return 16 + 36*ri + 6*gi + bi
}

func clampByte(v int) int {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}

func runeLen(s string) int {
	return len([]rune(s))
}

// visibleLen counts characters while ignoring ANSI CSI escape sequences, so
// layout decisions are based on what the terminal actually shows.
func visibleLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		n++
	}
	return n
}
